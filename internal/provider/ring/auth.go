// Package ring is the Ring provider. Ring has no public API for its own
// customers, so this speaks the API the Ring app uses, as reverse
// engineered by ring-client-api (github.com/dgreif/ring) and go2rtc's Ring
// support (github.com/AlexxIT/go2rtc, pkg/ring): OAuth with the Android
// app's client id and a refresh token, the clients_api REST endpoints for
// cameras and recorded events, and Ring's WebRTC signalling websocket for
// live view. Ring may change any of it without notice.
package ring

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	oauthURL  = "https://oauth.ring.com/oauth/token"
	clientID  = "ring_official_android"
	userAgent = "android:com.ringapp"
)

// loginURL is the OAuth endpoint Login uses (tests change it).
var loginURL = oauthURL

// Token is what a refresh token string carries: Ring's refresh token and
// the hardware id it was issued to. It is encoded like ring-client-api and
// go2rtc do (base64 of {"rt":..,"hid":..}), so a token from either works.
type Token struct {
	RefreshToken string `json:"rt"`
	HardwareID   string `json:"hid"`
}

// Encode returns the token as a RING_REFRESH_TOKEN value.
func (t Token) Encode() string {
	b, _ := json.Marshal(t)
	return base64.StdEncoding.EncodeToString(b)
}

// ParseToken reads a RING_REFRESH_TOKEN value. A bare Ring refresh token
// (an older format) gets a hardware id derived from it.
func ParseToken(s string) (Token, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Token{}, errors.New("empty Ring refresh token")
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		var t Token
		if json.Unmarshal(b, &t) == nil && t.RefreshToken != "" {
			if t.HardwareID == "" {
				t.HardwareID = hardwareIDFrom(t.RefreshToken)
			}
			return t, nil
		}
	}
	return Token{RefreshToken: s, HardwareID: hardwareIDFrom(s)}, nil
}

func hardwareIDFrom(seed string) string {
	h := sha256.Sum256([]byte("doorbell-agent:" + seed))
	return uuidFrom(h[:16])
}

// NewHardwareID returns a random hardware id for a new sign-in: Ring ties
// a session to it, as to a phone.
func NewHardwareID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return uuidFrom(b[:])
}

func uuidFrom(b []byte) string {
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// TwoFactorError asks for a verification code (Ring answered 412).
type TwoFactorError struct {
	// Prompt tells where the code was sent.
	Prompt string
}

func (e *TwoFactorError) Error() string { return "Ring needs a verification code: " + e.Prompt }

// AuthError is a refused sign-in or token refresh.
type AuthError struct {
	Status int
	Body   string
}

func (e *AuthError) Error() string {
	msg := fmt.Sprintf("Ring sign-in failed: %d %s", e.Status, strings.TrimSpace(e.Body))
	switch {
	case e.Status == http.StatusTooManyRequests:
		msg += " (too many attempts; Ring allows 10 codes in 10 minutes)"
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusBadRequest:
		msg += " (sign in again with: doorbell ring-login)"
	}
	return msg
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
}

// Auth keeps a Ring access token fresh. Ring replaces the refresh token on
// every refresh and the old one stops working soon after, so OnRefresh must
// save the new one (see TokenFile).
type Auth struct {
	HTTP      *http.Client
	OnRefresh func(Token)
	// URL overrides the OAuth endpoint (tests).
	URL string

	mu      sync.Mutex
	token   Token
	access  string
	expires time.Time
}

// NewAuth starts from a saved token.
func NewAuth(t Token, client *http.Client, onRefresh func(Token)) *Auth {
	return &Auth{HTTP: client, OnRefresh: onRefresh, token: t}
}

// HardwareID is the id Ring knows this agent by.
func (a *Auth) HardwareID() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token.HardwareID
}

// AccessToken returns a valid access token, refreshing it when needed.
func (a *Auth) AccessToken(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.access != "" && time.Now().Before(a.expires) {
		return a.access, nil
	}
	tr, err := a.request(ctx, map[string]string{"grant_type": "refresh_token", "refresh_token": a.token.RefreshToken}, a.token.HardwareID, "")
	if err != nil {
		// The refresh token is kept: a failure (Ring down, no network) must
		// not lose the only way back in.
		return "", err
	}
	a.apply(tr)
	return a.access, nil
}

// Invalidate drops the access token after Ring rejected it.
func (a *Auth) Invalidate() {
	a.mu.Lock()
	a.access = ""
	a.mu.Unlock()
}

func (a *Auth) apply(tr tokenResponse) {
	a.access = tr.AccessToken
	a.expires = time.Now().Add(time.Duration(max(tr.ExpiresIn-60, 30)) * time.Second)
	if tr.RefreshToken != "" && tr.RefreshToken != a.token.RefreshToken {
		a.token.RefreshToken = tr.RefreshToken
		if a.OnRefresh != nil {
			a.OnRefresh(a.token)
		}
	}
}

// Login signs in with the account's email and password. Without code, an
// account with two-factor authentication answers *TwoFactorError (Ring
// sends the code by SMS or email, or the authenticator app has it); call
// again with the code. hardwareID names this agent to Ring.
func Login(ctx context.Context, client *http.Client, email, password, code, hardwareID string) (Token, error) {
	a := &Auth{HTTP: client, URL: loginURL}
	tr, err := a.request(ctx, map[string]string{"grant_type": "password", "username": email, "password": password}, hardwareID, code)
	if err != nil {
		return Token{}, err
	}
	if tr.RefreshToken == "" {
		return Token{}, errors.New("Ring answered without a refresh token")
	}
	return Token{RefreshToken: tr.RefreshToken, HardwareID: hardwareID}, nil
}

func (a *Auth) request(ctx context.Context, grant map[string]string, hardwareID, code string) (tokenResponse, error) {
	grant["client_id"] = clientID
	grant["scope"] = "client"
	body, _ := json.Marshal(grant)
	u := a.URL
	if u == "" {
		u = oauthURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return tokenResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("hardware_id", hardwareID)
	req.Header.Set("2fa-support", "true")
	if code != "" {
		req.Header.Set("2fa-code", code)
	}
	client := a.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return tokenResponse{}, fmt.Errorf("Ring sign-in: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusPreconditionFailed {
		var tfa struct {
			TSVState string `json:"tsv_state"`
			Phone    string `json:"phone"`
		}
		_ = json.Unmarshal(b, &tfa)
		prompt := "sent to your phone or email"
		switch {
		case tfa.TSVState == "totp":
			prompt = "from your authenticator app"
		case tfa.TSVState != "":
			prompt = fmt.Sprintf("sent to %s by %s", tfa.Phone, tfa.TSVState)
		}
		return tokenResponse{}, &TwoFactorError{Prompt: prompt}
	}
	if resp.StatusCode != http.StatusOK {
		return tokenResponse{}, &AuthError{Status: resp.StatusCode, Body: string(b)}
	}
	var tr tokenResponse
	if err := json.Unmarshal(b, &tr); err != nil || tr.AccessToken == "" {
		return tokenResponse{}, fmt.Errorf("Ring sign-in: unexpected answer: %s", b)
	}
	return tr, nil
}

// TokenFile keeps the newest refresh token across restarts. It remembers
// which RING_REFRESH_TOKEN it started from: a new token in the environment
// (after doorbell ring-login) wins over the saved one.
type TokenFile struct {
	Path string
}

type tokenFile struct {
	Seed  string `json:"seed"` // hash of the RING_REFRESH_TOKEN it came from
	Token string `json:"token"`
}

func seedOf(s string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(s)))
	return hex.EncodeToString(h[:8])
}

// Load returns the token to start with: the saved one when it descends from
// env, otherwise env itself.
func (f TokenFile) Load(env string) (Token, error) {
	if b, err := os.ReadFile(f.Path); err == nil {
		var saved tokenFile
		if json.Unmarshal(b, &saved) == nil && saved.Seed == seedOf(env) && saved.Token != "" {
			return ParseToken(saved.Token)
		}
	}
	return ParseToken(env)
}

// Save stores a refreshed token, descending from env.
func (f TokenFile) Save(env string, t Token) error {
	b, err := json.Marshal(tokenFile{Seed: seedOf(env), Token: t.Encode()})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o700); err != nil {
		return err
	}
	tmp := f.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.Path)
}
