package live

import (
	"testing"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestIsH264Keyframe(t *testing.T) {
	for name, c := range map[string]struct {
		payload []byte
		want    bool
	}{
		"idr":              {[]byte{0x65, 0x88}, true},
		"sps":              {[]byte{0x67, 0x64}, true},
		"p slice":          {[]byte{0x41, 0x9a}, false},
		"stap-a sps+pps":   {[]byte{0x78, 0, 2, 0x67, 0x64, 0, 2, 0x68, 0xee}, true},
		"stap-a sei only":  {[]byte{0x78, 0, 2, 0x06, 0x05}, false},
		"fu-a idr start":   {[]byte{0x7c, 0x85, 0x88}, true},
		"fu-a idr middle":  {[]byte{0x7c, 0x05, 0x88}, false},
		"fu-a p start":     {[]byte{0x7c, 0x81, 0x9a}, false},
		"empty":            {nil, false},
		"truncated stap-a": {[]byte{0x78, 0}, false},
	} {
		if got := isH264Keyframe(c.payload); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestPlaceholderIsKeyframe(t *testing.T) {
	pkts := placeholderPackets()
	if len(pkts) == 0 || !pkts[len(pkts)-1].Marker {
		t.Fatalf("placeholder must be one whole frame: %d packets", len(pkts))
	}
	key := false
	for _, p := range pkts {
		key = key || isH264Keyframe(p.Payload)
	}
	if !key {
		t.Fatal("placeholder must contain SPS/IDR")
	}
}

func TestOutputRenumbersAcrossSources(t *testing.T) {
	track, _ := webrtc.NewTrackLocalStaticRTP(videoCodec, "v", "s")
	o := newOutput(track, 3000)
	a, b := "placeholder", "google"
	_ = o.write(a, &rtp.Packet{Header: rtp.Header{SequenceNumber: 7, Timestamp: 100}})
	_ = o.write(a, &rtp.Packet{Header: rtp.Header{SequenceNumber: 8, Timestamp: 22600}})
	// Google starts with its own random numbers.
	_ = o.write(b, &rtp.Packet{Header: rtp.Header{SequenceNumber: 40000, Timestamp: 1_000_000}})
	_ = o.write(b, &rtp.Packet{Header: rtp.Header{SequenceNumber: 40001, Timestamp: 1_003_000}})
	if o.seq != 4 {
		t.Fatalf("sequence numbers must run on: %d", o.seq)
	}
	// first source: 100 → 3000 (offset from lastTS 0 + 3000), 22600 → 25500;
	// second source continues one frame later: 28500, then 31500.
	if o.lastTS != 31500 {
		t.Fatalf("timestamps must continue one frame after the switch: %d", o.lastTS)
	}
}
