// Package live opens a WebRTC live stream to a Nest camera through the SDM
// API and receives its media with Pion. The agent sits between Google and
// the viewer: Google only accepts offers in its own shape (audio, video and
// a data channel, all candidates gathered), which a Hub viewer's offer is
// not, so the agent terminates Google's stream and passes the media on.
package live

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"

	"github.com/uug-ai/doorbell/internal/sdm"
)

// Streamer opens and extends WebRTC streams; *sdm.Client implements it.
type Streamer interface {
	GenerateWebRTCStream(ctx context.Context, device, offerSDP string) (sdm.Stream, error)
	ExtendWebRTCStream(ctx context.Context, device, mediaSessionID string) (sdm.Stream, error)
	StopWebRTCStream(ctx context.Context, device, mediaSessionID string) error
}

// Track is a remote track Google sends.
type Track struct {
	Kind  string // audio or video
	Codec string // MIME type, e.g. video/H264
	Track *webrtc.TrackRemote
}

// Session is one live stream from a camera.
type Session struct {
	pc       *webrtc.PeerConnection
	streamer Streamer
	device   string
	log      *slog.Logger

	mu        sync.Mutex
	sessionID string
	expires   time.Time

	videoSSRC atomic.Uint32
	noExtend  atomic.Bool // a battery doorbell: Google cannot extend its streams

	connected chan struct{}
	failed    chan error
	closedCh  chan struct{}
	once      sync.Once
	closed    atomic.Bool
	cancel    context.CancelFunc
	done      chan struct{}
}

// Offer builds the offer Google expects: audio and video receive-only, then
// a data channel, with ICE gathering complete.
func Offer(ctx context.Context, pc *webrtc.PeerConnection) (string, error) {
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		return "", err
	}
	if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo,
		webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		return "", err
	}
	if _, err := pc.CreateDataChannel("dataSendChannel", nil); err != nil {
		return "", err
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return "", err
	}
	select {
	case <-gathered:
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(10 * time.Second):
		// Send what was gathered so far; host candidates are enough on most
		// networks.
	}
	return pc.LocalDescription().SDP, nil
}

// Open starts a stream from the camera (an SDM device resource name).
// onTrack is called for every track Google sends; read its RTP packets
// until the track ends. The stream is extended until Close.
func Open(ctx context.Context, streamer Streamer, device string, onTrack func(Track), log *slog.Logger) (*Session, error) {
	return OpenWith(ctx, streamer, device, onTrack, log, Options{})
}

// OpenWith is Open with options.
func OpenWith(ctx context.Context, streamer Streamer, device string, onTrack func(Track), log *slog.Logger, opts Options) (*Session, error) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{
		ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:stun.l.google.com:19302"}}},
	})
	if err != nil {
		return nil, err
	}
	s := &Session{
		pc: pc, streamer: streamer, device: device, log: log,
		connected: make(chan struct{}), failed: make(chan error, 1), done: make(chan struct{}),
		closedCh: make(chan struct{}),
	}
	s.noExtend.Store(opts.NoExtend)
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if t.Kind() == webrtc.RTPCodecTypeVideo {
			s.videoSSRC.Store(uint32(t.SSRC()))
		}
		if onTrack != nil {
			onTrack(Track{Kind: t.Kind().String(), Codec: t.Codec().MimeType, Track: t})
		}
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		log.Debug("live stream connection", "state", state.String())
		switch state {
		case webrtc.PeerConnectionStateConnected:
			s.once.Do(func() { close(s.connected) })
		case webrtc.PeerConnectionStateFailed:
			select {
			case s.failed <- errors.New("WebRTC connection to Google failed"):
			default:
			}
		}
	})

	offer, err := Offer(ctx, pc)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("build offer: %w", err)
	}
	stream, err := streamer.GenerateWebRTCStream(ctx, device, offer)
	if err != nil {
		pc.Close()
		return nil, fmt.Errorf("open live stream: %w", err)
	}
	s.sessionID, s.expires = stream.MediaSessionID, stream.ExpiresAt
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: stream.AnswerSDP}); err != nil {
		s.stop()
		return nil, fmt.Errorf("apply Google's answer: %w", err)
	}

	keepCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go s.keepAlive(keepCtx)
	return s, nil
}

// WaitConnected blocks until media can flow, the connection fails, or ctx
// ends.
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

// RequestKeyframe asks the camera for a full frame (RTCP PLI), so a viewer
// that joins mid-stream gets a picture straight away.
func (s *Session) RequestKeyframe() {
	if ssrc := s.videoSSRC.Load(); ssrc != 0 {
		_ = s.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
	}
}

// ErrStreamLimit ends a battery doorbell's stream: Google cannot extend it
// past its five minutes.
var ErrStreamLimit = errors.New("battery doorbell stream reached Google's limit")

// Options adjust a stream.
type Options struct {
	// NoExtend skips ExtendWebRtcStream (a battery doorbell): the stream
	// ends with ErrStreamLimit when it expires.
	NoExtend bool
}

// NoExtend reports whether the stream cannot be extended: asked for in
// Options, or learned from Google's answer (a battery doorbell).
func (s *Session) NoExtend() bool { return s.noExtend.Load() }

// Failed reports a connection failure after the stream started.
func (s *Session) Failed() <-chan error { return s.failed }

// Done is closed once the session is closed.
func (s *Session) Done() <-chan struct{} { return s.closedCh }

// keepAlive extends the stream 30 seconds before Google would end it. A
// battery doorbell's stream cannot be extended: it fails with
// ErrStreamLimit when it expires, and the camera can go back to sleep.
func (s *Session) keepAlive(ctx context.Context) {
	defer close(s.done)
	for {
		s.mu.Lock()
		expires := s.expires
		s.mu.Unlock()
		if s.noExtend.Load() {
			s.endAtExpiry(ctx, expires)
			return
		}
		wait := time.Until(expires) - 30*time.Second
		if expires.IsZero() || wait < 0 {
			wait = 4 * time.Minute
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		s.mu.Lock()
		id := s.sessionID
		s.mu.Unlock()
		stream, err := s.streamer.ExtendWebRTCStream(ctx, s.device, id)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if sdm.ExtendUnsupported(err) {
				s.log.Info("battery doorbell: its live stream cannot be extended, it ends at expiry", "expires", expires)
				s.noExtend.Store(true)
				continue
			}
			s.log.Warn("could not extend live stream", "error", err)
			select {
			case s.failed <- fmt.Errorf("extend live stream: %w", err):
			default:
			}
			return
		}
		s.mu.Lock()
		if stream.MediaSessionID != "" {
			s.sessionID = stream.MediaSessionID
		}
		s.expires = stream.ExpiresAt
		s.mu.Unlock()
		s.log.Debug("live stream extended", "expires", stream.ExpiresAt)
	}
}

// endAtExpiry reports ErrStreamLimit once the stream expires.
func (s *Session) endAtExpiry(ctx context.Context, expires time.Time) {
	wait := time.Until(expires)
	if expires.IsZero() {
		wait = 5 * time.Minute
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(max(wait, 0)):
	}
	select {
	case s.failed <- ErrStreamLimit:
	default:
	}
}

func (s *Session) stop() {
	s.mu.Lock()
	id := s.sessionID
	s.mu.Unlock()
	if id != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s.streamer.StopWebRTCStream(ctx, s.device, id); err != nil {
			s.log.Debug("could not stop live stream", "error", err)
		}
		cancel()
	}
	_ = s.pc.Close()
}

// Close stops the stream at Google and closes the connection.
func (s *Session) Close() {
	if !s.closed.CompareAndSwap(false, true) {
		return
	}
	defer close(s.closedCh)
	if s.cancel != nil {
		s.cancel()
		<-s.done
	}
	s.stop()
}
