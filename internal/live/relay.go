package live

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// ErrBackingOff is returned instead of asking the camera for a stream while
// its last request was refused (see RelayConfig.RefusalBackoff).
var ErrBackingOff = errors.New("the camera refused to stream, not asking again yet")

// VideoSink records the camera's video: it gets every H.264 RTP packet
// from the camera, unchanged, while it is set (see Relay.StartRecording).
type VideoSink interface {
	WriteVideoRTP(ssrc uint32, pkt *rtp.Packet)
	// WaitingForKeyframe asks the relay to request a keyframe.
	WaitingForKeyframe() bool
}

type sinkBox struct{ VideoSink }

// Signaler sends a viewer's answer and the agent's ICE candidates back to
// Hub (receive-hd-answer, receive-hd-candidates).
type Signaler interface {
	SendAnswer(deviceKey, sessionID, sdpBase64 string) error
	SendCandidate(deviceKey, sessionID, candidate string) error
}

// RelayConfig holds the viewer-side WebRTC settings.
type RelayConfig struct {
	ICEServers []webrtc.ICEServer
	ForceTURN  bool
	// IdleStop is how long the camera stream stays up after the last viewer
	// left (a viewer who reloads gets the picture at once).
	IdleStop time.Duration
	// ViewerTimeout drops a viewer that did not connect in time.
	ViewerTimeout time.Duration
	// BatteryIdleStop replaces IdleStop for a battery camera (Battery, or
	// learned when its stream cannot be extended), so it sleeps again soon.
	BatteryIdleStop time.Duration
	// RefusalBackoff is how long the relay stops asking the vendor for the
	// camera's stream after a refusal (asleep, saving power, rate limited):
	// each request wakes the camera. It doubles with every refusal in a row,
	// up to MaxRefusalBackoff, and resets once a stream opens.
	RefusalBackoff    time.Duration
	MaxRefusalBackoff time.Duration
	// Battery marks a camera known to run on battery (the provider says
	// so); otherwise the relay learns it from the stream (NoExtend).
	Battery bool
}

// Codecs offered to viewers. Cameras send H.264 (High profile on Nest
// battery doorbells) and Opus; the packets are passed on unchanged.
var (
	videoCodec = webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
		SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f",
	}
	audioCodec = webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2,
		SDPFmtpLine: "minptime=10;useinbandfec=1",
	}
)

// Relay passes one camera's stream on to Hub viewers and to a
// recording. The camera stream opens with the first viewer (or recording)
// and closes IdleStop after the last viewer left and the recording stopped.
type Relay struct {
	key      string // Hub device key
	opener   Opener // opens the camera's stream
	signaler Signaler
	cfg      RelayConfig
	log      *slog.Logger

	video    *webrtc.TrackLocalStaticRTP
	audio    *webrtc.TrackLocalStaticRTP
	videoOut *output
	audioOut *output

	// Per camera stream: forwarding of video starts at its first keyframe;
	// until then viewers get the placeholder.
	keyframe atomic.Bool
	sink     atomic.Pointer[sinkBox]
	stats    struct{ videoPackets, videoBytes, keyframes, audioPackets atomic.Int64 }
	stop     chan struct{}

	mu        sync.Mutex
	session   Upstream
	opening   bool
	viewers   map[string]*viewer
	recording bool
	pending   map[string][]string // candidates that arrived before the offer
	idleTimer *time.Timer
	lastPLI   time.Time
	closed    bool

	battery      bool          // its streams are capped and cannot be extended
	backoff      time.Duration // current refusal backoff; 0: none
	backoffUntil time.Time
}

type viewer struct {
	id string
	pc *webrtc.PeerConnection
}

// NewRelay prepares a relay for one camera, whose stream opener opens.
func NewRelay(key string, opener Opener, signaler Signaler, cfg RelayConfig, log *slog.Logger) (*Relay, error) {
	if cfg.IdleStop <= 0 {
		cfg.IdleStop = 20 * time.Second
	}
	if cfg.ViewerTimeout <= 0 {
		cfg.ViewerTimeout = 45 * time.Second
	}
	if cfg.BatteryIdleStop <= 0 {
		cfg.BatteryIdleStop = 3 * time.Second
	}
	if cfg.RefusalBackoff <= 0 {
		cfg.RefusalBackoff = time.Minute
	}
	if cfg.MaxRefusalBackoff < cfg.RefusalBackoff {
		cfg.MaxRefusalBackoff = max(10*time.Minute, cfg.RefusalBackoff)
	}
	video, err := webrtc.NewTrackLocalStaticRTP(videoCodec, "video", "doorbell-"+key)
	if err != nil {
		return nil, err
	}
	audio, err := webrtc.NewTrackLocalStaticRTP(audioCodec, "audio", "doorbell-"+key)
	if err != nil {
		return nil, err
	}
	r := &Relay{
		key: key, opener: opener, signaler: signaler, cfg: cfg,
		log: log.With("camera", key), video: video, audio: audio,
		videoOut: newOutput(video, 3000), audioOut: newOutput(audio, 960),
		viewers: map[string]*viewer{}, pending: map[string][]string{},
		stop: make(chan struct{}), battery: cfg.Battery,
	}
	go r.statsLoop()
	return r, nil
}

// Viewers is the number of connected or connecting viewers.
func (r *Relay) Viewers() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.viewers)
}

// HandleOffer answers a viewer's offer (request-hd-stream). A repeated offer
// for a session already being handled is ignored: Hub republishes it while
// it waits for the answer.
func (r *Relay) HandleOffer(sessionID, offerBase64 string) error {
	if sessionID == "" {
		return errors.New("offer without session id")
	}
	offer, err := decodeSDP(offerBase64)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("relay closed")
	}
	if _, ok := r.viewers[sessionID]; ok {
		r.mu.Unlock()
		return nil
	}
	if r.session == nil && !r.opening && time.Now().Before(r.backoffUntil) {
		wait := time.Until(r.backoffUntil).Round(time.Second)
		r.mu.Unlock()
		return fmt.Errorf("%w (retry in %s)", ErrBackingOff, wait)
	}
	pc, err := r.newPeerConnection()
	if err != nil {
		r.mu.Unlock()
		return err
	}
	v := &viewer{id: sessionID, pc: pc}
	r.viewers[sessionID] = v
	if r.idleTimer != nil {
		r.idleTimer.Stop()
		r.idleTimer = nil
	}
	r.mu.Unlock()
	r.log.Info("live view viewer joined", "session", sessionID)

	if err := r.answer(v, offer); err != nil {
		r.removeViewer(sessionID, err)
		return err
	}
	r.ensureStream()
	time.AfterFunc(r.cfg.ViewerTimeout, func() {
		if pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
			r.removeViewer(sessionID, errors.New("viewer did not connect in time"))
		}
	})
	return nil
}

// AddCandidate applies a viewer's ICE candidate (receive-hd-candidates).
func (r *Relay) AddCandidate(sessionID, candidate string) {
	r.mu.Lock()
	v, ok := r.viewers[sessionID]
	if !ok {
		if len(r.pending[sessionID]) < 50 {
			r.pending[sessionID] = append(r.pending[sessionID], candidate)
		}
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	r.addCandidate(v, candidate)
}

func (r *Relay) addCandidate(v *viewer, candidate string) {
	init, ok := decodeCandidate(candidate)
	if !ok {
		return
	}
	if err := v.pc.AddICECandidate(init); err != nil {
		r.log.Debug("could not add viewer candidate", "session", v.id, "error", err)
	}
}

func (r *Relay) newPeerConnection() (*webrtc.PeerConnection, error) {
	policy := webrtc.ICETransportPolicyAll
	if r.cfg.ForceTURN {
		policy = webrtc.ICETransportPolicyRelay
	}
	return webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: r.cfg.ICEServers, ICETransportPolicy: policy})
}

func (r *Relay) answer(v *viewer, offer string) error {
	for _, track := range []*webrtc.TrackLocalStaticRTP{r.video, r.audio} {
		sender, err := v.pc.AddTrack(track)
		if err != nil {
			return fmt.Errorf("add %s track: %w", track.Kind(), err)
		}
		go r.readViewerRTCP(sender)
	}
	v.pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		b, err := json.Marshal(c.ToJSON())
		if err != nil {
			return
		}
		if err := r.signaler.SendCandidate(r.key, v.id, string(b)); err != nil {
			r.log.Debug("could not send candidate", "session", v.id, "error", err)
		}
	})
	v.pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		r.log.Debug("viewer connection", "session", v.id, "state", state.String())
		switch state {
		case webrtc.PeerConnectionStateConnected:
			r.log.Info("live view viewer connected", "session", v.id)
			r.requestKeyframe()
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			r.removeViewer(v.id, nil)
		}
	})
	if err := v.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return fmt.Errorf("apply viewer offer: %w", err)
	}
	answer, err := v.pc.CreateAnswer(nil)
	if err != nil {
		return fmt.Errorf("create answer: %w", err)
	}
	if err := v.pc.SetLocalDescription(answer); err != nil {
		return fmt.Errorf("set answer: %w", err)
	}
	r.mu.Lock()
	queued := r.pending[v.id]
	delete(r.pending, v.id)
	r.mu.Unlock()
	for _, c := range queued {
		r.addCandidate(v, c)
	}
	sdp := base64.StdEncoding.EncodeToString([]byte(v.pc.LocalDescription().SDP))
	if err := r.signaler.SendAnswer(r.key, v.id, sdp); err != nil {
		return fmt.Errorf("send answer: %w", err)
	}
	return nil
}

// readViewerRTCP passes a viewer's keyframe requests on to the camera.
func (r *Relay) readViewerRTCP(sender *webrtc.RTPSender) {
	for {
		pkts, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				r.requestKeyframe()
			}
		}
	}
}

func (r *Relay) requestKeyframe() {
	r.mu.Lock()
	s := r.session
	if s == nil || time.Since(r.lastPLI) < 500*time.Millisecond {
		r.mu.Unlock()
		return
	}
	r.lastPLI = time.Now()
	r.mu.Unlock()
	s.RequestKeyframe()
}

func (r *Relay) removeViewer(id string, reason error) {
	r.mu.Lock()
	v, ok := r.viewers[id]
	if !ok {
		r.mu.Unlock()
		return
	}
	delete(r.viewers, id)
	left := len(r.viewers)
	if left == 0 && !r.recording && !r.closed && r.idleTimer == nil {
		r.idleTimer = time.AfterFunc(r.idleStop(), r.stopIfIdle)
	}
	r.mu.Unlock()
	_ = v.pc.Close()
	if reason != nil {
		r.log.Info("live view viewer left", "session", id, "reason", reason, "viewers", left)
	} else {
		r.log.Info("live view viewer left", "session", id, "viewers", left)
	}
}

func (r *Relay) stopIfIdle() {
	r.mu.Lock()
	r.idleTimer = nil
	if r.inUse() || r.session == nil {
		r.mu.Unlock()
		return
	}
	s := r.session
	r.session = nil
	if s.NoExtend() {
		r.battery = true
	}
	r.mu.Unlock()
	r.keyframe.Store(false)
	r.log.Info("no viewers left, stopping the camera stream")
	s.Close()
}

// ensureStream opens the camera stream if no one did yet.
func (r *Relay) ensureStream() {
	r.mu.Lock()
	if r.session != nil || r.opening || r.closed {
		r.mu.Unlock()
		r.requestKeyframe()
		return
	}
	if time.Now().Before(r.backoffUntil) {
		r.mu.Unlock()
		return
	}
	r.opening = true
	r.mu.Unlock()
	r.keyframe.Store(false)
	go r.placeholderLoop()
	go r.openStream()
}

func (r *Relay) openStream() {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.log.Info("opening the camera stream")
	r.mu.Lock()
	battery := r.battery
	r.mu.Unlock()
	s, err := r.opener.Open(ctx, r.forward, r.log, Options{NoExtend: battery})
	if err == nil {
		err = s.WaitConnected(ctx)
		if err != nil {
			s.Close()
		}
	}
	r.mu.Lock()
	r.opening = false
	if err != nil {
		viewers := make([]string, 0, len(r.viewers))
		for id := range r.viewers {
			viewers = append(viewers, id)
		}
		retry := r.recording && !r.closed
		wait := 5 * time.Second
		if Refused(err) {
			// Asking again soon only wakes the camera: back off.
			r.backoff = min(max(r.backoff*2, r.cfg.RefusalBackoff), r.cfg.MaxRefusalBackoff)
			r.backoffUntil = time.Now().Add(r.backoff)
			wait = r.backoff
		}
		r.mu.Unlock()
		if Refused(err) {
			r.log.Warn("the camera refused to stream, backing off", "error", err, "retry_after", wait)
		} else {
			r.log.Warn("could not open the camera stream", "error", err, "retry", retry)
		}
		for _, id := range viewers {
			r.removeViewer(id, fmt.Errorf("camera stream: %w", err))
		}
		if retry {
			// A recording has no viewer to ask again: retry until it stops.
			time.AfterFunc(wait, func() {
				r.mu.Lock()
				still := r.recording && !r.closed
				r.mu.Unlock()
				if still {
					r.ensureStream()
				}
			})
		}
		return
	}
	if r.closed || !r.inUse() {
		r.mu.Unlock()
		s.Close()
		return
	}
	r.session = s
	r.backoff, r.backoffUntil = 0, time.Time{}
	r.mu.Unlock()
	r.log.Info("camera stream connected", "after", time.Since(started).Round(time.Millisecond))
	go r.watch(s)
	go r.keyframeLoop(s, started)
}

// watch reopens the camera stream when it fails while it is still needed.
// A battery doorbell's stream that reached its time limit is reopened only
// for a recording: its viewers are dropped and ask again themselves, so a
// forgotten live view does not keep the doorbell awake.
func (r *Relay) watch(s Upstream) {
	var err error
	select {
	case err = <-s.Failed():
	case <-s.Done():
		return
	}
	r.mu.Lock()
	if s.NoExtend() {
		r.battery = true
	}
	if r.session != s {
		r.mu.Unlock()
		return
	}
	r.session = nil
	viewers := make([]string, 0, len(r.viewers))
	for id := range r.viewers {
		viewers = append(viewers, id)
	}
	limit := errors.Is(err, ErrStreamLimit)
	reopen := r.recording || (len(viewers) > 0 && !limit)
	r.mu.Unlock()
	r.keyframe.Store(false)
	s.Close()
	if limit {
		r.log.Info("battery camera stream ended at its time limit", "viewers", len(viewers), "reopen_for_recording", reopen)
	} else {
		r.log.Warn("camera stream ended", "error", err, "viewers", len(viewers), "recording", reopen && len(viewers) == 0)
	}
	if limit && !reopen {
		for _, id := range viewers {
			r.removeViewer(id, err)
		}
		return
	}
	if reopen {
		time.Sleep(2 * time.Second)
		r.ensureStream()
	}
}

// forward passes a camera track's packets on to the viewers. Video starts
// at the stream's first keyframe; earlier packets cannot be decoded.
func (r *Relay) forward(t Track) {
	r.log.Debug("camera track", "kind", t.Kind, "codec", t.Codec)
	source := t.Track
	go func() {
		for {
			pkt, _, err := t.Track.ReadRTP()
			if err != nil {
				return
			}
			out := r.audioOut
			if t.Kind == "video" {
				r.stats.videoPackets.Add(1)
				r.stats.videoBytes.Add(int64(len(pkt.Payload)))
				if isH264Keyframe(pkt.Payload) {
					r.stats.keyframes.Add(1)
					r.keyframe.Store(true)
				}
				if sink := r.sink.Load(); sink != nil {
					sink.WriteVideoRTP(uint32(source.SSRC()), pkt)
				}
				if !r.keyframe.Load() {
					continue
				}
				out = r.videoOut
			} else {
				r.stats.audioPackets.Add(1)
			}
			if err := out.write(source, pkt); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				r.log.Debug("forward packet", "kind", t.Kind, "error", err)
			}
		}
	}()
}

// idleStop is how long the stream stays up without viewers or recording;
// r.mu must be held.
func (r *Relay) idleStop() time.Duration {
	if r.battery {
		return r.cfg.BatteryIdleStop
	}
	return r.cfg.IdleStop
}

// inUse tells whether the camera stream is needed; r.mu must be held.
func (r *Relay) inUse() bool {
	return len(r.viewers) > 0 || r.recording
}

// StartRecording passes the camera's video to sink until StopRecording,
// opening the camera stream if no viewer did, and keeps it open without
// viewers. One recording at a time: a new sink replaces the previous one.
func (r *Relay) StartRecording(sink VideoSink) error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("relay closed")
	}
	if r.session == nil && !r.opening && time.Now().Before(r.backoffUntil) {
		wait := time.Until(r.backoffUntil).Round(time.Second)
		r.mu.Unlock()
		return fmt.Errorf("%w (retry in %s)", ErrBackingOff, wait)
	}
	r.recording = true
	r.sink.Store(&sinkBox{sink})
	if r.idleTimer != nil {
		r.idleTimer.Stop()
		r.idleTimer = nil
	}
	r.mu.Unlock()
	r.log.Info("recording started")
	r.ensureStream()
	go r.recordKeyframes(sink)
	return nil
}

// StopRecording stops passing video to sink; the camera stream stops
// IdleStop later when no viewer is left. It does nothing when sink is no
// longer the current one: a recording that already replaced it keeps going.
func (r *Relay) StopRecording(sink VideoSink) {
	r.mu.Lock()
	if b := r.sink.Load(); !r.recording || b == nil || b.VideoSink != sink {
		r.mu.Unlock()
		return
	}
	r.recording = false
	r.sink.Store(nil)
	if len(r.viewers) == 0 && !r.closed && r.idleTimer == nil {
		r.idleTimer = time.AfterFunc(r.idleStop(), r.stopIfIdle)
	}
	r.mu.Unlock()
	r.log.Info("recording stopped")
}

// recordKeyframes asks the camera for a keyframe whenever the recording
// waits for one (at its start, after a lost packet), at most once a second.
func (r *Relay) recordKeyframes(sink VideoSink) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if b := r.sink.Load(); b == nil || b.VideoSink != sink {
			return
		}
		if sink.WaitingForKeyframe() {
			r.requestKeyframe()
		}
		select {
		case <-r.stop:
			return
		case <-tick.C:
		}
	}
}

// placeholderLoop sends the placeholder frame to viewers until the camera's
// first keyframe arrives, so the player shows a picture while the doorbell
// wakes up.
func (r *Relay) placeholderLoop() {
	pkts := placeholderPackets()
	source := &pkts
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for i := 0; i < 240; i++ { // at most a minute
		if r.keyframe.Load() || r.Viewers() == 0 {
			return
		}
		for n, p := range pkts {
			cp := *p
			cp.Timestamp = uint32(i) * 22500 // 250 ms apart
			cp.SequenceNumber = uint16(n)
			_ = r.videoOut.write(source, &cp)
		}
		select {
		case <-r.stop:
			return
		case <-tick.C:
		}
	}
}

// keyframeLoop asks the camera for a keyframe every second until one
// arrives; a battery doorbell may otherwise send its first one late.
func (r *Relay) keyframeLoop(s Upstream, started time.Time) {
	for i := 0; i < 15; i++ {
		if r.keyframe.Load() {
			r.log.Info("first picture from the camera", "after", time.Since(started).Round(time.Millisecond))
			return
		}
		s.RequestKeyframe()
		select {
		case <-s.Done():
			return
		case <-r.stop:
			return
		case <-time.After(time.Second):
		}
	}
	if !r.keyframe.Load() {
		r.log.Warn("no keyframe from the camera after 15 s")
	}
}

// statsLoop logs what came from the camera every 10 s while someone watches.
func (r *Relay) statsLoop() {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.stop:
			return
		case <-tick.C:
		}
		v, b, k, a := r.stats.videoPackets.Swap(0), r.stats.videoBytes.Swap(0), r.stats.keyframes.Swap(0), r.stats.audioPackets.Swap(0)
		if n := r.Viewers(); n > 0 || v > 0 {
			r.log.Info("live view stats", "viewers", n, "video_packets", v, "video_kbit_s", b*8/10/1000,
				"keyframes", k, "audio_packets", a, "streaming", r.keyframe.Load())
		}
	}
}

// Close drops all viewers and stops the camera stream.
func (r *Relay) Close() {
	r.mu.Lock()
	if !r.closed {
		close(r.stop)
	}
	r.closed = true
	if r.idleTimer != nil {
		r.idleTimer.Stop()
	}
	s := r.session
	r.session = nil
	viewers := r.viewers
	r.viewers = map[string]*viewer{}
	r.mu.Unlock()
	for _, v := range viewers {
		_ = v.pc.Close()
	}
	if s != nil {
		s.Close()
	}
}

// decodeSDP accepts the SDP base64 encoded once or twice (Hub and older
// agents differ), or plain.
func decodeSDP(v string) (string, error) {
	valid := func(s string) bool { return strings.HasPrefix(s, "v=0") }
	if valid(v) {
		return v, nil
	}
	once, err := base64.StdEncoding.DecodeString(v)
	if err == nil {
		if valid(string(once)) {
			return string(once), nil
		}
		if twice, err := base64.StdEncoding.DecodeString(string(once)); err == nil && valid(string(twice)) {
			return string(twice), nil
		}
	}
	return "", errors.New("offer is not a (base64) SDP")
}

// decodeCandidate accepts an RTCIceCandidateInit as JSON or a bare
// candidate line.
func decodeCandidate(c string) (webrtc.ICECandidateInit, bool) {
	c = strings.TrimSpace(c)
	if c == "" {
		return webrtc.ICECandidateInit{}, false
	}
	var init webrtc.ICECandidateInit
	if strings.HasPrefix(c, "{") {
		if err := json.Unmarshal([]byte(c), &init); err == nil && init.Candidate != "" {
			return init, true
		}
		return webrtc.ICECandidateInit{}, false
	}
	return webrtc.ICECandidateInit{Candidate: c}, true
}
