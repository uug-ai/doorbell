package ring

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"github.com/uug-ai/doorbell/internal/live"
)

// signalURL is Ring's live view signalling websocket.
const signalURL = "wss://api.prod.signalling.ring.devices.a2z.com/ws"

// iceServers are the STUN servers the Ring app uses (Ring streams through
// Amazon Kinesis Video).
var iceServers = []webrtc.ICEServer{{URLs: []string{
	"stun:stun.kinesisvideo.us-east-1.amazonaws.com:443",
	"stun:stun.l.google.com:19302",
}}}

// Opener opens a Ring camera's live stream (live.Opener).
type Opener struct {
	Client  *Client
	Device  int64
	Battery bool
	// SignalURL overrides the signalling websocket (tests).
	SignalURL string
}

// message is a signalling message, both ways.
type message struct {
	Method   string         `json:"method"`
	DialogID string         `json:"dialog_id,omitempty"`
	Body     map[string]any `json:"body"`
}

// Session is one live stream from a Ring camera (live.Upstream).
type Session struct {
	pc       *webrtc.PeerConnection
	ws       *websocket.Conn
	device   int64
	dialogID string
	battery  bool
	log      *slog.Logger

	wmu       sync.Mutex // websocket writes
	mu        sync.Mutex
	sessionID string

	videoSSRC atomic.Uint32
	answer    chan string
	connected chan struct{}
	failed    chan error
	closedCh  chan struct{}
	once      sync.Once
	closed    atomic.Bool
}

// Open implements live.Opener: it asks Ring for a live view with an offer
// (audio both ways, as the app sends, and video to us), trickles ICE
// candidates, and returns once Ring answered.
func (o Opener) Open(ctx context.Context, onTrack func(live.Track), log *slog.Logger, opts live.Options) (live.Upstream, error) {
	ticket, err := o.Client.SignalTicket(ctx)
	if err != nil {
		var se *StatusError
		if errors.As(err, &se) && se.Status == http.StatusTooManyRequests {
			return nil, fmt.Errorf("%w: %v", live.ErrRefused, err)
		}
		return nil, fmt.Errorf("live view ticket: %w", err)
	}
	base := o.SignalURL
	if base == "" {
		base = signalURL
	}
	q := url.Values{}
	q.Set("api_version", "4.0")
	q.Set("auth_type", "ring_solutions")
	q.Set("client_id", "ring_site-"+NewHardwareID())
	q.Set("token", ticket)
	dialer := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	ws, _, err := dialer.DialContext(ctx, base+"?"+q.Encode(), http.Header{"User-Agent": {userAgent}})
	if err != nil {
		return nil, fmt.Errorf("connect to Ring signalling: %w", err)
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{ICEServers: iceServers})
	if err != nil {
		ws.Close()
		return nil, err
	}
	s := &Session{
		pc: pc, ws: ws, device: o.Device, dialogID: NewHardwareID(), battery: o.Battery || opts.NoExtend, log: log,
		answer: make(chan string, 1), connected: make(chan struct{}), failed: make(chan error, 1), closedCh: make(chan struct{}),
	}
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if t.Kind() == webrtc.RTPCodecTypeVideo {
			s.videoSSRC.Store(uint32(t.SSRC()))
		}
		if onTrack != nil {
			onTrack(live.Track{Kind: t.Kind().String(), Codec: t.Codec().MimeType, Track: t})
		}
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Debug("Ring live stream connection", "state", state.String())
		switch state {
		case webrtc.PeerConnectionStateConnected:
			s.once.Do(func() { close(s.connected) })
		case webrtc.PeerConnectionStateFailed:
			s.fail(errors.New("WebRTC connection to Ring failed"))
		}
	})

	// Candidates found before the offer is sent wait for it.
	var offerSent atomic.Bool
	var pendingMu sync.Mutex
	var pending []webrtc.ICECandidateInit
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		init := c.ToJSON()
		pendingMu.Lock()
		if !offerSent.Load() {
			pending = append(pending, init)
			pendingMu.Unlock()
			return
		}
		pendingMu.Unlock()
		s.sendCandidate(init)
	})

	fail := func(err error) (live.Upstream, error) {
		s.Close()
		return nil, err
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv}); err != nil {
		return fail(err)
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		return fail(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fail(err)
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return fail(err)
	}
	go s.readLoop()
	go s.pingLoop()
	if err := s.send("live_view", map[string]any{
		"stream_options": map[string]bool{"audio_enabled": true, "video_enabled": true},
		"sdp":            offer.SDP,
	}); err != nil {
		return fail(fmt.Errorf("ask Ring for a live view: %w", err))
	}
	pendingMu.Lock()
	offerSent.Store(true)
	queued := pending
	pending = nil
	pendingMu.Unlock()
	for _, c := range queued {
		s.sendCandidate(c)
	}

	select {
	case sdp := <-s.answer:
		if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp}); err != nil {
			return fail(fmt.Errorf("apply Ring's answer: %w", err))
		}
	case err := <-s.failed:
		return fail(err)
	case <-ctx.Done():
		return fail(fmt.Errorf("no answer from Ring: %w", ctx.Err()))
	}
	if err := s.send("activate_session", nil); err != nil {
		return fail(err)
	}
	if err := s.send("stream_options", map[string]any{"audio_enabled": true, "video_enabled": true}); err != nil {
		return fail(err)
	}
	return s, nil
}

func (s *Session) send(method string, body map[string]any) error {
	if body == nil {
		body = map[string]any{}
	}
	body["doorbot_id"] = s.device
	s.mu.Lock()
	if s.sessionID != "" {
		body["session_id"] = s.sessionID
	}
	s.mu.Unlock()
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_ = s.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return s.ws.WriteJSON(message{Method: method, DialogID: s.dialogID, Body: body})
}

func (s *Session) sendCandidate(c webrtc.ICECandidateInit) {
	if c.Candidate == "" {
		return
	}
	line := 0
	if c.SDPMLineIndex != nil {
		line = int(*c.SDPMLineIndex)
	}
	if err := s.send("ice", map[string]any{"ice": c.Candidate, "mlineindex": line}); err != nil {
		s.log.Debug("could not send candidate to Ring", "error", err)
	}
}

// readLoop handles Ring's signalling messages until the websocket closes.
func (s *Session) readLoop() {
	for {
		var msg message
		if err := s.ws.ReadJSON(&msg); err != nil {
			if !s.closed.Load() {
				s.fail(fmt.Errorf("Ring signalling closed: %w", err))
			}
			return
		}
		if !s.handle(msg) {
			return
		}
	}
}

// handle takes one message; false ends the stream.
func (s *Session) handle(msg message) bool {
	if id, ok := msg.Body["doorbot_id"]; ok && !sameID(id, s.device) {
		return true
	}
	if id, _ := msg.Body["session_id"].(string); id != "" {
		s.mu.Lock()
		switch {
		case s.sessionID == "" && (msg.Method == "session_created" || msg.Method == "session_started"):
			s.sessionID = id
		case s.sessionID != "" && id != s.sessionID:
			s.mu.Unlock()
			return true
		}
		s.mu.Unlock()
	}
	switch msg.Method {
	case "sdp":
		if sdp, _ := msg.Body["sdp"].(string); sdp != "" {
			select {
			case s.answer <- sdp:
			default:
			}
		}
	case "ice":
		c, _ := msg.Body["ice"].(string)
		if c == "" {
			return true
		}
		init := webrtc.ICECandidateInit{Candidate: c}
		if n, ok := msg.Body["mlineindex"].(float64); ok {
			idx := uint16(n)
			init.SDPMLineIndex = &idx
		}
		if err := s.pc.AddICECandidate(init); err != nil {
			s.log.Debug("could not add Ring candidate", "error", err)
		}
	case "notification":
		if ok, _ := msg.Body["is_ok"].(bool); !ok {
			s.log.Warn("Ring live view notification", "text", msg.Body["text"])
		}
	case "close":
		s.fail(closeError(msg.Body, s.battery))
		return false
	}
	return true
}

// closeError turns Ring's close message into the stream's end: a battery
// camera's stream ends at its limit (live.ErrStreamLimit), so the relay does
// not wake it again for viewers who left.
func closeError(body map[string]any, battery bool) error {
	var code float64
	var text string
	if r, ok := body["reason"].(map[string]any); ok {
		code, _ = r["code"].(float64)
		text, _ = r["text"].(string)
	}
	if battery {
		return fmt.Errorf("%w (Ring closed it: %d %s)", live.ErrStreamLimit, int(code), text)
	}
	return fmt.Errorf("Ring closed the live stream: %d %s", int(code), text)
}

func sameID(v any, id int64) bool {
	switch n := v.(type) {
	case float64:
		return int64(n) == id
	case string:
		return n == strconv.FormatInt(id, 10)
	}
	return false
}

func (s *Session) pingLoop() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-s.closedCh:
			return
		case <-tick.C:
		}
		if err := s.send("ping", nil); err != nil {
			return
		}
	}
}

func (s *Session) fail(err error) {
	select {
	case s.failed <- err:
	default:
	}
}

// WaitConnected implements live.Upstream.
func (s *Session) WaitConnected(ctx context.Context) error {
	select {
	case <-s.connected:
		return nil
	case err := <-s.failed:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// RequestKeyframe asks the camera for a full frame (RTCP PLI).
func (s *Session) RequestKeyframe() {
	if ssrc := s.videoSSRC.Load(); ssrc != 0 {
		_ = s.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
	}
}

// Failed implements live.Upstream.
func (s *Session) Failed() <-chan error { return s.failed }

// Done implements live.Upstream.
func (s *Session) Done() <-chan struct{} { return s.closedCh }

// NoExtend reports a battery camera.
func (s *Session) NoExtend() bool { return s.battery }

// Close ends the live view at Ring and closes the connection.
func (s *Session) Close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	_ = s.send("close", map[string]any{"reason": map[string]any{"code": 0, "text": ""}})
	close(s.closedCh)
	_ = s.ws.Close()
	_ = s.pc.Close()
}
