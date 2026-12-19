package live

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/uug-ai/doorbell/internal/sdm"
)

// hub stands in for Hub's MQTT signaling and a browser viewer.
type hub struct {
	mu         sync.Mutex
	answers    map[string]string
	candidates map[string][]string
	got        chan struct{}
}

func (h *hub) SendAnswer(key, session, sdp string) error {
	h.mu.Lock()
	h.answers[session] = sdp
	h.mu.Unlock()
	h.got <- struct{}{}
	return nil
}

func (h *hub) SendCandidate(key, session, c string) error {
	h.mu.Lock()
	h.candidates[session] = append(h.candidates[session], c)
	h.mu.Unlock()
	return nil
}

func TestRelayServesViewer(t *testing.T) {
	cam := &camera{expires: 5 * time.Minute}
	h := &hub{answers: map[string]string{}, candidates: map[string][]string{}, got: make(chan struct{}, 4)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := NewRelay("front-door", SDMOpener{Streamer: cam, Device: "enterprises/p/devices/d"}, h, RelayConfig{IdleStop: 300 * time.Millisecond}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	// The browser: receive-only video and audio, like Hub's viewer.
	browser, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := browser.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	gotVideo := make(chan string, 1)
	browser.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if _, _, err := tr.ReadRTP(); err == nil {
			select {
			case gotVideo <- tr.Codec().MimeType:
			default:
			}
		}
	})
	offer, _ := browser.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(browser)
	_ = browser.SetLocalDescription(offer)
	<-gathered
	b64 := base64.StdEncoding.EncodeToString([]byte(browser.LocalDescription().SDP))

	if err := r.HandleOffer("s1", b64); err != nil {
		t.Fatal(err)
	}
	if err := r.HandleOffer("s1", b64); err != nil { // Hub republishes
		t.Fatal(err)
	}
	<-h.got
	h.mu.Lock()
	answer, _ := base64.StdEncoding.DecodeString(h.answers["s1"])
	h.mu.Unlock()
	if err := browser.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: string(answer)}); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	cands := append([]string(nil), h.candidates["s1"]...)
	h.mu.Unlock()
	for _, c := range cands {
		init, _ := decodeCandidate(c)
		_ = browser.AddICECandidate(init)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Wait for the relay to open Google's stream, then let the camera send.
	for cam.videoTrack() == nil && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	go func() {
		nal := []byte{0, 0, 0, 1, 0x65, 0x88, 0x84, 0x00}
		for ctx.Err() == nil {
			_ = cam.videoTrack().WriteSample(mediaSample(nal))
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case mime := <-gotVideo:
		if !strings.EqualFold(mime, webrtc.MimeTypeH264) {
			t.Fatalf("viewer got %s", mime)
		}
	case <-ctx.Done():
		t.Fatal("viewer received no video")
	}
	if n := r.Viewers(); n != 1 {
		t.Fatalf("viewers %d", n)
	}

	// The viewer leaves: the Google stream stops after IdleStop.
	browser.Close()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		cam.mu.Lock()
		calls := strings.Join(cam.calls, ",")
		cam.mu.Unlock()
		if strings.HasSuffix(calls, "stop m1") {
			if strings.Count(calls, "generate") != 1 {
				t.Fatalf("one Google stream per camera, calls %s", calls)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("Google stream not stopped after the last viewer left: %v (viewers %d)", cam.calls, r.Viewers())
}

func TestDecodeSDPAndCandidate(t *testing.T) {
	sdp := "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\n"
	once := base64.StdEncoding.EncodeToString([]byte(sdp))
	twice := base64.StdEncoding.EncodeToString([]byte(once))
	for _, in := range []string{sdp, once, twice} {
		if got, err := decodeSDP(in); err != nil || got != sdp {
			t.Errorf("decodeSDP(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := decodeSDP("bm9wZQ=="); err == nil {
		t.Error("non-SDP must fail")
	}
	if c, ok := decodeCandidate("candidate:1 1 udp 1 1.2.3.4 5 typ host"); !ok || c.Candidate == "" {
		t.Error("bare candidate line")
	}
	if c, ok := decodeCandidate(`{"candidate":"candidate:1 1 udp 1 1.2.3.4 5 typ host","sdpMid":"0"}`); !ok || *c.SDPMid != "0" {
		t.Error("JSON candidate")
	}
	if _, ok := decodeCandidate(""); ok {
		t.Error("empty candidate")
	}
}

// sink stands in for a recording.
type sink struct {
	packets chan uint32
}

func (s *sink) WriteVideoRTP(ssrc uint32, pkt *rtp.Packet) {
	select {
	case s.packets <- ssrc:
	default:
	}
}

func (s *sink) WaitingForKeyframe() bool { return false }

func TestRelayRecordsWithoutViewers(t *testing.T) {
	cam := &camera{expires: 5 * time.Minute}
	h := &hub{answers: map[string]string{}, candidates: map[string][]string{}, got: make(chan struct{}, 4)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := NewRelay("front-door", SDMOpener{Streamer: cam, Device: "enterprises/p/devices/d"}, h, RelayConfig{IdleStop: 200 * time.Millisecond}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	s := &sink{packets: make(chan uint32, 16)}
	if err := r.StartRecording(s); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// The recording alone opens the Google stream.
	for cam.videoTrack() == nil && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	go func() {
		nal := []byte{0, 0, 0, 1, 0x65, 0x88, 0x84, 0x00}
		for ctx.Err() == nil {
			if tr := cam.videoTrack(); tr != nil {
				_ = tr.WriteSample(mediaSample(nal))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-s.packets:
	case <-ctx.Done():
		t.Fatal("recording received no video")
	}

	// No viewers, but recording: the stream stays up past IdleStop.
	time.Sleep(600 * time.Millisecond)
	cam.mu.Lock()
	calls := strings.Join(cam.calls, ",")
	cam.mu.Unlock()
	if strings.Contains(calls, "stop") {
		t.Fatalf("Google stream stopped while recording: %s", calls)
	}

	// Recording stops: the stream stops IdleStop later.
	r.StopRecording(s)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		cam.mu.Lock()
		calls = strings.Join(cam.calls, ",")
		cam.mu.Unlock()
		if strings.HasSuffix(calls, "stop m1") {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("Google stream not stopped after the recording: %s", calls)
}

// A late StopRecording of a replaced recording must not stop the new one.
func TestRelayStopRecordingIgnoresReplacedSink(t *testing.T) {
	cam := &camera{expires: 5 * time.Minute}
	h := &hub{answers: map[string]string{}, candidates: map[string][]string{}, got: make(chan struct{}, 4)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := NewRelay("front-door", SDMOpener{Streamer: cam, Device: "enterprises/p/devices/d"}, h, RelayConfig{IdleStop: 200 * time.Millisecond}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	old, current := &sink{packets: make(chan uint32, 1)}, &sink{packets: make(chan uint32, 1)}
	if err := r.StartRecording(old); err != nil {
		t.Fatal(err)
	}
	if err := r.StartRecording(current); err != nil {
		t.Fatal(err)
	}
	r.StopRecording(old)
	r.mu.Lock()
	recording := r.recording
	r.mu.Unlock()
	if b := r.sink.Load(); !recording || b == nil || b.VideoSink != current {
		t.Fatalf("the current recording was stopped (recording=%v)", recording)
	}
	r.StopRecording(current)
	if r.sink.Load() != nil {
		t.Fatal("recording not stopped")
	}
}

// viewerOffer is a Hub viewer's offer, base64 encoded.
func viewerOffer(t *testing.T) string {
	t.Helper()
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			t.Fatal(err)
		}
	}
	offer, _ := pc.CreateOffer(nil)
	gathered := webrtc.GatheringCompletePromise(pc)
	_ = pc.SetLocalDescription(offer)
	<-gathered
	return base64.StdEncoding.EncodeToString([]byte(pc.LocalDescription().SDP))
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRelayBacksOffAfterRefusal(t *testing.T) {
	cam := &camera{expires: 5 * time.Minute, refuse: &sdm.StatusError{Status: 400, Body: `{"error":{"code":400,"message":"The camera is not available for streaming."}}`}}
	h := &hub{answers: map[string]string{}, candidates: map[string][]string{}, got: make(chan struct{}, 8)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := NewRelay("front-door", SDMOpener{Streamer: cam, Device: "enterprises/p/devices/d"}, h, RelayConfig{RefusalBackoff: 400 * time.Millisecond, MaxRefusalBackoff: time.Second}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if err := r.HandleOffer("s1", viewerOffer(t)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the viewer to be dropped", func() bool { return cam.generates() == 1 && r.Viewers() == 0 })

	// The viewer asks again at once: declined without asking Google.
	if err := r.HandleOffer("s2", viewerOffer(t)); !errors.Is(err, ErrBackingOff) {
		t.Fatalf("err %v, want ErrBackingOff", err)
	}
	if err := r.StartRecording(&sink{packets: make(chan uint32, 1)}); !errors.Is(err, ErrBackingOff) {
		t.Fatalf("recording err %v, want ErrBackingOff", err)
	}
	if n := cam.generates(); n != 1 {
		t.Fatalf("asked Google %d times during the backoff", n)
	}

	// After the backoff it asks again; refused again, the backoff doubles.
	time.Sleep(450 * time.Millisecond)
	if err := r.HandleOffer("s3", viewerOffer(t)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the second refusal", func() bool { return cam.generates() == 2 && r.Viewers() == 0 })
	r.mu.Lock()
	backoff := r.backoff
	r.mu.Unlock()
	if backoff != 800*time.Millisecond {
		t.Fatalf("backoff %s, want 800ms", backoff)
	}

	// The camera wakes up: a stream opens and the backoff resets.
	cam.mu.Lock()
	cam.refuse = nil
	cam.mu.Unlock()
	time.Sleep(850 * time.Millisecond)
	if err := r.HandleOffer("s4", viewerOffer(t)); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the stream", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.session != nil
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backoff != 0 || !r.backoffUntil.IsZero() {
		t.Fatalf("backoff not reset: %s until %s", r.backoff, r.backoffUntil)
	}
}

func TestRelayBatteryStreamIsNotReopenedForViewers(t *testing.T) {
	cam := &camera{expires: 400 * time.Millisecond}
	h := &hub{answers: map[string]string{}, candidates: map[string][]string{}, got: make(chan struct{}, 8)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r, err := NewRelay("front-door", SDMOpener{Streamer: cam, Device: "enterprises/p/devices/d"}, h, RelayConfig{}, log)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.mu.Lock()
	r.battery = true // learned from an earlier stream
	r.mu.Unlock()
	if d := func() time.Duration { r.mu.Lock(); defer r.mu.Unlock(); return r.idleStop() }(); d != 3*time.Second {
		t.Fatalf("battery idle stop %s", d)
	}

	if err := r.HandleOffer("s1", viewerOffer(t)); err != nil {
		t.Fatal(err)
	}
	// The stream reaches its limit: the viewer is dropped, nothing reopens.
	waitUntil(t, "the stream to end", func() bool {
		cam.mu.Lock()
		defer cam.mu.Unlock()
		return strings.HasSuffix(strings.Join(cam.calls, ","), "stop m1")
	})
	waitUntil(t, "the viewer to be dropped", func() bool { return r.Viewers() == 0 })
	time.Sleep(2500 * time.Millisecond)
	cam.mu.Lock()
	defer cam.mu.Unlock()
	if calls := strings.Join(cam.calls, ","); calls != "generate,stop m1" {
		t.Fatalf("calls %s, want one stream and no extend or reopen", calls)
	}
}
