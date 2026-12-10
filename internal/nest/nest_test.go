package nest

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

const manifest = `<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static">
  <Period id="ev-1" programDateTime="2026-12-10T09:15:02.250Z" duration="PT12.5S"><AdaptationSet/></Period>
  <Period programDateTime="2026-12-10T09:40:00Z" duration="PT1M3S" extra="x"></Period>
</MPD>`

func TestParseManifest(t *testing.T) {
	events, err := ParseManifest([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("%d events", len(events))
	}
	e := events[0]
	if !e.Start.Equal(time.Date(2026, 12, 10, 9, 15, 2, 250e6, time.UTC)) || e.Duration != 12500*time.Millisecond || e.ID != "ev-1" {
		t.Fatalf("event 0: %+v", e)
	}
	if events[1].Duration != 63*time.Second || events[1].Attrs["extra"] != "x" {
		t.Fatalf("event 1: %+v", events[1])
	}
	if !e.End().Equal(e.Start.Add(12500 * time.Millisecond)) {
		t.Fatal("end")
	}

	if _, err := ParseManifest([]byte(`<MPD><Period duration="PT1S"/></MPD>`)); err == nil {
		t.Fatal("a period without start must fail")
	}
	if events, err := ParseManifest([]byte(`<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`)); err != nil || len(events) != 0 {
		t.Fatalf("empty manifest: %v %v", events, err)
	}
}

func TestParseISODuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"PT0S":        0,
		"PT12.5S":     12500 * time.Millisecond,
		"PT1M3S":      63 * time.Second,
		"PT2H":        2 * time.Hour,
		"P1DT1H1M1S":  25*time.Hour + time.Minute + time.Second,
		"PT0.001S":    time.Millisecond,
		"PT1H30M0.5S": 90*time.Minute + 500*time.Millisecond,
	} {
		got, err := ParseISODuration(in)
		if err != nil || got != want {
			t.Errorf("%s = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "P", "PT", "12S", "PT-1S", "PTxS"} {
		if _, err := ParseISODuration(bad); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
}

type fakeTokens struct {
	n           atomic.Int32
	invalidated atomic.Int32
}

func (f *fakeTokens) NestToken(context.Context) (string, error) {
	return "tok" + string(rune('0'+f.n.Add(1))), nil
}
func (f *fakeTokens) InvalidateNestToken() { f.invalidated.Add(1) }

func TestEventsRequestAndTokenRetry(t *testing.T) {
	tokens := &fakeTokens{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/dashmanifest/namespace/nest-phoenix-prod/device/AVP%2F1" {
			t.Errorf("path %s", r.URL.EscapedPath())
		}
		q := r.URL.Query()
		if q.Get("start_time") != "2026-12-10T06:00:00.000Z" || q.Get("end_time") != "2026-12-10T09:00:00.500Z" || q.Get("types") != "4" || q.Get("variant") != "2" {
			t.Errorf("query %v", q)
		}
		if r.Header.Get("Authorization") == "Bearer tok1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(manifest))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: tokens, HTTP: srv.Client()}
	end := time.Date(2026, 12, 10, 9, 0, 0, 500e6, time.UTC)
	events, err := c.Events(context.Background(), "AVP/1", end.Add(-3*time.Hour).Truncate(time.Second), end)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || tokens.invalidated.Load() != 1 {
		t.Fatalf("%d events, %d invalidations", len(events), tokens.invalidated.Load())
	}
}

func TestDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/mp4clip/namespace/nest-phoenix-prod/device/cam" || q.Get("start_time") != "1796900000000" || q.Get("end_time") != "1796900012500" {
			t.Errorf("request %s", r.URL)
		}
		w.Write([]byte("mp4 bytes"))
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: &fakeTokens{}, HTTP: srv.Client()}
	dst := filepath.Join(t.TempDir(), "clip.mp4")
	start := time.UnixMilli(1796900000000)
	n, err := c.Download(context.Background(), "cam", start, start.Add(12500*time.Millisecond), dst)
	if err != nil || n != 9 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "mp4 bytes" {
		t.Fatalf("file %q", b)
	}
	if _, err := os.Stat(dst + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("part file left behind")
	}
}

func TestDownloadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL, Tokens: &fakeTokens{}, HTTP: srv.Client()}
	dst := filepath.Join(t.TempDir(), "clip.mp4")
	_, err := c.Download(context.Background(), "cam", time.Now(), time.Now(), dst)
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusNotFound {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("no file expected")
	}
}
