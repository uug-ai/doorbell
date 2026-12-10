package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/uug-ai/doorbell/internal/checkpoint"
	"github.com/uug-ai/doorbell/internal/config"
	"github.com/uug-ai/doorbell/internal/google"
	"github.com/uug-ai/doorbell/internal/heartbeat"
	"github.com/uug-ai/doorbell/internal/mp4"
	"github.com/uug-ai/doorbell/internal/nest"
	"github.com/uug-ai/doorbell/internal/upload"
)

const cameraTrait = "action.devices.traits.CameraStream"

func nestCam(id, name string) google.Device {
	return google.Device{ID: id, Name: name, Model: "Nest Doorbell (battery)", Traits: []string{cameraTrait}}
}

func TestCameras(t *testing.T) {
	light := google.Device{ID: "l1", Name: "Hall", Model: "Hue", Traits: []string{"action.devices.traits.OnOff"}}
	other := google.Device{ID: "x1", Name: "Porch", Model: "Arlo", Traits: []string{cameraTrait}}

	one := Cameras([]google.Device{light, nestCam("AVP1", "Front door"), other}, config.Config{DeviceKey: "home", DeviceName: "Doorbell"})
	if len(one) != 1 || one[0].Key != "home" || one[0].Name != "Doorbell" || one[0].Label != "Front door" {
		t.Fatalf("single camera: %+v", one)
	}

	cfg := config.Config{DeviceKey: "home", Cameras: []config.Camera{{Match: "front door", Key: "fd"}, {Match: "AVP3", Key: "-"}}}
	several := Cameras([]google.Device{nestCam("AVP1", "Front door"), nestCam("AVP2", "Back Garden!"), nestCam("AVP3", "Garage"), nestCam("AVPXYZ123456", "")}, cfg)
	want := []string{"fd", "home-back-garden", "", "home-123456"}
	if len(several) != len(want) {
		t.Fatalf("%+v", several)
	}
	for i, w := range want {
		if several[i].Key != w {
			t.Errorf("camera %d key %q, want %q", i, several[i].Key, w)
		}
	}
	// A mapped camera shows its key in Hub; others keep the Google name.
	if several[0].Name != "fd" || several[0].Label != "Front door" || several[1].Name != "Back Garden!" {
		t.Errorf("names: %q (label %q), %q", several[0].Name, several[0].Label, several[1].Name)
	}
}

func TestPending(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	ev := func(ago, dur time.Duration) nest.Event { return nest.Event{Start: now.Add(-ago), Duration: dur} }
	events := []nest.Event{
		ev(10*time.Minute, 20*time.Second),          // done
		ev(30*time.Minute, 10*time.Second),          // pending
		ev(5*time.Hour, 10*time.Second),             // before backlog
		ev(40*time.Second, 25*time.Second),          // ended 15s ago: still settling
		ev(2*time.Minute, 30*time.Second),           // pending
		ev(20*time.Second, 0),                       // just started
		ev(2*time.Hour+59*time.Minute, time.Second), // pending
	}
	done := RecordingName(events[0], "k")
	got := Pending(events, Filter{
		Now: now, Since: now.Add(-3 * time.Hour), Settle: 30 * time.Second, Key: "k",
		Done: func(name string) bool { return name == done },
	})
	if len(got) != 3 || !got[0].Start.Equal(events[6].Start) || !got[1].Start.Equal(events[1].Start) || !got[2].Start.Equal(events[4].Start) {
		t.Fatalf("pending %+v", got)
	}
}

// fakeSource serves a fixed camera list and events; downloads copy the MP4
// test fixture.
type fakeSource struct {
	devices     []google.Device
	events      map[string][]nest.Event
	devicesErr  error
	mu          sync.Mutex
	downloads   []string
	failOnStart time.Time
}

func (f *fakeSource) Devices(context.Context) ([]google.Device, error) {
	return f.devices, f.devicesErr
}

func (f *fakeSource) Events(_ context.Context, id string, _, _ time.Time) ([]nest.Event, error) {
	return f.events[id], nil
}

func (f *fakeSource) Download(_ context.Context, id string, start, end time.Time, dst string) (int64, error) {
	f.mu.Lock()
	f.downloads = append(f.downloads, id+"@"+start.Format(time.RFC3339))
	f.mu.Unlock()
	if start.Equal(f.failOnStart) {
		return 0, errors.New("HTTP 500")
	}
	src, err := os.Open("../mp4/testdata/blackvue_like.mp4")
	if err != nil {
		return 0, err
	}
	defer src.Close()
	out, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	defer out.Close()
	return io.Copy(out, src)
}

type fakeUploader struct {
	got []upload.Recording
	err error
}

func (u *fakeUploader) Target() string { return "fake" }
func (u *fakeUploader) Upload(_ context.Context, rec upload.Recording) error {
	if u.err != nil {
		return u.err
	}
	if ok, err := mp4.IsFragmented(rec.Path); err != nil || !ok {
		return errors.New("uploaded clip is not fragmented")
	}
	u.got = append(u.got, rec)
	return nil
}

func newTestAgent(t *testing.T, src Source, up upload.Uploader, now time.Time) (*Agent, *checkpoint.Store) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{
		DeviceKey: "home", PollInterval: time.Minute, HeartbeatInterval: time.Second,
		Lookback: 3 * time.Hour, Settle: 30 * time.Second, MaxClip: 5 * time.Minute,
		HomeGraphRefresh: time.Hour, DataDir: dir, RemoveAfterUpload: true,
	}
	store, err := checkpoint.Open(filepath.Join(dir, "checkpoint.json"), "fake", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	a := New(cfg, src, up, store, &heartbeat.Sender{}, slog.New(slog.DiscardHandler))
	a.now = func() time.Time { return now }
	return a, store
}

func TestPollForwardsFinishedEvents(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	first := nest.Event{Start: now.Add(-20 * time.Minute), Duration: 15 * time.Second}
	failing := nest.Event{Start: now.Add(-10 * time.Minute), Duration: 5 * time.Second}
	second := nest.Event{Start: now.Add(-5 * time.Minute), Duration: 8 * time.Second}
	running := nest.Event{Start: now.Add(-10 * time.Second), Duration: 5 * time.Second}
	src := &fakeSource{
		devices:     []google.Device{nestCam("AVP1", "Front door"), nestCam("AVP2", "Garden")},
		events:      map[string][]nest.Event{"AVP1": {second, running, first, failing}, "AVP2": nil},
		failOnStart: failing.Start,
	}
	up := &fakeUploader{}
	a, store := newTestAgent(t, src, up, now)

	err := a.Poll(context.Background())
	if err == nil {
		t.Fatal("the failed download must be reported")
	}
	if len(up.got) != 2 {
		t.Fatalf("uploaded %d clips", len(up.got))
	}
	rec := up.got[0]
	if rec.FileName != RecordingName(first, "home-front-door") || rec.DeviceKey != "home-front-door" || rec.DeviceName != "Front door" || !rec.Timestamp.Equal(first.Start) || rec.Duration <= 0 {
		t.Fatalf("first upload %+v", rec)
	}
	if up.got[1].FileName != RecordingName(second, "home-front-door") {
		t.Fatalf("second upload %+v", up.got[1])
	}
	if !store.Done(rec.FileName) || store.Done(RecordingName(failing, "home-front-door")) {
		t.Fatal("checkpoint")
	}
	if _, err := os.Stat(filepath.Join(a.cfg.DataDir, "recordings", rec.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("uploaded clip must be removed")
	}
	if !a.online.Load() {
		t.Fatal("agent must be online after reaching Google")
	}

	// Next round: only the failed event is tried again.
	src.failOnStart = time.Time{}
	src.downloads = nil
	if err := a.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(src.downloads) != 1 || len(up.got) != 3 {
		t.Fatalf("second round downloads %v, uploads %d", src.downloads, len(up.got))
	}
}

func TestPollStopsOnUploadFailure(t *testing.T) {
	now := time.Now().UTC()
	src := &fakeSource{
		devices: []google.Device{nestCam("AVP1", "Front door")},
		events: map[string][]nest.Event{"AVP1": {
			{Start: now.Add(-20 * time.Minute), Duration: time.Second},
			{Start: now.Add(-10 * time.Minute), Duration: time.Second},
		}},
	}
	a, store := newTestAgent(t, src, &fakeUploader{err: errors.New("vault down")}, now)
	if err := a.Poll(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
	if len(src.downloads) != 1 || store.Count() != 0 {
		t.Fatalf("downloads %v, forwarded %d", src.downloads, store.Count())
	}
	// The prepared clip is kept for the next round, not downloaded again.
	if err := a.Poll(context.Background()); err == nil || len(src.downloads) != 1 {
		t.Fatalf("downloads %v", src.downloads)
	}
}

func TestPollWithoutGoogle(t *testing.T) {
	src := &fakeSource{devicesErr: errors.New("BadAuthentication")}
	a, _ := newTestAgent(t, src, nil, time.Now())
	if err := a.Poll(context.Background()); err == nil || a.online.Load() {
		t.Fatalf("err %v online %v", err, a.online.Load())
	}
}

func TestPrune(t *testing.T) {
	now := time.Now()
	a, store := newTestAgent(t, &fakeSource{}, nil, now)
	old := RecordingName(nest.Event{Start: now.Add(-5 * time.Hour)}, "home")
	recent := RecordingName(nest.Event{Start: now.Add(-2 * time.Hour)}, "home")
	for _, n := range []string{old, recent, "garbage"} {
		if err := store.MarkDone(n, now); err != nil {
			t.Fatal(err)
		}
	}
	a.prune(now)
	if store.Done(old) || store.Done("garbage") || !store.Done(recent) {
		t.Fatal("prune kept the wrong entries")
	}
}
