package mp4

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
)

// FragmentDuration is the target length of a fragment; every fragment starts
// on a keyframe. The Kerberos Agent writes ~3 s fragments too.
const FragmentDuration = 3 * time.Second

// MetadataBoxes are the BlackVue boxes Fragment carries over, byte for byte:
//
//	"gps "  NMEA sentences ($GNRMC/$GNGGA, about one fix per second), each
//	        line prefixed with its Unix time in ms: [1796783465714]$GNRMC,...
//	"3gf "  G-sensor (accelerometer) samples
//	"sttm"  start time of the clip, to align the G-sensor samples
//
// BlackVue keeps them as children of a top-level "free" box before the moov;
// the fragmented output has them in a top-level "free" box after the last
// fragment. Players and Vault skip "free" boxes, and the HLS byte ranges Vault
// serves (init segment up to the first moof, then the fragments) never include
// it, so playback is unaffected and the data stays in the stored recording.
var MetadataBoxes = []string{"gps ", "3gf ", "sttm"}

// Result describes a remuxed clip.
type Result struct {
	Duration time.Duration // video duration
	Metadata []string      // MetadataBoxes found and kept, in file order
}

// Fragment remuxes the MP4 at src into a fragmented, video-only MP4 at dst,
// the format Kerberos Vault and the Hub player expect (Vault parses a single
// track and serves the fragments as HLS byte ranges).
//
// BlackVue clips are not playable in a browser as they are: the audio track
// uses the QuickTime ".mp3" sample entry, and a second, smaller MP4 is
// appended to the file. Fragment keeps the video track of the first MP4 only;
// samples are copied, nothing is re-encoded.
//
// The camera's GPS track and G-sensor data are kept: see MetadataBoxes.
func Fragment(src, dst string) (Result, error) {
	f, err := os.Open(src)
	if err != nil {
		return Result{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return Result{}, err
	}
	end, err := firstMovieEnd(f, info.Size())
	if err != nil {
		return Result{}, err
	}

	in, err := mp4ff.DecodeFile(io.NewSectionReader(f, 0, end), mp4ff.WithDecodeMode(mp4ff.DecModeLazyMdat))
	if err != nil {
		return Result{}, fmt.Errorf("parse mp4: %w", err)
	}
	if in.IsFragmented() {
		return Result{}, errors.New("input is already fragmented")
	}
	if in.Moov == nil || in.Moov.Mvhd == nil {
		return Result{}, errors.New("mp4 has no moov box")
	}

	var video *mp4ff.TrakBox
	for _, trak := range in.Moov.Traks {
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil && trak.Mdia.Hdlr.HandlerType == "vide" {
			video = trak
			break
		}
	}
	if video == nil || video.Mdia.Minf == nil || video.Mdia.Minf.Stbl == nil || video.Mdia.Mdhd == nil {
		return Result{}, errors.New("mp4 has no video track")
	}
	stbl := video.Mdia.Minf.Stbl
	if stbl.Stsd == nil || stbl.Stsz == nil || stbl.Stsc == nil || stbl.Stts == nil || (stbl.Stco == nil && stbl.Co64 == nil) {
		return Result{}, errors.New("video track has an incomplete sample table")
	}
	var sampleEntry mp4ff.Box
	switch {
	case stbl.Stsd.AvcX != nil:
		sampleEntry = stbl.Stsd.AvcX
	case stbl.Stsd.HvcX != nil:
		sampleEntry = stbl.Stsd.HvcX
	default:
		return Result{}, errors.New("video codec is not H.264 or H.265")
	}
	timescale := video.Mdia.Mdhd.Timescale
	if timescale == 0 {
		return Result{}, errors.New("video timescale is 0")
	}

	init := mp4ff.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = in.Moov.Mvhd.Timescale
	init.Moov.Mvhd.Duration = in.Moov.Mvhd.Duration // Vault reads the length from here
	init.Moov.Mvex.AddChild(&mp4ff.MehdBox{FragmentDuration: int64(in.Moov.Mvhd.Duration)})
	out := init.AddEmptyTrack(timescale, "video", video.Mdia.Mdhd.GetLanguage())
	if video.Tkhd != nil {
		out.Tkhd.Width, out.Tkhd.Height = video.Tkhd.Width, video.Tkhd.Height
	}
	out.Mdia.Minf.Stbl.Stsd.AddChild(sampleEntry)
	trackID := out.Tkhd.TrackID

	tmp := dst + ".tmp"
	w, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return Result{}, err
	}
	defer os.Remove(tmp) // no-op after the rename
	defer w.Close()
	bw := bufio.NewWriterSize(w, 1<<20)
	if err := init.Encode(bw); err != nil {
		return Result{}, fmt.Errorf("write init segment: %w", err)
	}

	target := uint64(FragmentDuration.Seconds() * float64(timescale))
	var (
		frag          *mp4ff.Fragment
		seq           uint32
		fragStart     uint64
		chunk         int
		offset        int64
		prevSize      uint32
		totalDur      uint64
		nrSamples     = video.GetNrSamples()
		flushFragment = func() error {
			if frag == nil {
				return nil
			}
			return frag.Encode(bw)
		}
	)
	if nrSamples == 0 {
		return Result{}, errors.New("video track has no samples")
	}
	for nr := uint32(1); nr <= nrSamples; nr++ {
		chunkNr, _, err := stbl.Stsc.ChunkNrFromSampleNr(int(nr))
		if err != nil {
			return Result{}, fmt.Errorf("sample %d: %w", nr, err)
		}
		if chunkNr != chunk {
			chunk = chunkNr
			if offset, err = chunkOffset(stbl, chunkNr); err != nil {
				return Result{}, err
			}
		} else {
			offset += int64(prevSize)
		}
		size := stbl.Stsz.GetSampleSize(int(nr))
		prevSize = size
		decodeTime, dur := stbl.Stts.GetDecodeTime(nr)
		var cto int32
		if stbl.Ctts != nil {
			cto = stbl.Ctts.GetCompositionTimeOffset(nr)
		}
		sync := stbl.Stss == nil || stbl.Stss.IsSyncSample(nr)

		if frag == nil || (sync && decodeTime-fragStart >= target) {
			if err := flushFragment(); err != nil {
				return Result{}, fmt.Errorf("write fragment %d: %w", seq, err)
			}
			seq++
			if frag, err = mp4ff.CreateFragment(seq, trackID); err != nil {
				return Result{}, err
			}
			fragStart = decodeTime
		}

		if offset < 0 || offset+int64(size) > end {
			return Result{}, fmt.Errorf("sample %d lies outside the file", nr)
		}
		data := make([]byte, size)
		if _, err := f.ReadAt(data, offset); err != nil {
			return Result{}, fmt.Errorf("read sample %d: %w", nr, err)
		}
		frag.AddFullSample(mp4ff.FullSample{
			Sample: mp4ff.Sample{
				Flags:                 sampleFlags(stbl, nr),
				Size:                  size,
				Dur:                   dur,
				CompositionTimeOffset: cto,
			},
			DecodeTime: decodeTime,
			Data:       data,
		})
		totalDur += uint64(dur)
	}
	if err := flushFragment(); err != nil {
		return Result{}, fmt.Errorf("write fragment %d: %w", seq, err)
	}
	metadata, kept, err := metadataBox(f, end)
	if err != nil {
		return Result{}, fmt.Errorf("read GPS and G-sensor data: %w", err)
	}
	if _, err := bw.Write(metadata); err != nil {
		return Result{}, err
	}
	if err := bw.Flush(); err != nil {
		return Result{}, err
	}
	if err := w.Sync(); err != nil {
		return Result{}, err
	}
	if err := w.Close(); err != nil {
		return Result{}, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return Result{}, err
	}
	ms := totalDur/uint64(timescale)*1000 + totalDur%uint64(timescale)*1000/uint64(timescale)
	return Result{Duration: time.Duration(ms) * time.Millisecond, Metadata: kept}, nil
}

// metadataBox collects the MetadataBoxes from the top-level "free" boxes of
// the first movie (BlackVue's layout) and returns them, unchanged, wrapped in
// one new "free" box. Without any of them it returns nothing.
func metadataBox(r io.ReaderAt, end int64) ([]byte, []string, error) {
	wanted := map[string]bool{}
	for _, name := range MetadataBoxes {
		wanted[name] = true
	}
	var children []byte
	var kept []string
	for off := int64(0); off < end; {
		start, stop, err := findBox(r, off, end, "free")
		if err != nil {
			break // no more free boxes
		}
		// Children of BlackVue's free box; a free box holding padding or
		// other bytes is not a box list and is skipped.
		for child := start; child+8 <= stop; {
			var header [8]byte
			if _, err := r.ReadAt(header[:], child); err != nil {
				return nil, nil, err
			}
			size := int64(binary.BigEndian.Uint32(header[:4]))
			name := string(header[4:8])
			if size < 8 || child+size > stop {
				break
			}
			if wanted[name] {
				box := make([]byte, size)
				if _, err := r.ReadAt(box, child); err != nil {
					return nil, nil, err
				}
				children = append(children, box...)
				kept = append(kept, name)
			}
			child += size
		}
		off = stop
	}
	if len(children) == 0 {
		return nil, nil, nil
	}
	if len(children)+8 > 1<<32-1 {
		return nil, nil, errors.New("metadata too large")
	}
	out := make([]byte, 8, 8+len(children))
	binary.BigEndian.PutUint32(out, uint32(8+len(children)))
	copy(out[4:], "free")
	return append(out, children...), kept, nil
}

// IsFragmented reports whether the MP4 at path has movie fragments (a moof
// box at the top level).
func IsFragmented(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	_, _, err = findBox(f, 0, info.Size(), "moof")
	if err != nil {
		if _, _, moovErr := findBox(f, 0, info.Size(), "moov"); moovErr != nil {
			return false, moovErr // not a readable mp4 at all
		}
		return false, nil
	}
	return true, nil
}

// firstMovieEnd returns where the first MP4 in the file ends: at the second
// top-level ftyp box (BlackVue appends another MP4), or at the end of file.
func firstMovieEnd(r io.ReaderAt, size int64) (int64, error) {
	var header [16]byte
	for off := int64(0); off+8 <= size; {
		if _, err := r.ReadAt(header[:8], off); err != nil {
			return 0, fmt.Errorf("read box header at %d: %w", off, err)
		}
		boxSize := int64(binary.BigEndian.Uint32(header[:4]))
		name := string(header[4:8])
		headerSize := int64(8)
		switch boxSize {
		case 1:
			if _, err := r.ReadAt(header[8:16], off+8); err != nil {
				return 0, err
			}
			boxSize = int64(binary.BigEndian.Uint64(header[8:16]))
			headerSize = 16
		case 0:
			boxSize = size - off
		}
		if boxSize < headerSize || off+boxSize > size {
			return 0, fmt.Errorf("invalid %q box at %d", name, off)
		}
		if name == "ftyp" && off > 0 {
			return off, nil
		}
		off += boxSize
	}
	return size, nil
}

func chunkOffset(stbl *mp4ff.StblBox, chunkNr int) (int64, error) {
	switch {
	case stbl.Stco != nil && chunkNr >= 1 && chunkNr <= len(stbl.Stco.ChunkOffset):
		return int64(stbl.Stco.ChunkOffset[chunkNr-1]), nil
	case stbl.Co64 != nil && chunkNr >= 1 && chunkNr <= len(stbl.Co64.ChunkOffset):
		return int64(stbl.Co64.ChunkOffset[chunkNr-1]), nil
	}
	return 0, fmt.Errorf("chunk %d has no offset", chunkNr)
}

// sampleFlags turns the progressive sync-sample and dependency tables into
// fragment sample flags (as mp4ff's segmenter example does).
func sampleFlags(stbl *mp4ff.StblBox, nr uint32) uint32 {
	var flags mp4ff.SampleFlags
	if stbl.Stss != nil {
		sync := stbl.Stss.IsSyncSample(nr)
		flags.SampleIsNonSync = !sync
		if sync {
			flags.SampleDependsOn = 2 // an I-frame depends on no other sample
		}
	}
	if stbl.Sdtp != nil && int(nr) <= len(stbl.Sdtp.Entries) {
		entry := stbl.Sdtp.Entries[nr-1]
		flags.IsLeading = entry.IsLeading()
		flags.SampleDependsOn = entry.SampleDependsOn()
		flags.SampleHasRedundancy = entry.SampleHasRedundancy()
		flags.SampleIsDependedOn = entry.SampleIsDependedOn()
	}
	return flags.Encode()
}
