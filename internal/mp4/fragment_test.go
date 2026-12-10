package mp4

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// testdata/blackvue_like.mp4 mimics a BlackVue clip: 4 s of H.264 at 30 fps
// (a keyframe every second) with MP3 audio in a QuickTime ".mp3" sample
// entry, followed by a second, smaller MP4. Made with ffmpeg (testsrc + sine).
const fixture = "testdata/blackvue_like.mp4"

func TestFragment(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "out.mp4")
	result, err := Fragment(fixture, dst)
	if err != nil {
		t.Fatal(err)
	}
	if result.Duration != 4*time.Second || len(result.Metadata) != 0 {
		t.Fatalf("got %+v, want 4s and no metadata (the fixture has none)", result)
	}

	// Read it back the way Kerberos Vault does (vault/api/mp4 ParseFMP4).
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	parsed, err := mp4ff.DecodeFile(f, mp4ff.WithDecodeMode(mp4ff.DecModeLazyMdat))
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.IsFragmented() || len(parsed.Moov.Traks) != 1 || parsed.Moov.Trak.Mdia.Hdlr.HandlerType != "vide" {
		t.Fatalf("want one fragmented video track, got %d tracks", len(parsed.Moov.Traks))
	}
	if parsed.Moov.Trak.Mdia.Minf.Stbl.Stsd.AvcX == nil {
		t.Fatal("avc1 sample entry missing")
	}
	if parsed.Moov.Mvhd.Duration == 0 {
		t.Fatal("mvhd duration must be kept: Vault reads the length from it")
	}

	var fragments, samples int
	for _, seg := range parsed.Segments {
		for _, frag := range seg.Fragments {
			fragments++
			for i, s := range frag.Moof.Traf.Truns[0].Samples {
				samples++
				if i == 0 && mp4ff.DecodeSampleFlags(s.Flags).SampleIsNonSync {
					t.Fatalf("fragment %d does not start on a keyframe", fragments)
				}
			}
		}
	}
	// 3 s target with a keyframe every second: fragments at 0 s and 3 s.
	if fragments != 2 || samples != 120 {
		t.Fatalf("got %d fragments with %d samples, want 2 with 120", fragments, samples)
	}

	if ok, err := IsFragmented(dst); err != nil || !ok {
		t.Fatalf("IsFragmented(output) = %v, %v", ok, err)
	}
	if ok, err := IsFragmented(fixture); err != nil || ok {
		t.Fatalf("IsFragmented(fixture) = %v, %v", ok, err)
	}
	if _, err := Fragment(dst, filepath.Join(t.TempDir(), "again.mp4")); err == nil {
		t.Fatal("fragmenting a fragmented file should fail")
	}
}

func TestFragmentKeepsGPSAndGSensor(t *testing.T) {
	// Put a BlackVue-style free box into the fixture, at the end of the
	// first movie so no sample offset moves.
	raw, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	end, err := firstMovieEnd(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	gps := box("gps ", []byte("[1796783465714]$GNRMC,133111.00,A,5101.47,N,00345.31,E,13.889,129.83,091226,,,A,V*36\n\x00\x00\x00"))
	gsensor := box("3gf ", []byte{0, 0, 0, 0, 0, 1, 0xff, 0xfe, 0, 0x40})
	sttm := box("sttm", []byte{0, 0, 1, 0x9a, 0xff, 0x2e, 0x1c, 0x12})
	thumb := box("thum", []byte{0xff, 0xd8, 0xff, 0xe0})
	blackvue := box("free", bytes.Join([][]byte{box("cprt", []byte("x")), sttm, thumb, gps, gsensor}, nil))
	src := filepath.Join(t.TempDir(), "src.mp4")
	if err := os.WriteFile(src, bytes.Join([][]byte{raw[:end], blackvue, raw[end:]}, nil), 0o600); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "out.mp4")
	result, err := Fragment(src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(result.Metadata, ",") != "sttm,gps ,3gf " {
		t.Fatalf("kept %q", result.Metadata)
	}

	out, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := box("free", bytes.Join([][]byte{sttm, gps, gsensor}, nil))
	if !bytes.HasSuffix(out, want) {
		t.Fatal("output must end with a free box holding sttm, gps and 3gf byte for byte (and no thumbnail)")
	}

	// Vault still sees one video track and both fragments.
	parsed, err := mp4ff.DecodeFile(bytes.NewReader(out), mp4ff.WithDecodeMode(mp4ff.DecModeLazyMdat))
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Moov.Traks) != 1 || len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) != 2 {
		t.Fatalf("unexpected layout: %d tracks, %d segments", len(parsed.Moov.Traks), len(parsed.Segments))
	}
}

func TestFirstMovieEnd(t *testing.T) {
	f, err := os.Open(fixture)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, _ := f.Stat()
	end, err := firstMovieEnd(f, info.Size())
	if err != nil {
		t.Fatal(err)
	}
	if end <= 0 || end >= info.Size() {
		t.Fatalf("first movie ends at %d of %d, want before the appended MP4", end, info.Size())
	}
}

func TestFragmentRejectsGarbage(t *testing.T) {
	src := filepath.Join(t.TempDir(), "bad.mp4")
	if err := os.WriteFile(src, []byte("not an mp4 at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "out.mp4")
	if _, err := Fragment(src, dst); err == nil {
		t.Fatal("garbage should fail")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("no output may be left behind")
	}
}
