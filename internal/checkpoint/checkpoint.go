// Package checkpoint remembers which event clips were already forwarded, so
// only new clips are uploaded. State is kept per target (a Vault directory, a
// Hub, or local disk), so switching targets forwards the clips again.
package checkpoint

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type targetState struct {
	// Since is the oldest clip start time to forward. It is set once, when the
	// target is first used, from the backlog setting; zero means everything.
	Since time.Time `json:"since"`
	// Uploaded maps recording names to the time they were forwarded.
	Uploaded map[string]time.Time `json:"uploaded"`
}

type state struct {
	Version int                     `json:"version"`
	Targets map[string]*targetState `json:"targets"`
}

// Store is the checkpoint for one target.
type Store struct {
	path   string
	target string
	mu     sync.Mutex
	state  state
}

// Open loads the checkpoint file at path. When target is new, its backlog
// cut-off is set to now minus backlog (backlog 0 forwards everything).
func Open(path, target string, backlog time.Duration, now time.Time) (*Store, error) {
	s := &Store{path: path, target: target, state: state{Version: 1, Targets: map[string]*targetState{}}}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.state); err != nil {
			return nil, fmt.Errorf("read checkpoint %s: %w", path, err)
		}
		if s.state.Targets == nil {
			s.state.Targets = map[string]*targetState{}
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}

	if _, ok := s.state.Targets[target]; !ok {
		ts := &targetState{Uploaded: map[string]time.Time{}}
		if backlog > 0 {
			ts.Since = now.Add(-backlog).UTC()
		}
		s.state.Targets[target] = ts
		if err := s.save(); err != nil {
			return nil, err
		}
	} else if s.state.Targets[target].Uploaded == nil {
		s.state.Targets[target].Uploaded = map[string]time.Time{}
	}
	return s, nil
}

func (s *Store) current() *targetState { return s.state.Targets[s.target] }

// Since returns the oldest clip start time to forward (zero: no limit).
func (s *Store) Since() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current().Since
}

// Done reports whether the clip was already forwarded.
func (s *Store) Done(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.current().Uploaded[name]
	return ok
}

// Count returns how many clips are recorded as forwarded.
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.current().Uploaded)
}

// MarkDone records the clip as forwarded and saves the checkpoint.
func (s *Store) MarkDone(name string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current().Uploaded[name] = at.UTC()
	return s.save()
}

// Prune forgets the clips keep rejects (events older than the lookback
// window, which are not listed again). It returns how many it removed.
func (s *Store) Prune(keep func(name string) bool) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for name := range s.current().Uploaded {
		if !keep(name) {
			delete(s.current().Uploaded, name)
			removed++
		}
	}
	if removed == 0 {
		return 0, nil
	}
	return removed, s.save()
}

// save writes the checkpoint atomically: temp file, fsync, rename.
func (s *Store) save() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".checkpoint-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}
