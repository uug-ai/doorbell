package mp4

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func box(typ string, payload []byte) []byte {
	b := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint32(b, uint32(8+len(payload)))
	copy(b[4:], typ)
	return append(b, payload...)
}

func mvhdV0(timescale, duration uint32) []byte {
	p := make([]byte, 100)
	binary.BigEndian.PutUint32(p[12:], timescale)
	binary.BigEndian.PutUint32(p[16:], duration)
	return box("mvhd", p)
}

func TestDuration(t *testing.T) {
	// Layout like a BlackVue clip: ftyp, free, moov, mdat, then a second MP4.
	var file []byte
	file = append(file, box("ftyp", []byte("isom0000"))...)
	file = append(file, box("free", make([]byte, 64))...)
	file = append(file, box("moov", mvhdV0(1000, 60984))...)
	file = append(file, box("mdat", make([]byte, 128))...)
	file = append(file, box("moov", mvhdV0(1000, 5000))...)

	d, err := Duration(bytes.NewReader(file), int64(len(file)))
	if err != nil {
		t.Fatal(err)
	}
	if d != 60984*time.Millisecond {
		t.Fatalf("duration %s, want 1m0.984s (from the first moov)", d)
	}
}

func TestDurationVersion1(t *testing.T) {
	p := make([]byte, 112)
	p[0] = 1
	binary.BigEndian.PutUint32(p[20:], 90000)
	binary.BigEndian.PutUint64(p[24:], 90000*61)
	file := box("moov", box("mvhd", p))
	d, err := Duration(bytes.NewReader(file), int64(len(file)))
	if err != nil || d != 61*time.Second {
		t.Fatalf("got %s %v", d, err)
	}
}

func TestDurationErrors(t *testing.T) {
	noMoov := box("mdat", make([]byte, 16))
	if _, err := Duration(bytes.NewReader(noMoov), int64(len(noMoov))); err == nil {
		t.Fatal("file without moov should fail")
	}
	truncated := box("moov", mvhdV0(1000, 1000))[:20]
	if _, err := Duration(bytes.NewReader(truncated), int64(len(truncated))); err == nil {
		t.Fatal("truncated file should fail")
	}
}
