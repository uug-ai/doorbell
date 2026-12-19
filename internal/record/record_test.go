package record

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// keyframe is a dark 320x240 H.264 keyframe (SPS, PPS, IDR), Annex B.
func keyframe(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile("../live/assets/placeholder.h264")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// stream packetizes frames into RTP as Google sends them: small MTU, so
// the IDR travels in FU-A fragments, and the SPS and PPS in a STAP-A.
type stream struct {
	p    rtp.Packetizer
	ssrc uint32
}

func newStream(ssrc uint32) *stream {
	return &stream{p: rtp.NewPacketizer(200, 96, ssrc, &codecs.H264Payloader{}, rtp.NewRandomSequencer(), 90000), ssrc: ssrc}
}

func (s *stream) frame(annexB []byte) []*rtp.Packet { return s.p.Packetize(annexB, 3000) }

// pFrame is a non-IDR slice (decodable only after a keyframe).
var pFrame = []byte{0, 0, 0, 1, 0x41, 0x9a, 0x02, 0x03, 0x04}

func decode(t *testing.T, path string) *mp4ff.File {
	t.Helper()
	f, err := mp4ff.ReadMP4File(path)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func samples(t *testing.T, f *mp4ff.File) (n int, sync int, dur uint64) {
	t.Helper()
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			ss, err := frag.GetFullSamples(nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range ss {
				n++
				if s.IsSync() {
					sync++
				}
				dur += uint64(s.Dur)
			}
		}
	}
	return
}

func TestRecorderWritesFragmentedMP4(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recordings", "1-front.mp4")
	r, err := New(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if !r.WaitingForKeyframe() {
		t.Fatal("a new recording waits for a keyframe")
	}
	s := newStream(1)
	key := keyframe(t)
	// P-frames before the first keyframe cannot be decoded: dropped.
	for i := 0; i < 3; i++ {
		feed(r, s, s.frame(pFrame))
	}
	// 10 s at 30 fps: a keyframe every second.
	for i := 0; i < 300; i++ {
		f := pFrame
		if i%30 == 0 {
			f = key
		}
		feed(r, s, s.frame(f))
	}
	waitFor(t, r.HasKeyframe)
	got, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != path || got.Start.IsZero() {
		t.Fatalf("file %+v", got)
	}
	// 300 frames of 3000 ticks; the last one keeps the step before it.
	if got.Duration != 10*time.Second {
		t.Fatalf("duration %s", got.Duration)
	}
	for _, leftover := range []string{path + ".part", path + ".tmp"} {
		if _, err := os.Stat(leftover); err == nil {
			t.Errorf("%s left behind", leftover)
		}
	}

	f := decode(t, path)
	if !f.IsFragmented() || f.Init == nil {
		t.Fatal("not a fragmented MP4")
	}
	if d := f.Init.Moov.Mvhd.Duration; d != 300*3000 {
		t.Fatalf("mvhd duration %d", d)
	}
	trak := f.Init.Moov.Trak
	if trak.Mdia.Hdlr.HandlerType != "vide" || trak.Mdia.Mdhd.Timescale != 90000 {
		t.Fatal("not a 90 kHz video track")
	}
	avc := trak.Mdia.Minf.Stbl.Stsd.AvcX
	if avc == nil || avc.Width != 320 || avc.Height != 240 {
		t.Fatalf("sample entry %+v", avc)
	}
	n, sync, dur := samples(t, f)
	if n != 300 || sync != 10 || dur != 300*3000 {
		t.Fatalf("samples %d, sync %d, duration %d", n, sync, dur)
	}
	// ~3 s fragments, each starting on a keyframe.
	frags := 0
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			frags++
			ss, _ := frag.GetFullSamples(nil)
			if !ss[0].IsSync() {
				t.Errorf("fragment %d does not start on a keyframe", frags)
			}
		}
	}
	if frags != 3 && frags != 4 {
		t.Fatalf("%d fragments", frags)
	}
}

func TestRecorderSkipsToNextKeyframeAfterLoss(t *testing.T) {
	path := filepath.Join(t.TempDir(), "2-front.mp4")
	r, err := New(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	s := newStream(1)
	key := keyframe(t)
	feed(r, s, s.frame(key))
	feed(r, s, s.frame(pFrame))
	// A fragment of this keyframe is lost: it and the P-frames after it
	// are dropped until the next keyframe.
	lost := s.frame(key)
	if len(lost) < 3 {
		t.Fatalf("keyframe in %d packets, want FU-A fragments", len(lost))
	}
	feed(r, s, append(lost[:1:1], lost[2:]...))
	feed(r, s, s.frame(pFrame))
	feed(r, s, s.frame(pFrame))
	feed(r, s, s.frame(key))
	feed(r, s, s.frame(pFrame))
	got, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	n, sync, _ := samples(t, decode(t, got.Path))
	if n != 4 || sync != 2 {
		t.Fatalf("samples %d, sync %d; want key, P, key, P", n, sync)
	}
}

func TestRecorderNewStreamWaitsForKeyframe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "3-front.mp4")
	r, err := New(path, quiet)
	if err != nil {
		t.Fatal(err)
	}
	key := keyframe(t)
	a := newStream(1)
	feed(r, a, a.frame(key))
	feed(r, a, a.frame(pFrame))
	// The Google stream is reopened: new SSRC, sequence and timestamps.
	b := newStream(2)
	feed(r, b, b.frame(pFrame))
	feed(r, b, b.frame(key))
	feed(r, b, b.frame(pFrame))
	got, err := r.Close()
	if err != nil {
		t.Fatal(err)
	}
	n, sync, dur := samples(t, decode(t, got.Path))
	if n != 4 || sync != 2 || dur != 4*3000 {
		t.Fatalf("samples %d, sync %d, duration %d", n, sync, dur)
	}
}

func TestRecorderWithoutKeyframeLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	r, err := New(filepath.Join(dir, "4-front.mp4"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	s := newStream(1)
	for i := 0; i < 10; i++ {
		feed(r, s, s.frame(pFrame))
	}
	if _, err := r.Close(); !errors.Is(err, ErrEmpty) {
		t.Fatalf("err %v, want ErrEmpty", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left %d files", len(entries))
	}
	r.WriteVideoRTP(1, &rtp.Packet{}) // after Close: ignored
}

func feed(r *Recorder, s *stream, pkts []*rtp.Packet) {
	for _, p := range pkts {
		r.WriteVideoRTP(s.ssrc, p)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// annexB joins NAL units with start codes.
func annexB(nalus ...[]byte) []byte {
	var b []byte
	for _, n := range nalus {
		b = append(append(b, 0, 0, 0, 1), n...)
	}
	return b
}

func sampleEntry(t *testing.T, f *mp4ff.File) string {
	t.Helper()
	return f.Init.Moov.Trak.Mdia.Minf.Stbl.Stsd.Children[0].Type()
}

// The init segment holds the first frame's parameter sets, as avc1 when
// they never change and as avc3 (in-band parameter sets) when they do.
func TestRecorderParameterSets(t *testing.T) {
	key := keyframe(t)
	nalus := avc.ExtractNalusFromByteStream(key)
	changed := make([][]byte, len(nalus))
	for i, n := range nalus {
		changed[i] = n
		if n[0]&0x1f == 8 { // a different PPS
			changed[i] = append(append([]byte(nil), n...), 0x80)
		}
	}
	for _, tc := range []struct {
		name   string
		second []byte
		entry  string
	}{
		{"unchanged", key, "avc1"},
		{"changed", annexB(changed...), "avc3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "1-front.mp4")
			r, err := New(path, quiet)
			if err != nil {
				t.Fatal(err)
			}
			s := newStream(1)
			for i := 0; i < 60; i++ {
				f := pFrame
				switch i {
				case 0:
					f = key
				case 30:
					f = tc.second
				}
				feed(r, s, s.frame(f))
			}
			waitFor(t, r.HasKeyframe)
			if _, err := r.Close(); err != nil {
				t.Fatal(err)
			}
			f := decode(t, path)
			if got := sampleEntry(t, f); got != tc.entry {
				t.Fatalf("sample entry %s, want %s", got, tc.entry)
			}
			_, ppss := avc.GetParameterSetsFromByteStream(key)
			avcC := f.Init.Moov.Trak.Mdia.Minf.Stbl.Stsd.Children[0].(*mp4ff.VisualSampleEntryBox).AvcC
			if len(avcC.PPSnalus) != 1 || !bytes.Equal(avcC.PPSnalus[0], ppss[0]) {
				t.Fatal("init segment does not hold the first frame's PPS")
			}
		})
	}
}
