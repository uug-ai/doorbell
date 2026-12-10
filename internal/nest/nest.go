// Package nest reads camera events and downloads their clips from the
// endpoints the Google Home web app uses (nest-camera-frontend). They are not
// a public API: the request format comes from community projects such as
// google-nest-telegram-sync and may change without notice.
package nest

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the Nest camera frontend.
const DefaultBaseURL = "https://nest-camera-frontend.googleapis.com"

const namespace = "nest-phoenix-prod"

// TokenSource gives access tokens for the Nest scope.
type TokenSource interface {
	NestToken(ctx context.Context) (string, error)
	InvalidateNestToken()
}

// Client talks to the Nest camera frontend.
type Client struct {
	BaseURL string
	Tokens  TokenSource
	HTTP    *http.Client
}

// Event is one recorded camera event (a DASH period in the event manifest).
type Event struct {
	Start    time.Time
	Duration time.Duration
	// ID is the period id when the manifest has one.
	ID string
	// Attrs holds every attribute of the period, to learn what Google sends.
	Attrs map[string]string
}

// End is when the event stopped (or the last moment recorded so far).
func (e Event) End() time.Time { return e.Start.Add(e.Duration) }

// StatusError is an unexpected HTTP status from the frontend.
type StatusError struct {
	Op     string
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	msg := fmt.Sprintf("%s: HTTP %d", e.Op, e.Status)
	if e.Body != "" {
		msg += ": " + e.Body
	}
	return msg
}

func (c *Client) base() string {
	if c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return DefaultBaseURL
}

// Events lists the camera's events that overlap [start, end].
func (c *Client) Events(ctx context.Context, deviceID string, start, end time.Time) ([]Event, error) {
	q := url.Values{
		"start_time": {start.UTC().Format("2006-01-02T15:04:05.000Z")},
		"end_time":   {end.UTC().Format("2006-01-02T15:04:05.000Z")},
		"types":      {"4"},
		"variant":    {"2"},
	}
	u := c.base() + "/dashmanifest/namespace/" + namespace + "/device/" + url.PathEscape(deviceID) + "?" + q.Encode()
	resp, err := c.get(ctx, "list events", u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("list events: %w", err)
	}
	return ParseManifest(body)
}

// Download saves the clip of [start, end] as an MP4 at dst, through a
// dst+".part" file. It returns the size.
func (c *Client) Download(ctx context.Context, deviceID string, start, end time.Time, dst string) (int64, error) {
	q := url.Values{
		"start_time": {strconv.FormatInt(start.UnixMilli(), 10)},
		"end_time":   {strconv.FormatInt(end.UnixMilli(), 10)},
	}
	u := c.base() + "/mp4clip/namespace/" + namespace + "/device/" + url.PathEscape(deviceID) + "?" + q.Encode()
	resp, err := c.get(ctx, "download clip", u)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	part := dst + ".part"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(part)
		return 0, fmt.Errorf("download clip: %w", err)
	}
	if n == 0 {
		_ = os.Remove(part)
		return 0, errors.New("download clip: empty response")
	}
	if err := os.Rename(part, dst); err != nil {
		return 0, err
	}
	return n, nil
}

// get sends an authorized GET and retries once with a new token after a 401.
func (c *Client) get(ctx context.Context, op, u string) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		token, err := c.Tokens.NestToken(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.Tokens.InvalidateNestToken()
			continue
		}
		return nil, &StatusError{Op: op, Status: resp.StatusCode, Body: strings.TrimSpace(string(body))}
	}
}

// ParseManifest reads the events (periods) of an event manifest.
func ParseManifest(b []byte) ([]Event, error) {
	var mpd struct {
		Periods []struct {
			Attrs []xml.Attr `xml:",any,attr"`
		} `xml:"Period"`
	}
	if err := xml.Unmarshal(b, &mpd); err != nil {
		return nil, fmt.Errorf("parse event manifest: %w", err)
	}
	events := make([]Event, 0, len(mpd.Periods))
	for i, p := range mpd.Periods {
		attrs := make(map[string]string, len(p.Attrs))
		for _, a := range p.Attrs {
			attrs[a.Name.Local] = a.Value
		}
		start, err := time.Parse(time.RFC3339Nano, attrs["programDateTime"])
		if err != nil {
			return nil, fmt.Errorf("parse event manifest: period %d: programDateTime %q: %w", i, attrs["programDateTime"], err)
		}
		duration, err := ParseISODuration(attrs["duration"])
		if err != nil {
			return nil, fmt.Errorf("parse event manifest: period %d: %w", i, err)
		}
		events = append(events, Event{Start: start.UTC(), Duration: duration, ID: attrs["id"], Attrs: attrs})
	}
	return events, nil
}

var isoDuration = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)

// ParseISODuration reads an ISO 8601 duration such as PT1M2.345S.
func ParseISODuration(s string) (time.Duration, error) {
	m := isoDuration.FindStringSubmatch(s)
	if m == nil || s == "P" || s == "PT" {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	var d time.Duration
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if m[i+1] != "" {
			n, err := strconv.Atoi(m[i+1])
			if err != nil {
				return 0, fmt.Errorf("invalid duration %q", s)
			}
			d += time.Duration(n) * unit
		}
	}
	if m[4] != "" {
		sec, err := strconv.ParseFloat(m[4], 64)
		if err != nil {
			return 0, fmt.Errorf("invalid duration %q", s)
		}
		d += time.Duration(sec * float64(time.Second))
	}
	return d, nil
}
