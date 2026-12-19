package ring

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	clientAPI  = "https://api.ring.com/clients_api/"
	appAPI     = "https://prd-api-us.prd.rings.solutions/api/v1/"
	apiVersion = 11
	// Ring forgets a session after about a day; ring-client-api renews it
	// every 12 hours.
	sessionLife = 12 * time.Hour
)

// StatusError is a non-2xx answer from a Ring API.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	body := strings.TrimSpace(e.Body)
	if len(body) > 300 {
		body = body[:300] + "..."
	}
	return fmt.Sprintf("Ring API: %d %s", e.Status, body)
}

// Client talks to Ring's REST APIs.
type Client struct {
	Auth *Auth
	HTTP *http.Client
	// ClientAPI and AppAPI override the API roots (tests).
	ClientAPI string
	AppAPI    string

	mu        sync.Mutex
	sessionAt time.Time
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) clientURL(path string) string {
	if c.ClientAPI != "" {
		return strings.TrimSuffix(c.ClientAPI, "/") + "/" + path
	}
	return clientAPI + path
}

func (c *Client) appURL(path string) string {
	if c.AppAPI != "" {
		return strings.TrimSuffix(c.AppAPI, "/") + "/" + path
	}
	return appAPI + path
}

// ensureSession registers this agent as a device of the account (as the
// app does on start); the clients_api endpoints need it.
func (c *Client) ensureSession(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sessionAt.IsZero() && time.Since(c.sessionAt) < sessionLife {
		return nil
	}
	body := map[string]any{"device": map[string]any{
		"hardware_id": c.Auth.HardwareID(),
		"metadata":    map[string]any{"api_version": apiVersion, "device_model": "uug-ai doorbell agent"},
		"os":          "android",
	}}
	if _, err := c.send(ctx, http.MethodPost, c.clientURL("session"), body); err != nil {
		return fmt.Errorf("start Ring session: %w", err)
	}
	c.sessionAt = time.Now()
	return nil
}

func (c *Client) dropSession() {
	c.mu.Lock()
	c.sessionAt = time.Time{}
	c.mu.Unlock()
}

// do calls a Ring API with a session, renewing the access token or the
// session once when Ring rejects them.
func (c *Client) do(ctx context.Context, method, u string, body any) ([]byte, error) {
	for attempt := 0; ; attempt++ {
		if err := c.ensureSession(ctx); err != nil {
			return nil, err
		}
		b, err := c.send(ctx, method, u, body)
		var se *StatusError
		if attempt == 0 && errors.As(err, &se) {
			switch {
			case se.Status == http.StatusUnauthorized:
				c.Auth.Invalidate()
				c.dropSession()
				continue
			case se.Status == http.StatusNotFound && strings.Contains(se.Body, c.Auth.HardwareID()):
				// "Session hardware_id not found": Ring forgot the session.
				c.dropSession()
				continue
			}
		}
		return b, err
	}
}

// send makes one authorized request.
func (c *Client) send(ctx context.Context, method, u string, body any) ([]byte, error) {
	token, err := c.Auth.AccessToken(ctx)
	if err != nil {
		return nil, err
	}
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("hardware_id", c.Auth.HardwareID())
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &StatusError{Status: resp.StatusCode, Body: string(b)}
	}
	return b, nil
}

// Device is a Ring camera or doorbell.
type Device struct {
	ID          int64  `json:"id"`
	Description string `json:"description"` // the name in the Ring app
	Kind        string `json:"kind"`        // model code, e.g. doorbell_v4
	LocationID  string `json:"location_id"`
	// BatteryLife is set on battery-powered models (a percentage, as a
	// number or a string).
	BatteryLife any `json:"battery_life"`
}

// Battery reports a battery-powered camera.
func (d Device) Battery() bool { return d.BatteryLife != nil }

// Devices lists the account's doorbells and cameras: its own, and those
// shared with it.
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	b, err := c.do(ctx, http.MethodGet, c.clientURL("ring_devices"), nil)
	if err != nil {
		return nil, err
	}
	return ParseDevices(b)
}

// ParseDevices reads a ring_devices answer.
func ParseDevices(b []byte) ([]Device, error) {
	var r struct {
		Doorbots           []Device `json:"doorbots"`
		AuthorizedDoorbots []Device `json:"authorized_doorbots"`
		StickupCams        []Device `json:"stickup_cams"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("read Ring devices: %w", err)
	}
	var out []Device
	seen := map[int64]bool{}
	for _, list := range [][]Device{r.Doorbots, r.AuthorizedDoorbots, r.StickupCams} {
		for _, d := range list {
			if d.ID != 0 && !seen[d.ID] {
				seen[d.ID] = true
				out = append(out, d)
			}
		}
	}
	return out, nil
}

// Recording is a recorded event in the camera's history.
type Recording struct {
	DingID    string  `json:"ding_id"`
	CreatedAt int64   `json:"created_at"` // unix ms
	Duration  float64 `json:"duration"`   // seconds
	Kind      string  `json:"kind"`       // motion, ding, on_demand (a live view), ...
	State     string  `json:"state"`
	Favorite  bool    `json:"favorite"`
}

// History lists the camera's recordings between from and to (video search).
// Recordings are kept only with a Ring Protect plan.
func (c *Client) History(ctx context.Context, deviceID int64, from, to time.Time) ([]Recording, error) {
	q := url.Values{}
	q.Set("doorbot_id", strconv.FormatInt(deviceID, 10))
	q.Set("date_from", strconv.FormatInt(from.UnixMilli(), 10))
	q.Set("date_to", strconv.FormatInt(to.UnixMilli(), 10))
	q.Set("order", "asc")
	q.Set("api_version", strconv.Itoa(apiVersion))
	q.Add("includes[]", "pva")
	b, err := c.do(ctx, http.MethodGet, c.clientURL("video_search/history?"+q.Encode()), nil)
	if err != nil {
		return nil, err
	}
	return ParseHistory(b)
}

// ParseHistory reads a video search answer.
func ParseHistory(b []byte) ([]Recording, error) {
	var r struct {
		VideoSearch []struct {
			DingID    json.RawMessage `json:"ding_id"` // a string, or a number in older answers
			CreatedAt int64           `json:"created_at"`
			Duration  float64         `json:"duration"`
			Kind      string          `json:"kind"`
			State     string          `json:"state"`
			Favorite  bool            `json:"favorite"`
		} `json:"video_search"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("read Ring history: %w", err)
	}
	out := make([]Recording, 0, len(r.VideoSearch))
	for _, v := range r.VideoSearch {
		id := strings.Trim(string(v.DingID), `"`)
		if id == "" || id == "null" {
			continue
		}
		out = append(out, Recording{DingID: id, CreatedAt: v.CreatedAt, Duration: v.Duration, Kind: v.Kind, State: v.State, Favorite: v.Favorite})
	}
	return out, nil
}

// RecordingURL returns a short-lived link to the recording's MP4.
func (c *Client) RecordingURL(ctx context.Context, dingID string) (string, error) {
	b, err := c.do(ctx, http.MethodGet, c.clientURL("dings/"+url.PathEscape(dingID)+"/recording?disable_redirect=true"), nil)
	if err != nil {
		return "", err
	}
	var r struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.URL == "" {
		return "", fmt.Errorf("Ring gave no recording link: %s", b)
	}
	return r.URL, nil
}

// Download saves the recording's MP4 at dst.
func (c *Client) Download(ctx context.Context, dingID, dst string) (int64, error) {
	link, err := c.RecordingURL(ctx, dingID)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return 0, &StatusError{Status: resp.StatusCode, Body: string(b)}
	}
	f, err := os.Create(dst)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return 0, err
	}
	return n, nil
}

// SignalTicket returns a ticket for the live view signalling websocket.
func (c *Client) SignalTicket(ctx context.Context) (string, error) {
	b, err := c.do(ctx, http.MethodPost, c.appURL("clap/ticket/request/signalsocket"), nil)
	if err != nil {
		return "", err
	}
	var r struct {
		Ticket string `json:"ticket"`
	}
	if err := json.Unmarshal(b, &r); err != nil || r.Ticket == "" {
		return "", fmt.Errorf("Ring gave no signalling ticket: %s", b)
	}
	return r.Ticket, nil
}
