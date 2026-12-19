package live

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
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
	r, err := NewRelay("front-door", "enterprises/p/devices/d", cam, h, RelayConfig{IdleStop: 300 * time.Millisecond}, log)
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
	r, err := NewRelay("front-door", "enterprises/p/devices/d", cam, h, RelayConfig{IdleStop: 200 * time.Millisecond}, log)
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
	r, err := NewRelay("front-door", "enterprises/p/devices/d", cam, h, RelayConfig{IdleStop: 200 * time.Millisecond}, log)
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
