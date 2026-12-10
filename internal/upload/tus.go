package upload

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	tusVersion       = "1.0.0"
	tusUploadPath    = "/storage/tus/"
	tusChunkSize     = 8 << 20 // 8 MiB, like the agent
	tusMaxAttempts   = 4
	maxErrorBodySize = 4096
)

// errTusUnsupported means the server has no tus endpoint (older Vault or
// Hub); the caller falls back to the legacy single POST.
var errTusUnsupported = errors.New("tus endpoint not available")

// tusSession uploads one file with the tus protocol, the same way the
// Kerberos Agent does: create, HEAD for the offset, PATCH in chunks. The
// upload URL is kept in a state file so an interrupted upload resumes.
type tusSession struct {
	client          *http.Client
	baseURL         string
	headers         func(h http.Header, create bool)
	statePath       string
	stopOnRateLimit bool // Hub: a 429 pauses uploads instead of retrying
}

type tusState struct {
	UploadURL string `json:"upload_url"`
	BaseURL   string `json:"base_url"`
	Size      int64  `json:"size"`
}

func (t *tusSession) upload(ctx context.Context, path, metadata string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()

	uploadURL := t.loadState(size)
	restartedAfterComplete := false
	var lastErr error
	for attempt := 0; attempt < tusMaxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleep(ctx, time.Duration(attempt*attempt)*2*time.Second); err != nil {
				return err
			}
		}

		if uploadURL == "" {
			location, status, err := t.create(ctx, size, metadata)
			if err != nil {
				switch {
				case status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented:
					return errTusUnsupported
				case t.stopOnRateLimit && isThrottled(err):
					return err
				}
				lastErr = err
				continue
			}
			uploadURL = location
			t.saveState(tusState{UploadURL: uploadURL, BaseURL: t.baseURL, Size: size})
		}

		offset, status, err := t.head(ctx, uploadURL)
		if err != nil {
			lastErr = err
			if status == http.StatusNotFound || status == http.StatusGone {
				// Expired or removed on the server: start a new upload.
				t.clearState()
				uploadURL = ""
			} else if t.stopOnRateLimit && isThrottled(err) {
				return err
			}
			continue
		}

		if offset >= size {
			// Every byte is there but the upload was not finalized; a finished
			// tus upload cannot be finalized again, so upload it once more.
			if restartedAfterComplete {
				return errors.New("tus upload did not finalize")
			}
			t.terminate(ctx, uploadURL)
			t.clearState()
			uploadURL = ""
			restartedAfterComplete = true
			continue
		}

		progressed := false
		var patchErr error
		for offset < size {
			length := min(int64(tusChunkSize), size-offset)
			newOffset, err := t.patch(ctx, uploadURL, io.NewSectionReader(f, offset, length), offset, length)
			if err != nil {
				patchErr = fmt.Errorf("at byte %d of %d: %w", offset, size, err)
				break
			}
			if newOffset > offset {
				progressed = true
			}
			offset = newOffset
		}
		if patchErr == nil {
			t.clearState()
			return nil
		}
		lastErr = patchErr
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t.stopOnRateLimit && isThrottled(patchErr) {
			return patchErr
		}
		if progressed {
			// Real progress refreshes the retry budget; repeated failures at
			// the same offset still give up after tusMaxAttempts.
			attempt = 0
		}
	}
	return fmt.Errorf("tus upload did not complete: %w", lastErr)
}

func (t *tusSession) create(ctx context.Context, size int64, metadata string) (string, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Tus-Resumable", tusVersion)
	req.Header.Set("Upload-Length", strconv.FormatInt(size, 10))
	req.Header.Set("Upload-Metadata", metadata)
	t.headers(req.Header, true)
	resp, err := t.client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", resp.StatusCode, responseError("create upload", resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	location := resp.Header.Get("Location")
	if location == "" {
		return "", resp.StatusCode, errors.New("create upload: no Location header")
	}
	return resolveLocation(t.baseURL, location), resp.StatusCode, nil
}

func (t *tusSession) head(ctx context.Context, uploadURL string) (int64, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, uploadURL, nil)
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Tus-Resumable", tusVersion)
	t.headers(req.Header, false)
	resp, err := t.client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return 0, resp.StatusCode, responseError("upload offset", resp)
	}
	offset, err := strconv.ParseInt(resp.Header.Get("Upload-Offset"), 10, 64)
	if err != nil {
		return 0, resp.StatusCode, fmt.Errorf("invalid Upload-Offset %q", resp.Header.Get("Upload-Offset"))
	}
	return offset, resp.StatusCode, nil
}

func (t *tusSession) patch(ctx context.Context, uploadURL string, body io.Reader, offset, length int64) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, uploadURL, body)
	if err != nil {
		return offset, err
	}
	req.ContentLength = length
	req.Header.Set("Tus-Resumable", tusVersion)
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
	t.headers(req.Header, false)
	resp, err := t.client.Do(req)
	if err != nil {
		return offset, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return offset, responseError("upload chunk", resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	newOffset, err := strconv.ParseInt(resp.Header.Get("Upload-Offset"), 10, 64)
	if err != nil {
		// A 204 without an offset means the whole chunk was accepted.
		return offset + length, nil
	}
	return newOffset, nil
}

func (t *tusSession) terminate(ctx context.Context, uploadURL string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, uploadURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("Tus-Resumable", tusVersion)
	t.headers(req.Header, false)
	if resp, err := t.client.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

func (t *tusSession) loadState(size int64) string {
	data, err := os.ReadFile(t.statePath)
	if err != nil {
		return ""
	}
	var st tusState
	if json.Unmarshal(data, &st) != nil || st.BaseURL != t.baseURL || st.Size != size {
		return ""
	}
	return st.UploadURL
}

func (t *tusSession) saveState(st tusState) {
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(t.statePath), 0o750); err != nil {
		return
	}
	_ = os.WriteFile(t.statePath, data, 0o600)
}

func (t *tusSession) clearState() { _ = os.Remove(t.statePath) }

// encodeMetadata builds the tus Upload-Metadata header: sorted
// "key base64(value)" pairs, empty values left out.
func encodeMetadata(values map[string]string) string {
	parts := make([]string, 0, len(values))
	for k, v := range values {
		if v != "" {
			parts = append(parts, k+" "+base64.StdEncoding.EncodeToString([]byte(v)))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// resolveLocation keeps the configured base URL and appends the upload id
// from Location, so a proxy rewriting the host does not break the upload.
func resolveLocation(baseURL, location string) string {
	if ref, err := url.Parse(location); err == nil {
		if trimmed := strings.Trim(ref.Path, "/"); trimmed != "" {
			segments := strings.Split(trimmed, "/")
			return strings.TrimRight(baseURL, "/") + "/" + segments[len(segments)-1]
		}
	}
	return location
}

// ThrottledError is returned when Hub answers 429: the organisation reached
// its upload limit. Uploads pause until RetryAfter has passed.
type ThrottledError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *ThrottledError) Error() string {
	return fmt.Sprintf("upload limit reached, retry after %s: %v", e.RetryAfter, e.Err)
}

func (e *ThrottledError) Unwrap() error { return e.Err }

func isThrottled(err error) bool {
	var throttled *ThrottledError
	return errors.As(err, &throttled)
}

// responseError reads a short error body; a 429 becomes a ThrottledError.
func responseError(what string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
	err := fmt.Errorf("%s: %s", what, resp.Status)
	if msg := strings.TrimSpace(string(body)); msg != "" {
		err = fmt.Errorf("%s: %s: %q", what, resp.Status, msg)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return &ThrottledError{RetryAfter: retryAfter(resp.Header.Get("Retry-After")), Err: err}
	}
	return err
}

func retryAfter(v string) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		if d := time.Until(at); d > 0 {
			return d
		}
	}
	return time.Minute
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
