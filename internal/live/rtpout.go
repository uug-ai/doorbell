package live

import (
	_ "embed"
	"sync"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
)

// placeholderH264 is one dark 320x240 H.264 keyframe (SPS, PPS, IDR). Viewers
// get it while the doorbell wakes up (several seconds), so Hub's player shows
// a picture and does not give up before Google's video arrives.
//
//go:embed assets/placeholder.h264
var placeholderH264 []byte

// output writes packets from changing sources (the placeholder, then one or
// more Google streams) to a viewers' track as one continuous stream: sequence
// numbers and timestamps are renumbered so a source switch looks like the
// next frame, not a jump.
type output struct {
	track *webrtc.TrackLocalStaticRTP
	step  uint32 // timestamp step between sources (one frame)

	mu     sync.Mutex
	seq    uint16
	lastTS uint32
	source any
	offset uint32
}

func newOutput(track *webrtc.TrackLocalStaticRTP, step uint32) *output {
	return &output{track: track, step: step}
}

// write renumbers pkt for its source and sends it.
func (o *output) write(source any, pkt *rtp.Packet) error {
	o.mu.Lock()
	if source != o.source {
		// Continue one frame after the last packet sent.
		o.offset = o.lastTS + o.step - pkt.Timestamp
		o.source = source
	}
	out := *pkt
	out.SequenceNumber = o.seq
	out.Timestamp = pkt.Timestamp + o.offset
	o.seq++
	o.lastTS = out.Timestamp
	o.mu.Unlock()
	return o.track.WriteRTP(&out)
}

// placeholderPackets packetizes the placeholder frame.
func placeholderPackets() []*rtp.Packet {
	p := rtp.NewPacketizer(1200, 96, 1, &codecs.H264Payloader{}, rtp.NewFixedSequencer(0), 90000)
	return p.Packetize(placeholderH264, 3000)
}

// isH264Keyframe tells whether an H.264 RTP payload starts a decodable
// picture: an SPS or IDR slice, alone, in a STAP-A, or the first FU-A
// fragment of an IDR.
func isH264Keyframe(payload []byte) bool {
	if len(payload) < 1 {
		return false
	}
	switch payload[0] & 0x1f {
	case 5, 7:
		return true
	case 24: // STAP-A
		for i := 1; i+2 < len(payload); {
			size := int(payload[i])<<8 | int(payload[i+1])
			if t := payload[i+2] & 0x1f; t == 5 || t == 7 {
				return true
			}
			i += 2 + size
		}
	case 28: // FU-A
		return len(payload) > 1 && payload[1]&0x80 != 0 && payload[1]&0x1f == 5
	}
	return false
}
