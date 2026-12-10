package checkpoint

import (
	"path/filepath"
	"testing"
	"time"
)

func TestCheckpoint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)

	s, err := Open(path, "vault a", 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	if want := now.Add(-24 * time.Hour); !s.Since().Equal(want) {
		t.Fatalf("since %s, want %s", s.Since(), want)
	}
	if err := s.MarkDone("20261209_023104_EF.mp4", now); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkDone("20261209_023104_ER.mp4", now); err != nil {
		t.Fatal(err)
	}

	// Reopening keeps state and the original backlog cut-off.
	s, err = Open(path, "vault a", time.Hour, now.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Done("20261209_023104_EF.mp4") || s.Count() != 2 {
		t.Fatal("state not persisted")
	}
	if want := now.Add(-24 * time.Hour); !s.Since().Equal(want) {
		t.Fatalf("since changed to %s", s.Since())
	}

	removed, err := s.Prune(func(name string) bool { return name == "20261209_023104_EF.mp4" })
	if err != nil || removed != 1 || s.Count() != 1 {
		t.Fatalf("prune removed %d (%v), count %d", removed, err, s.Count())
	}

	// Another target has its own state; backlog 0 means no cut-off.
	other, err := Open(path, "hub b", 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if other.Done("20261209_023104_EF.mp4") || !other.Since().IsZero() {
		t.Fatal("targets must not share state")
	}
	s, _ = Open(path, "vault a", 0, now)
	if !s.Done("20261209_023104_EF.mp4") {
		t.Fatal("opening another target lost the first one")
	}
}
