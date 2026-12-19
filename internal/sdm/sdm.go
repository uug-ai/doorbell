// Package sdm talks to Google's Smart Device Management API, the official
// Nest API. The agent only uses it for live view: SDM can open a WebRTC
// stream to a camera, which the unofficial event-clip endpoints cannot.
//
// Sign-in is a one-time OAuth consent through Google's partner connections
// page for a Device Access project; the refresh token it yields is kept in
// the agent's configuration and swapped for short-lived access tokens.
package sdm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// Scope is the OAuth scope of the SDM API.
	Scope = "https://www.googleapis.com/auth/sdm.service"
	// DefaultRedirectURI is the redirect URI the one-time sign-in uses; the
	// code is copied from the browser's address bar. It must be listed in
	// the OAuth client's authorized redirect URIs.
	DefaultRedirectURI = "https://www.google.com"

	defaultAPIURL   = "https://smartdevicemanagement.googleapis.com/v1"
	defaultTokenURL = "https://oauth2.googleapis.com/token"
	partnerURL      = "https://nestservices.google.com/partnerconnections"
)

// AuthURL is the consent page for a Device Access project. After approving,
// the browser lands on redirectURI with ?code=... in the address bar.
func AuthURL(projectID, clientID, redirectURI string) string {
	q := url.Values{}
	q.Set("redirect_uri", redirectURI)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent")
	q.Set("client_id", clientID)
	q.Set("response_type", "code")
	q.Set("scope", Scope)
	return partnerURL + "/" + url.PathEscape(projectID) + "/auth?" + q.Encode()
}

// CodeFromInput accepts either the bare authorization code or the whole
// redirect URL copied from the address bar. A URL without a code (an
// address copied too early, e.g. from Google's warning page) yields "".
func CodeFromInput(s string) string {
	s = strings.TrimSpace(s)
	if u, err := url.Parse(s); err == nil && u.Scheme != "" {
		return u.Query().Get("code")
	}
	return s
}

// OAuth holds the OAuth client of the Device Access project.
type OAuth struct {
	ClientID     string
	ClientSecret string
	RefreshToken string
	TokenURL     string // default https://oauth2.googleapis.com/token
	HTTP         *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// TokenError is an error answer from Google's token endpoint.
type TokenError struct {
	Status      int
	Code        string
	Description string
}

func (e *TokenError) Error() string {
	msg := fmt.Sprintf("google token endpoint: %d %s", e.Status, e.Code)
	if e.Description != "" {
		msg += ": " + e.Description
	}
	return msg
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	ExpiresIn        int    `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (o *OAuth) tokenURL() string {
	if o.TokenURL != "" {
		return o.TokenURL
	}
	return defaultTokenURL
}

func (o *OAuth) client() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return http.DefaultClient
}

func (o *OAuth) post(ctx context.Context, form url.Values) (tokenResponse, error) {
	form.Set("client_id", o.ClientID)
	form.Set("client_secret", o.ClientSecret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := o.client().Do(req)
	if err != nil {
		return tokenResponse{}, err
	}
	defer resp.Body.Close()
	var tr tokenResponse
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return tokenResponse{}, err
	}
	_ = json.Unmarshal(body, &tr)
	if resp.StatusCode != http.StatusOK || tr.Error != "" {
		return tokenResponse{}, &TokenError{Status: resp.StatusCode, Code: tr.Error, Description: tr.ErrorDescription}
	}
	return tr, nil
}

// Exchange swaps the authorization code from the consent page for a
// refresh token (and a first access token, which is cached).
func (o *OAuth) Exchange(ctx context.Context, code, redirectURI string) (string, error) {
	tr, err := o.post(ctx, url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {redirectURI},
	})
	if err != nil {
		return "", err
	}
	if tr.RefreshToken == "" {
		return "", errors.New("google returned no refresh token; sign in again (the consent page must ask for offline access)")
	}
	o.mu.Lock()
	o.RefreshToken = tr.RefreshToken
	o.setToken(tr, time.Now())
	o.mu.Unlock()
	return tr.RefreshToken, nil
}

func (o *OAuth) setToken(tr tokenResponse, now time.Time) {
	o.token = tr.AccessToken
	life := time.Duration(tr.ExpiresIn) * time.Second
	if life <= 0 {
		life = time.Hour
	}
	o.expires = now.Add(life)
}

// AccessToken returns a cached access token, refreshing it five minutes
// before it expires.
func (o *OAuth) AccessToken(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.token != "" && now.Before(o.expires.Add(-5*time.Minute)) {
		return o.token, nil
	}
	if o.RefreshToken == "" {
		return "", errors.New("no SDM refresh token: run doorbell sdm-login")
	}
	tr, err := o.post(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {o.RefreshToken},
	})
	if err != nil {
		return "", err
	}
	o.setToken(tr, now)
	return o.token, nil
}

// Invalidate drops the cached access token.
func (o *OAuth) Invalidate() {
	o.mu.Lock()
	o.token = ""
	o.mu.Unlock()
}

// Client calls the SDM API for one Device Access project.
type Client struct {
	ProjectID string
	Auth      *OAuth
	APIURL    string // default https://smartdevicemanagement.googleapis.com/v1
	HTTP      *http.Client
}

// Device is an SDM device.
type Device struct {
	// Name is the full resource name,
	// enterprises/<project>/devices/<id>.
	Name   string
	Type   string // e.g. sdm.devices.types.DOORBELL
	Label  string // the room or custom name shown in the Google Home app
	Traits map[string]json.RawMessage
}

// ID is the last part of the resource name.
func (d Device) ID() string {
	return d.Name[strings.LastIndex(d.Name, "/")+1:]
}

// LiveStreamProtocols lists the protocols of the CameraLiveStream trait
// (WEB_RTC or RTSP); empty when the device has no live stream.
func (d Device) LiveStreamProtocols() []string {
	raw, ok := d.Traits["sdm.devices.traits.CameraLiveStream"]
	if !ok {
		return nil
	}
	var t struct {
		SupportedProtocols []string `json:"supportedProtocols"`
	}
	_ = json.Unmarshal(raw, &t)
	return t.SupportedProtocols
}

// SupportsWebRTC tells whether the device streams over WebRTC.
func (d Device) SupportsWebRTC() bool {
	for _, p := range d.LiveStreamProtocols() {
		if p == "WEB_RTC" {
			return true
		}
	}
	return false
}

type apiDevice struct {
	Name   string                     `json:"name"`
	Type   string                     `json:"type"`
	Traits map[string]json.RawMessage `json:"traits"`
	Parent []struct {
		DisplayName string `json:"displayName"`
	} `json:"parentRelations"`
}

// ParseDevices reads the answer of devices.list.
func ParseDevices(b []byte) ([]Device, error) {
	var r struct {
		Devices []apiDevice `json:"devices"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("parse SDM devices: %w", err)
	}
	out := make([]Device, 0, len(r.Devices))
	for _, d := range r.Devices {
		dev := Device{Name: d.Name, Type: d.Type, Traits: d.Traits}
		var info struct {
			CustomName string `json:"customName"`
		}
		if raw, ok := d.Traits["sdm.devices.traits.Info"]; ok {
			_ = json.Unmarshal(raw, &info)
		}
		dev.Label = info.CustomName
		if dev.Label == "" && len(d.Parent) > 0 {
			dev.Label = d.Parent[0].DisplayName
		}
		out = append(out, dev)
	}
	return out, nil
}

// StatusError is a non-2xx answer from the SDM API.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("SDM API: %d %s", e.Status, e.Body)
}

// Refused reports whether Google declined to open a stream for now: the
// camera cannot stream (a battery doorbell asleep or saving power: 400 "The
// camera is not available for streaming.") or the project is rate limited
// (429). Asking again right away only wakes the camera and spends quota.
func Refused(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.Status == http.StatusTooManyRequests ||
		(se.Status == http.StatusBadRequest && strings.Contains(strings.ToLower(se.Body), "not available"))
}

// ExtendUnsupported reports Google's answer to ExtendWebRtcStream on a
// battery doorbell, whose streams cannot be extended past five minutes.
func ExtendUnsupported(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(se.Body), "not supported for battery")
}

func (c *Client) apiURL() string {
	if c.APIURL != "" {
		return strings.TrimRight(c.APIURL, "/")
	}
	return defaultAPIURL
}

func (c *Client) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// do sends a request and retries once with a fresh token after a 401.
func (c *Client) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		token, err := c.Auth.AccessToken(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, c.apiURL()+"/"+path, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.client().Do(req)
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.Auth.Invalidate()
			continue
		}
		if resp.StatusCode/100 != 2 {
			msg := strings.TrimSpace(string(b))
			if len(msg) > 500 {
				msg = msg[:500]
			}
			return nil, &StatusError{Status: resp.StatusCode, Body: msg}
		}
		return b, nil
	}
}

// Devices lists the project's devices the signed-in user shared with it.
func (c *Client) Devices(ctx context.Context) ([]Device, error) {
	b, err := c.do(ctx, http.MethodGet, "enterprises/"+url.PathEscape(c.ProjectID)+"/devices", nil)
	if err != nil {
		return nil, err
	}
	return ParseDevices(b)
}

// Stream is a WebRTC live stream session.
type Stream struct {
	AnswerSDP      string
	MediaSessionID string
	ExpiresAt      time.Time
}

type commandRequest struct {
	Command string         `json:"command"`
	Params  map[string]any `json:"params"`
}

func (c *Client) command(ctx context.Context, device, command string, params map[string]any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	b, err := c.do(ctx, http.MethodPost, device+":executeCommand", commandRequest{Command: command, Params: params})
	if err != nil {
		return nil, err
	}
	var r struct {
		Results json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("parse %s answer: %w", command, err)
	}
	return r.Results, nil
}

func parseStream(raw json.RawMessage) (Stream, error) {
	var r struct {
		AnswerSDP      string `json:"answerSdp"`
		MediaSessionID string `json:"mediaSessionId"`
		ExpiresAt      string `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Stream{}, err
	}
	s := Stream{AnswerSDP: r.AnswerSDP, MediaSessionID: r.MediaSessionID}
	if r.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339Nano, r.ExpiresAt)
		if err != nil {
			return Stream{}, fmt.Errorf("parse expiresAt %q: %w", r.ExpiresAt, err)
		}
		s.ExpiresAt = t
	}
	return s, nil
}

// GenerateWebRTCStream sends a WebRTC offer to a camera. Google expects the
// offer to hold an audio, a video and a data channel m-line, in that order,
// with all ICE candidates included (no trickle ICE). Streams end after five
// minutes unless extended.
func (c *Client) GenerateWebRTCStream(ctx context.Context, device, offerSDP string) (Stream, error) {
	raw, err := c.command(ctx, device, "sdm.devices.commands.CameraLiveStream.GenerateWebRtcStream",
		map[string]any{"offerSdp": offerSDP})
	if err != nil {
		return Stream{}, err
	}
	s, err := parseStream(raw)
	if err != nil {
		return Stream{}, err
	}
	if s.AnswerSDP == "" {
		return Stream{}, errors.New("google returned no answer SDP")
	}
	return s, nil
}

// ExtendWebRTCStream keeps a stream running for another five minutes.
func (c *Client) ExtendWebRTCStream(ctx context.Context, device, mediaSessionID string) (Stream, error) {
	raw, err := c.command(ctx, device, "sdm.devices.commands.CameraLiveStream.ExtendWebRtcStream",
		map[string]any{"mediaSessionId": mediaSessionID})
	if err != nil {
		return Stream{}, err
	}
	return parseStream(raw)
}

// StopWebRTCStream ends a stream.
func (c *Client) StopWebRTCStream(ctx context.Context, device, mediaSessionID string) error {
	_, err := c.command(ctx, device, "sdm.devices.commands.CameraLiveStream.StopWebRtcStream",
		map[string]any{"mediaSessionId": mediaSessionID})
	return err
}
