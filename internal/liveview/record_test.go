package liveview

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"

	"github.com/uug-ai/doorbell/internal/agent"
	"github.com/uug-ai/doorbell/internal/hubmqtt"
	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/record"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// hub records what the agent publishes.
type hub struct {
	mu   sync.Mutex
	sent []string
	ch   chan string
}

func (h *hub) Publish(deviceID, action string, value map[string]any) error {
	msg := deviceID + " " + action
	if action == "recording" {
		if value["recording"] == true {
			msg += " true"
		} else {
			msg += " false"
		}
	}
	h.mu.Lock()
	h.sent = append(h.sent, msg)
	h.mu.Unlock()
	h.ch <- msg
	return nil
}

// camera stands in for a relay: it sends keyframes to the recording.
type camera struct {
	t       *testing.T
	mu      sync.Mutex
	stop    chan struct{}
	starts  int
	stopped int
}

func (c *camera) StartRecording(sink live.VideoSink) error {
	key, err := os.ReadFile("../live/assets/placeholder.h264")
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.starts++
	stop := make(chan struct{})
	c.stop = stop
	c.mu.Unlock()
	go func() {
		p := rtp.NewPacketizer(1200, 96, 7, &codecs.H264Payloader{}, rtp.NewRandomSequencer(), 90000)
		tick := time.NewTicker(time.Second / 30) // 3000 ticks at 90 kHz
		defer tick.Stop()
		for {
			for _, pkt := range p.Packetize(key, 3000) {
				sink.WriteVideoRTP(7, pkt)
			}
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	return nil
}

func (c *camera) StopRecording(live.VideoSink) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stopped++
	if c.stop != nil {
		close(c.stop)
		c.stop = nil
	}
}

type delivered struct {
	cam agent.Camera
	f   record.File
}

func setup(t *testing.T, cfg RecordingConfig) (*Service, *hub, *camera, chan delivered) {
	t.Helper()
	front := agent.Camera{ID: "n1", Label: "Front door", Key: "front"}
	h := &hub{ch: make(chan string, 16)}
	cam := &camera{t: t}
	out := make(chan delivered, 4)
	cfg.Dir = t.TempDir()
	cfg.Deliver = func(ctx context.Context, c agent.Camera, f record.File) error {
		out <- delivered{c, f}
		return nil
	}
	s := &Service{
		Cameras:   func() []agent.Camera { return []agent.Camera{front} },
		Log:       quiet,
		Recording: cfg,
		recordSource: func(c agent.Camera) (recordSource, error) {
			return cam, nil
		},
	}
	s.SetPublisher(h)
	return s, h, cam, out
}

func record_(s *Service, recording, heartbeat bool) {
	s.Handle("front", hubmqtt.Payload{Action: "record", Value: map[string]any{
		"timestamp": time.Now().Unix(), "recording": recording, "heartbeat": heartbeat,
	}})
}

func expect(t *testing.T, h *hub, want string) {
	t.Helper()
	select {
	case got := <-h.ch:
		if got != want {
			t.Fatalf("published %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("nothing published, want %q", want)
	}
}

func TestRecordStartStop(t *testing.T) {
	s, h, cam, out := setup(t, RecordingConfig{})
	defer s.Close()

	record_(s, true, false)
	expect(t, h, "front recording true")
	record_(s, true, true) // keep-alive
	record_(s, true, false)
	expect(t, h, "front recording true") // a second viewer gets the badge
	time.Sleep(300 * time.Millisecond)
	record_(s, false, false)
	expect(t, h, "front recording false")

	select {
	case d := <-out:
		if d.cam.Key != "front" || d.f.Duration <= 0 {
			t.Fatalf("delivered %+v", d)
		}
		if filepath.Base(d.f.Path) != recordingName(d.f.Start, "front") {
			t.Fatalf("file %s, start %s", d.f.Path, d.f.Start)
		}
		if _, err := os.Stat(d.f.Path); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recording not delivered")
	}
	cam.mu.Lock()
	defer cam.mu.Unlock()
	if cam.starts != 1 || cam.stopped != 1 {
		t.Fatalf("camera started %d, stopped %d", cam.starts, cam.stopped)
	}
}

func TestRecordStopsWithoutKeepAlive(t *testing.T) {
	s, h, _, out := setup(t, RecordingConfig{HeartbeatTimeout: 300 * time.Millisecond})
	defer s.Close()

	record_(s, true, false)
	expect(t, h, "front recording true")
	record_(s, true, true) // the viewer sends one keep-alive, then leaves
	expect(t, h, "front recording false")
	select {
	case <-out:
	case <-time.After(5 * time.Second):
		t.Fatal("recording not delivered")
	}
	// A late keep-alive does not start a new recording, and corrects a
	// viewer that still shows REC.
	record_(s, true, true)
	expect(t, h, "front recording false")
	s.mu.Lock()
	n := len(s.recordings)
	s.mu.Unlock()
	if n != 0 {
		t.Fatal("keep-alive started a recording")
	}
}

func TestRecordStopsAtMaxDuration(t *testing.T) {
	s, h, _, out := setup(t, RecordingConfig{MaxDuration: 500 * time.Millisecond})
	defer s.Close()

	record_(s, true, false)
	expect(t, h, "front recording true")
	expect(t, h, "front recording false")
	select {
	case d := <-out:
		if d.f.Duration > 2*time.Second {
			t.Fatalf("duration %s", d.f.Duration)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("recording not delivered")
	}
}

func TestRecordFinishedOnClose(t *testing.T) {
	s, h, _, out := setup(t, RecordingConfig{})
	record_(s, true, false)
	expect(t, h, "front recording true")
	time.Sleep(200 * time.Millisecond)
	s.Close()
	expect(t, h, "front recording false")
	select {
	case <-out:
	default:
		t.Fatal("Close did not deliver the running recording")
	}
}

func TestRecordIgnoredForOtherDevicesAndWhenOff(t *testing.T) {
	s, h, _, _ := setup(t, RecordingConfig{})
	s.Handle("someone-else", hubmqtt.Payload{Action: "record", Value: map[string]any{"recording": true}})
	s.Recording.Dir = ""
	record_(s, true, false)
	time.Sleep(100 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.sent) != 0 {
		t.Fatalf("published %v", h.sent)
	}
}
