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
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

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
	// IdleStop is how long the Google stream stays up after the last viewer
	// left (a viewer who reloads gets the picture at once).
	IdleStop time.Duration
	// ViewerTimeout drops a viewer that did not connect in time.
	ViewerTimeout time.Duration
}

// Codecs offered to viewers. Google sends H.264 (High profile on battery
// doorbells) and Opus; the packets are passed on unchanged.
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

// Relay passes one camera's Google stream on to Hub viewers. The Google
// stream opens with the first viewer and closes IdleStop after the last.
type Relay struct {
	key      string // Hub device key
	device   string // SDM device resource name
	streamer Streamer
	signaler Signaler
	cfg      RelayConfig
	log      *slog.Logger

	video *webrtc.TrackLocalStaticRTP
	audio *webrtc.TrackLocalStaticRTP

	mu        sync.Mutex
	session   *Session
	opening   bool
	viewers   map[string]*viewer
	pending   map[string][]string // candidates that arrived before the offer
	idleTimer *time.Timer
	lastPLI   time.Time
	closed    bool
}

type viewer struct {
	id string
	pc *webrtc.PeerConnection
}

// NewRelay prepares a relay for one camera.
func NewRelay(key, device string, streamer Streamer, signaler Signaler, cfg RelayConfig, log *slog.Logger) (*Relay, error) {
	if cfg.IdleStop <= 0 {
		cfg.IdleStop = 20 * time.Second
	}
	if cfg.ViewerTimeout <= 0 {
		cfg.ViewerTimeout = 45 * time.Second
	}
	video, err := webrtc.NewTrackLocalStaticRTP(videoCodec, "video", "doorbell-"+key)
	if err != nil {
		return nil, err
	}
	audio, err := webrtc.NewTrackLocalStaticRTP(audioCodec, "audio", "doorbell-"+key)
	if err != nil {
		return nil, err
	}
	return &Relay{
		key: key, device: device, streamer: streamer, signaler: signaler, cfg: cfg,
		log: log.With("camera", key), video: video, audio: audio,
		viewers: map[string]*viewer{}, pending: map[string][]string{},
	}, nil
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
	r.ensureGoogle()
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
	if left == 0 && !r.closed && r.idleTimer == nil {
		r.idleTimer = time.AfterFunc(r.cfg.IdleStop, r.stopIfIdle)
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
	if len(r.viewers) > 0 || r.session == nil {
		r.mu.Unlock()
		return
	}
	s := r.session
	r.session = nil
	r.mu.Unlock()
	r.log.Info("no viewers left, stopping the Google stream")
	s.Close()
}

// ensureGoogle opens the Google stream if no one did yet.
func (r *Relay) ensureGoogle() {
	r.mu.Lock()
	if r.session != nil || r.opening || r.closed {
		r.mu.Unlock()
		r.requestKeyframe()
		return
	}
	r.opening = true
	r.mu.Unlock()
	go r.openGoogle()
}

func (r *Relay) openGoogle() {
	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r.log.Info("opening the Google stream")
	s, err := Open(ctx, r.streamer, r.device, r.forward, r.log)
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
		r.mu.Unlock()
		r.log.Warn("could not open the Google stream", "error", err)
		for _, id := range viewers {
			r.removeViewer(id, fmt.Errorf("google stream: %w", err))
		}
		return
	}
	if r.closed || len(r.viewers) == 0 {
		r.mu.Unlock()
		s.Close()
		return
	}
	r.session = s
	r.mu.Unlock()
	r.log.Info("Google stream connected", "after", time.Since(started).Round(time.Millisecond))
	go r.watch(s)
}

// watch reopens the Google stream when it fails while viewers are left.
func (r *Relay) watch(s *Session) {
	var err error
	select {
	case err = <-s.Failed():
	case <-s.Done():
		return
	}
	r.mu.Lock()
	if r.session != s {
		r.mu.Unlock()
		return
	}
	r.session = nil
	viewers := len(r.viewers)
	r.mu.Unlock()
	s.Close()
	r.log.Warn("Google stream ended", "error", err, "viewers", viewers)
	if viewers > 0 {
		time.Sleep(2 * time.Second)
		r.ensureGoogle()
	}
}

// forward copies a Google track's packets to the viewers' track.
func (r *Relay) forward(t Track) {
	dst := r.audio
	if t.Kind == "video" {
		dst = r.video
	}
	r.log.Debug("Google track", "kind", t.Kind, "codec", t.Codec)
	go func() {
		for {
			pkt, _, err := t.Track.ReadRTP()
			if err != nil {
				return
			}
			if err := dst.WriteRTP(pkt); err != nil && !errors.Is(err, io.ErrClosedPipe) {
				r.log.Debug("forward packet", "kind", t.Kind, "error", err)
			}
		}
	}()
	if t.Kind == "video" {
		r.requestKeyframe()
	}
}

// Close drops all viewers and stops the Google stream.
func (r *Relay) Close() {
	r.mu.Lock()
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
