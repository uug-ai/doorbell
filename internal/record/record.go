// Package record turns a camera's live H.264 RTP packets into a recording:
// a fragmented, video-only MP4 like the clips the agent forwards, so Vault
// and the Hub player take it the same way. It serves the record button of
// Hub's live view.
package record

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/pion/rtp"
)

// ErrEmpty is returned by Close when no picture was recorded (no keyframe
// arrived); nothing is left on disk.
var ErrEmpty = errors.New("no video recorded")

const (
	timescale = 90000 // H.264 RTP clock
	// fragmentDuration is the target length of a fragment; every fragment
	// starts on a keyframe. The Kerberos Agent writes ~3 s fragments too.
	fragmentDuration = 3 * timescale
	// maxGap is the largest timestamp step taken as the stream going on;
	// a larger (or backward) step is a new Google stream.
	maxGap = 5 * timescale
	// defaultFrameDuration is used where no next frame tells the duration.
	defaultFrameDuration = timescale / 15
)

// File is a finished recording.
type File struct {
	Path     string
	Start    time.Time // wall clock time of the first frame
	Duration time.Duration
}

// Recorder writes the video packets it gets to an MP4. Packets are queued
// and written on its own goroutine, so a slow disk does not hold up the live
// view.
type Recorder struct {
	path string
	log  *slog.Logger

	mu      sync.RWMutex // closed and the close of packets vs. senders
	closed  bool
	packets chan packet
	done    chan struct{}
	dropped atomic.Int64
	started atomic.Bool

	// Owned by the writer goroutine.
	part     *os.File
	bw       *bufio.Writer
	sps, pps []byte
	start    time.Time
	au       accessUnit
	pending  *sample // the last complete frame, waiting for its duration
	frag     *mp4ff.Fragment
	seq      uint32
	fragAt   uint64 // decode time of the fragment's first sample
	decode   uint64 // decode time of the next sample
	lastDur  uint32
	ssrc     uint32
	lastSeq  uint16
	haveSeq  bool
	err      error

	// Owned by the writer goroutine: the parameter sets of the first frame,
	// for the init segment, and whether later keyframes brought others (a
	// resolution change).
	initSPS, initPPS []byte
	paramsChanged    bool

	needKey atomic.Bool // drop frames until the next keyframe
}

type packet struct {
	ssrc uint32
	pkt  *rtp.Packet
	at   time.Time
}

// accessUnit collects the NAL units of one frame (one RTP timestamp).
type accessUnit struct {
	ts      uint32
	at      time.Time
	nalus   [][]byte
	fua     []byte
	broken  bool // a packet was lost: the frame cannot be decoded
	started bool
}

type sample struct {
	ts   uint32
	at   time.Time
	data []byte // AVC: 4-byte length prefixed NAL units
	key  bool
}

// New starts a recording to path (its directory is created). Close finishes
// it.
func New(path string, log *slog.Logger) (*Recorder, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	part, err := os.OpenFile(path+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, err
	}
	r := &Recorder{
		path: path, log: log, part: part, bw: bufio.NewWriterSize(part, 1<<20),
		packets: make(chan packet, 4096), done: make(chan struct{}),
	}
	r.needKey.Store(true)
	go r.run()
	return r, nil
}

// WriteVideoRTP queues one H.264 RTP packet of the camera, unchanged. ssrc
// tells streams apart: a new one (the Google stream was reopened) starts
// again at its next keyframe. It never blocks; packets are dropped when the
// queue is full.
func (r *Recorder) WriteVideoRTP(ssrc uint32, pkt *rtp.Packet) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return
	}
	select {
	case r.packets <- packet{ssrc: ssrc, pkt: pkt, at: time.Now()}:
	default:
		r.dropped.Add(1)
	}
}

// HasKeyframe reports whether the recording has started: a keyframe with
// its parameter sets arrived.
func (r *Recorder) HasKeyframe() bool { return r.started.Load() }

// WaitingForKeyframe reports whether frames are being dropped until the
// next keyframe: at the start, after a lost packet, or on a new stream. The
// caller should ask the camera for one.
func (r *Recorder) WaitingForKeyframe() bool { return r.needKey.Load() }

// Close stops the recording and writes the MP4: the init segment, which
// holds the duration Vault reads, then the fragments. It returns ErrEmpty
// when nothing was recorded.
func (r *Recorder) Close() (File, error) {
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		close(r.packets)
	}
	r.mu.Unlock()
	<-r.done
	if n := r.dropped.Load(); n > 0 {
		r.log.Warn("recording dropped packets, the disk was too slow", "packets", n)
	}
	if r.err != nil {
		r.cleanup()
		return File{}, r.err
	}
	if !r.started.Load() || r.decode == 0 {
		r.cleanup()
		return File{}, ErrEmpty
	}
	if err := r.finish(); err != nil {
		r.cleanup()
		return File{}, err
	}
	return File{Path: r.path, Start: r.start, Duration: ticks(r.decode)}, nil
}

func (r *Recorder) cleanup() {
	_ = r.part.Close()
	_ = os.Remove(r.path + ".part")
	_ = os.Remove(r.path + ".tmp")
}

func (r *Recorder) run() {
	defer close(r.done)
	for p := range r.packets {
		if r.err != nil {
			continue // drain
		}
		r.handle(p)
	}
	if r.err != nil {
		return
	}
	r.endFrame()
	if r.pending != nil {
		d := r.lastDur
		if d == 0 {
			d = defaultFrameDuration
		}
		r.writeSample(*r.pending, d)
		r.pending = nil
	}
	if r.frag != nil && r.err == nil {
		r.err = r.frag.Encode(r.bw)
		r.frag = nil
	}
	if r.err == nil {
		r.err = r.bw.Flush()
	}
}

func (r *Recorder) handle(p packet) {
	pkt := p.pkt
	if p.ssrc != r.ssrc {
		// A new Google stream: finish what was collected and wait for its
		// first keyframe.
		r.endFrame()
		r.closePending()
		r.ssrc, r.haveSeq = p.ssrc, false
		r.needKey.Store(true)
	}
	// A lost packet damages the frame it belonged to, and every frame after
	// it until the next keyframe: drop them rather than store a broken
	// picture.
	gap := r.haveSeq && pkt.SequenceNumber != r.lastSeq+1
	r.lastSeq, r.haveSeq = pkt.SequenceNumber, true
	if gap {
		r.au.broken = true
		r.needKey.Store(true)
	}
	if r.au.started && pkt.Timestamp != r.au.ts {
		r.endFrame()
	}
	if !r.au.started {
		r.au = accessUnit{ts: pkt.Timestamp, at: p.at, started: true, broken: gap}
	}
	r.depacketize(pkt.Payload)
	if pkt.Marker {
		r.endFrame()
	}
}

// depacketize adds the NAL units of one RTP payload (RFC 6184: single NAL
// unit, STAP-A, FU-A) to the frame.
func (r *Recorder) depacketize(payload []byte) {
	if len(payload) < 1 {
		return
	}
	switch t := payload[0] & 0x1f; {
	case t >= 1 && t <= 23:
		r.au.nalus = append(r.au.nalus, append([]byte(nil), payload...))
	case t == 24: // STAP-A
		for i := 1; i+2 <= len(payload); {
			size := int(binary.BigEndian.Uint16(payload[i:]))
			i += 2
			if size == 0 || i+size > len(payload) {
				r.au.broken = true
				return
			}
			r.au.nalus = append(r.au.nalus, append([]byte(nil), payload[i:i+size]...))
			i += size
		}
	case t == 28: // FU-A
		if len(payload) < 2 {
			r.au.broken = true
			return
		}
		start, end := payload[1]&0x80 != 0, payload[1]&0x40 != 0
		if start {
			r.au.fua = append([]byte{payload[0]&0xe0 | payload[1]&0x1f}, payload[2:]...)
		} else if r.au.fua != nil {
			r.au.fua = append(r.au.fua, payload[2:]...)
		} else {
			r.au.broken = true // its start was lost
			return
		}
		if end {
			r.au.nalus = append(r.au.nalus, r.au.fua)
			r.au.fua = nil
		}
	}
}

// endFrame turns the collected NAL units into a sample.
func (r *Recorder) endFrame() {
	au := r.au
	r.au = accessUnit{}
	if !au.started || len(au.nalus) == 0 {
		return
	}
	if au.broken || au.fua != nil {
		r.needKey.Store(true)
		if r.started.Load() {
			r.log.Debug("recording skipped a damaged frame")
		}
		return
	}
	key := false
	var size int
	for _, n := range au.nalus {
		switch n[0] & 0x1f {
		case 5:
			key = true
		case 7:
			r.sps = n
		case 8:
			r.pps = n
		}
		size += 4 + len(n)
	}
	if r.needKey.Load() {
		if !key || r.sps == nil || r.pps == nil {
			return
		}
		r.needKey.Store(false)
	}
	if !r.started.Load() {
		if err := r.begin(au.at); err != nil {
			r.err = err
			return
		}
	} else if !r.paramsChanged && (!bytes.Equal(r.sps, r.initSPS) || !bytes.Equal(r.pps, r.initPPS)) {
		// The samples carry their parameter sets in-band, which avc1 does
		// not allow players to rely on: the file is marked avc3 instead.
		r.paramsChanged = true
		r.log.Info("recording: the camera changed its video parameters")
	}
	data := make([]byte, 0, size)
	for _, n := range au.nalus {
		data = binary.BigEndian.AppendUint32(data, uint32(len(n)))
		data = append(data, n...)
	}
	s := sample{ts: au.ts, at: au.at, data: data, key: key}
	if r.pending != nil {
		d := s.ts - r.pending.ts
		if d == 0 || d > maxGap {
			// Out of order or a jump: keep the last frame's duration.
			d = r.lastDur
			if d == 0 {
				d = defaultFrameDuration
			}
		}
		r.writeSample(*r.pending, d)
	}
	r.pending = &s
}

// closePending writes the waiting frame when its stream ended.
func (r *Recorder) closePending() {
	if r.pending == nil {
		return
	}
	d := r.lastDur
	if d == 0 {
		d = defaultFrameDuration
	}
	r.writeSample(*r.pending, d)
	r.pending = nil
}

func (r *Recorder) begin(at time.Time) error {
	r.start = at
	r.initSPS, r.initPPS = r.sps, r.pps
	r.started.Store(true)
	r.log.Info("recording: first picture")
	return nil
}

func (r *Recorder) writeSample(s sample, dur uint32) {
	if r.err != nil {
		return
	}
	if r.frag == nil || (s.key && r.decode-r.fragAt >= fragmentDuration) {
		if r.frag != nil {
			if r.err = r.frag.Encode(r.bw); r.err != nil {
				return
			}
		}
		r.seq++
		frag, err := mp4ff.CreateFragment(r.seq, 1)
		if err != nil {
			r.err = err
			return
		}
		r.frag, r.fragAt = frag, r.decode
	}
	flags := mp4ff.NonSyncSampleFlags
	if s.key {
		flags = mp4ff.SyncSampleFlags
	}
	r.frag.AddFullSample(mp4ff.FullSample{
		Sample:     mp4ff.Sample{Flags: flags, Size: uint32(len(s.data)), Dur: dur},
		DecodeTime: r.decode,
		Data:       s.data,
	})
	r.decode += uint64(dur)
	r.lastDur = dur
}

// finish writes the init segment and the fragments to path.
func (r *Recorder) finish() error {
	init := mp4ff.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = timescale
	init.Moov.Mvhd.Duration = r.decode // Vault reads the length from here
	init.Moov.Mvex.AddChild(&mp4ff.MehdBox{FragmentDuration: int64(r.decode)})
	trak := init.AddEmptyTrack(timescale, "video", "und")
	// Like the event clips, avc1 with the first frame's parameter sets;
	// avc3 when they changed later, so players read them from the samples.
	entry := "avc1"
	if r.paramsChanged {
		entry = "avc3"
	}
	if err := trak.SetAVCDescriptor(entry, [][]byte{r.initSPS}, [][]byte{r.initPPS}, true); err != nil {
		return fmt.Errorf("video track: %w", err)
	}

	if err := r.part.Close(); err != nil {
		return err
	}
	part, err := os.Open(r.path + ".part")
	if err != nil {
		return err
	}
	defer part.Close()
	tmp := r.path + ".tmp"
	w, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	defer w.Close()
	bw := bufio.NewWriterSize(w, 1<<20)
	if err := init.Encode(bw); err != nil {
		return fmt.Errorf("write init segment: %w", err)
	}
	if _, err := io.Copy(bw, part); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := w.Sync(); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, r.path); err != nil {
		return err
	}
	return os.Remove(r.path + ".part")
}

func ticks(t uint64) time.Duration {
	return time.Duration(t) * time.Second / timescale
}
