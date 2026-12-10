package upload

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeTus is a minimal tus server that can fail one PATCH.
type fakeTus struct {
	mu          sync.Mutex
	data        bytes.Buffer
	size        int64
	metadata    map[string]string
	headers     http.Header
	failPatches int
	status      int // when set, every request answers with this status
}

func (f *fakeTus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		w.Header().Set("Retry-After", "120")
		http.Error(w, "nope", f.status)
		return
	}
	switch r.Method {
	case http.MethodPost:
		f.size, _ = strconv.ParseInt(r.Header.Get("Upload-Length"), 10, 64)
		f.headers = r.Header.Clone()
		f.metadata = map[string]string{}
		for _, pair := range strings.Split(r.Header.Get("Upload-Metadata"), ",") {
			k, v, _ := strings.Cut(pair, " ")
			decoded, _ := base64.StdEncoding.DecodeString(v)
			f.metadata[k] = string(decoded)
		}
		w.Header().Set("Location", "/storage/tus/abc123")
		w.WriteHeader(http.StatusCreated)
	case http.MethodHead:
		w.Header().Set("Upload-Offset", strconv.Itoa(f.data.Len()))
		w.WriteHeader(http.StatusOK)
	case http.MethodPatch:
		if r.URL.Path != "/storage/tus/abc123" {
			http.NotFound(w, r)
			return
		}
		if off, _ := strconv.Atoi(r.Header.Get("Upload-Offset")); off != f.data.Len() {
			http.Error(w, "offset mismatch", http.StatusConflict)
			return
		}
		if f.failPatches > 0 {
			f.failPatches--
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		io.Copy(&f.data, r.Body)
		w.Header().Set("Upload-Offset", strconv.Itoa(f.data.Len()))
		w.WriteHeader(http.StatusNoContent)
	}
}

func recording(t *testing.T, size int) Recording {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "1765287064000-cam1.mp4")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o600); err != nil {
		t.Fatal(err)
	}
	return Recording{
		Path: path, FileName: "1765287064000-cam1.mp4", DeviceKey: "cam1", DeviceName: "Car",
		Timestamp: time.UnixMilli(1765287064000), Duration: 60984 * time.Millisecond,
	}
}

func TestVaultTusUploadWithRetry(t *testing.T) {
	fake := &fakeTus{failPatches: 1}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	rec := recording(t, 20<<20) // 3 chunks
	v := &Vault{URI: srv.URL + "/", AccessKey: "ak", SecretKey: "sk", Directory: "dir", Provider: "minio",
		CloudKey: "pub", Client: srv.Client(), StateDir: t.TempDir()}
	if err := v.Upload(context.Background(), rec); err != nil {
		t.Fatal(err)
	}
	if int64(fake.data.Len()) != 20<<20 || fake.size != 20<<20 {
		t.Fatalf("server has %d of %d bytes", fake.data.Len(), fake.size)
	}
	for k, want := range map[string]string{
		"filename": rec.FileName, "device": "cam1", "directory": "dir", "provider": "minio",
		"cloudkey": "pub", "timestamp": "1765287064000", "duration": "60984", "capture": "IPCamera",
	} {
		if fake.metadata[k] != want {
			t.Errorf("metadata %s = %q, want %q", k, fake.metadata[k], want)
		}
	}
	for k, want := range map[string]string{
		"X-Kerberos-Storage-AccessKey": "ak", "X-Kerberos-Storage-Duration": "60984",
		"X-Kerberos-Storage-Timestamp": "1765287064000", "X-Kerberos-Storage-Device": "cam1",
	} {
		if got := fake.headers.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	if entries, _ := os.ReadDir(v.StateDir); len(entries) != 0 {
		t.Fatal("resume state should be removed after a completed upload")
	}
}

func TestHubThrottled(t *testing.T) {
	fake := &fakeTus{status: http.StatusTooManyRequests}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := &Hub{URI: srv.URL, PublicKey: "pub", PrivateKey: "priv", Region: "eu", Client: srv.Client(), StateDir: t.TempDir()}
	err := h.Upload(context.Background(), recording(t, 1000))
	var throttled *ThrottledError
	if !errors.As(err, &throttled) || throttled.RetryAfter != 2*time.Minute {
		t.Fatalf("got %v, want ThrottledError with 2m", err)
	}
}

func TestLegacyFallback(t *testing.T) {
	var got []byte
	var headers http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/storage/tus") {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/storage" || r.Method != http.MethodPost {
			http.Error(w, fmt.Sprint("unexpected ", r.Method, r.URL.Path), http.StatusBadRequest)
			return
		}
		headers = r.Header.Clone()
		got, _ = io.ReadAll(r.Body)
	}))
	defer srv.Close()
	v := &Vault{URI: srv.URL, AccessKey: "ak", SecretKey: "sk", Directory: "dir", Client: srv.Client(), StateDir: t.TempDir()}
	if err := v.Upload(context.Background(), recording(t, 1234)); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1234 || headers.Get("X-Kerberos-Storage-FileName") != "1765287064000-cam1.mp4" {
		t.Fatalf("legacy upload got %d bytes, filename %q", len(got), headers.Get("X-Kerberos-Storage-FileName"))
	}
}

func TestResolveLocation(t *testing.T) {
	got := resolveLocation("https://vault.example/storage/tus/", "http://internal:8081/storage/tus/xyz")
	if got != "https://vault.example/storage/tus/xyz" {
		t.Fatalf("got %s", got)
	}
}
