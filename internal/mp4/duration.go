// Package mp4 reads the little we need from an MP4 file: its duration.
package mp4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// FileDuration returns the duration of the MP4 file at path.
func FileDuration(path string) (time.Duration, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return Duration(f, info.Size())
}

// Duration reads the movie duration from the first moov/mvhd box. BlackVue
// files append a second, smaller MP4 after the first one; players (and we)
// only look at the first.
func Duration(r io.ReaderAt, size int64) (time.Duration, error) {
	moovStart, moovEnd, err := findBox(r, 0, size, "moov")
	if err != nil {
		return 0, err
	}
	mvhdStart, mvhdEnd, err := findBox(r, moovStart, moovEnd, "mvhd")
	if err != nil {
		return 0, err
	}
	payload := make([]byte, min(mvhdEnd-mvhdStart, 32))
	if _, err := r.ReadAt(payload, mvhdStart); err != nil {
		return 0, fmt.Errorf("read mvhd: %w", err)
	}

	var timescale, duration uint64
	switch {
	case len(payload) >= 20 && payload[0] == 0:
		timescale = uint64(binary.BigEndian.Uint32(payload[12:16]))
		duration = uint64(binary.BigEndian.Uint32(payload[16:20]))
	case len(payload) >= 32 && payload[0] == 1:
		timescale = uint64(binary.BigEndian.Uint32(payload[20:24]))
		duration = binary.BigEndian.Uint64(payload[24:32])
	default:
		return 0, errors.New("unsupported mvhd box")
	}
	if timescale == 0 {
		return 0, errors.New("mvhd timescale is 0")
	}
	ms := duration/timescale*1000 + duration%timescale*1000/timescale
	return time.Duration(ms) * time.Millisecond, nil
}

// findBox finds the first box of type typ between start and end and returns
// the byte range of its payload.
func findBox(r io.ReaderAt, start, end int64, typ string) (int64, int64, error) {
	var header [16]byte
	for off := start; off+8 <= end; {
		if _, err := r.ReadAt(header[:8], off); err != nil {
			return 0, 0, fmt.Errorf("read box header at %d: %w", off, err)
		}
		size := int64(binary.BigEndian.Uint32(header[:4]))
		name := string(header[4:8])
		headerSize := int64(8)
		switch size {
		case 1:
			if _, err := r.ReadAt(header[8:16], off+8); err != nil {
				return 0, 0, fmt.Errorf("read box size at %d: %w", off, err)
			}
			size = int64(binary.BigEndian.Uint64(header[8:16]))
			headerSize = 16
		case 0:
			size = end - off
		}
		if size < headerSize || off+size > end {
			return 0, 0, fmt.Errorf("invalid %q box at %d", name, off)
		}
		if name == typ {
			return off + headerSize, off + size, nil
		}
		off += size
	}
	return 0, 0, fmt.Errorf("no %s box found", typ)
}
