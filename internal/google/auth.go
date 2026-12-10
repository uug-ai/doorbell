// Package google signs in to a Google account the way the Google Home Android
// app does, so the agent can reach the Nest services behind the Google Home
// app: a long-lived master token (aas_...) is exchanged for short-lived
// OAuth access tokens, one per scope.
//
// None of this is a public API. It is the flow of the gpsoauth and
// glocaltokens Python libraries (used by Home Assistant integrations), ported
// to Go; Google can change it at any time.
package google

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // the signature format uses SHA-1, it is not a security check here
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Scopes the agent asks access tokens for.
const (
	// ScopeNest reads Nest camera events and clips.
	ScopeNest = "oauth2:https://www.googleapis.com/auth/nest-account"
	// ScopeHome reads the home graph (the devices of the account).
	ScopeHome = "oauth2:https://www.google.com/accounts/OAuthLogin"
)

const (
	authURL   = "https://android.clients.google.com/auth"
	userAgent = "GoogleAuth/1.4"
	// The Google Home app and its signing certificate.
	homeApp       = "com.google.android.apps.chromecast.app"
	homeClientSig = "24bb24c05e47e0aefa68a58a766179d9b613a600"
	// Google Play Services, for the master login.
	playClientSig  = "38918a453d07199354f8b19af05ec6562ced5788"
	playServicesV  = "240913000"
	tokenLifetime  = time.Hour // when Google gives no expiry
	refreshMargin  = 5 * time.Minute
	requestTimeout = 30 * time.Second
)

// googlePlayKey is the public key Google Play Services 7.3.29 encrypts the
// login with (from gpsoauth).
const googlePlayKey = "AAAAgMom/1a/v0lblO2Ubrt60J2gcuXSljGFQXgcyZWveWLEwo6prwgi3iJIZdodyhKZQrNWp5nKJ3srRXcUW+F1BD3baEVGcmEgqaLZUNBjm057pKRI16kB0YppeGx5qIQ5QjKzsR8ETQbKLNWgRY0QRNVz34kMJR3P/LgHax/6rmf5AAAAAwEAAQ=="

// AuthError is a refusal from Google's sign-in service, such as
// BadAuthentication (wrong or revoked token) or NeedsBrowser.
type AuthError struct {
	Code   string
	Detail string
}

func (e *AuthError) Error() string {
	msg := "google sign-in refused: " + e.Code
	if e.Detail != "" {
		msg += " (" + e.Detail + ")"
	}
	return msg
}

// Auth hands out access tokens for one Google account.
type Auth struct {
	Email       string
	MasterToken string
	// AndroidID identifies this agent as a device to Google; keep it stable.
	AndroidID string
	// AuthURL overrides the sign-in endpoint (tests).
	AuthURL string
	Client  *http.Client

	mu     sync.Mutex
	tokens map[string]accessToken
}

type accessToken struct {
	value   string
	expires time.Time
}

// NewAuth returns an Auth with a stable Android ID derived from the email and
// an HTTP client that suits Google's sign-in service.
func NewAuth(email, masterToken string) *Auth {
	return &Auth{
		Email:       email,
		MasterToken: masterToken,
		AndroidID:   AndroidID(email),
		Client:      AuthHTTPClient(),
	}
}

// AndroidID derives a 16 hex digit device ID from the email, so restarts
// look like the same device to Google.
func AndroidID(email string) string {
	sum := sha256.Sum256([]byte("uug-ai/doorbell:" + strings.ToLower(strings.TrimSpace(email))))
	return hex.EncodeToString(sum[:8])
}

// AuthHTTPClient returns a client for android.clients.google.com. Google
// answers 403 BadAuthentication when the TLS handshake offers ALPN, so this
// client speaks HTTP/1.1 over a handshake without it.
func AuthHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tlsConn := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
			if err := tlsConn.HandshakeContext(ctx); err != nil {
				conn.Close()
				return nil, err
			}
			return tlsConn, nil
		},
		ForceAttemptHTTP2:     false,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: requestTimeout,
		MaxIdleConns:          2,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{Transport: transport, Timeout: requestTimeout}
}

// AccessToken returns a valid access token for scope, from cache while it
// has more than a few minutes left.
func (a *Auth) AccessToken(ctx context.Context, scope string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t, ok := a.tokens[scope]; ok && time.Until(t.expires) > refreshMargin {
		return t.value, nil
	}
	if a.Email == "" || a.MasterToken == "" {
		return "", errors.New("google account not configured (GOOGLE_EMAIL and GOOGLE_MASTER_TOKEN)")
	}
	res, err := a.post(ctx, url.Values{
		"accountType":                  {"HOSTED_OR_GOOGLE"},
		"Email":                        {escapeEmail(a.Email)},
		"has_permission":               {"1"},
		"EncryptedPasswd":              {a.MasterToken},
		"service":                      {scope},
		"source":                       {"android"},
		"androidId":                    {a.AndroidID},
		"app":                          {homeApp},
		"client_sig":                   {homeClientSig},
		"device_country":               {"us"},
		"operatorCountry":              {"us"},
		"lang":                         {"en"},
		"sdk_version":                  {"17"},
		"google_play_services_version": {playServicesV},
	})
	if err != nil {
		return "", err
	}
	value := res["Auth"]
	if value == "" {
		return "", errors.New("google sign-in returned no access token")
	}
	expires := time.Now().Add(tokenLifetime)
	if s, err := strconv.ParseInt(res["Expiry"], 10, 64); err == nil && s > 0 {
		expires = time.Unix(s, 0)
	}
	if a.tokens == nil {
		a.tokens = map[string]accessToken{}
	}
	a.tokens[scope] = accessToken{value: value, expires: expires}
	return value, nil
}

// Invalidate drops the cached token for scope, after Google rejected it.
func (a *Auth) Invalidate(scope string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.tokens, scope)
}

// MasterLogin signs in with an email and an app password (Google account
// settings, App passwords) and returns a master token (aas_...). This is what
// Android does when an account is added to a phone; the password is
// encrypted with Google Play Services' public key.
func MasterLogin(ctx context.Context, client *http.Client, email, password, androidID string) (string, error) {
	encrypted, err := encryptLogin(email, password)
	if err != nil {
		return "", err
	}
	a := &Auth{Client: client}
	res, err := a.post(ctx, url.Values{
		"accountType":                  {"HOSTED_OR_GOOGLE"},
		"Email":                        {email},
		"has_permission":               {"1"},
		"add_account":                  {"1"},
		"EncryptedPasswd":              {encrypted},
		"service":                      {"ac2dm"},
		"source":                       {"android"},
		"androidId":                    {androidID},
		"device_country":               {"us"},
		"operatorCountry":              {"us"},
		"lang":                         {"en"},
		"sdk_version":                  {"17"},
		"google_play_services_version": {playServicesV},
		"client_sig":                   {playClientSig},
		"callerSig":                    {playClientSig},
		"droidguard_results":           {"dummy123"},
	})
	if err != nil {
		return "", err
	}
	token := res["Token"]
	if token == "" {
		return "", errors.New("google sign-in returned no master token")
	}
	return token, nil
}

// ExchangeOAuthToken turns the oauth_token cookie of a browser sign-in at
// https://accounts.google.com/EmbeddedSetup into a master token. Use it when
// Google refuses the app password login.
func ExchangeOAuthToken(ctx context.Context, client *http.Client, email, oauthToken, androidID string) (string, error) {
	a := &Auth{Client: client}
	res, err := a.post(ctx, url.Values{
		"accountType":                  {"HOSTED_OR_GOOGLE"},
		"Email":                        {email},
		"has_permission":               {"1"},
		"add_account":                  {"1"},
		"ACCESS_TOKEN":                 {"1"},
		"Token":                        {oauthToken},
		"service":                      {"ac2dm"},
		"source":                       {"android"},
		"androidId":                    {androidID},
		"device_country":               {"us"},
		"operatorCountry":              {"us"},
		"lang":                         {"en"},
		"sdk_version":                  {"17"},
		"google_play_services_version": {playServicesV},
		"client_sig":                   {playClientSig},
		"callerSig":                    {playClientSig},
		"droidguard_results":           {"dummy123"},
	})
	if err != nil {
		return "", err
	}
	token := res["Token"]
	if token == "" {
		return "", errors.New("google sign-in returned no master token")
	}
	return token, nil
}

func (a *Auth) post(ctx context.Context, form url.Values) (map[string]string, error) {
	endpoint := a.AuthURL
	if endpoint == "" {
		endpoint = authURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", userAgent)
	client := a.Client
	if client == nil {
		client = AuthHTTPClient()
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("google sign-in: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("google sign-in: %w", err)
	}
	res := ParseAuthResponse(string(body))
	if code := res["Error"]; code != "" {
		return nil, &AuthError{Code: code, Detail: res["ErrorDetail"]}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("google sign-in: HTTP %d", resp.StatusCode)
	}
	return res, nil
}

// ParseAuthResponse reads the key=value lines of a sign-in response.
func ParseAuthResponse(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "=")
		if ok && key != "" {
			out[key] = value
		}
	}
	return out
}

// escapeEmail escapes "+" as glocaltokens does, for addresses like
// name+tag@gmail.com.
func escapeEmail(email string) string { return strings.ReplaceAll(email, "+", "%2B") }

// encryptLogin builds gpsoauth's EncryptedPasswd: 0x00, the first 4 bytes of
// the SHA-1 of the key struct, then RSA-OAEP(SHA-1) of "email\x00password",
// all URL-safe base64.
func encryptLogin(email, password string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(googlePlayKey)
	if err != nil {
		return "", err
	}
	key, err := parseKeyStruct(raw)
	if err != nil {
		return "", err
	}
	digest := sha1.Sum(raw)                                                                             //nolint:gosec // part of the format
	encrypted, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, key, []byte(email+"\x00"+password), nil) //nolint:gosec // part of the format
	if err != nil {
		return "", err
	}
	sig := append([]byte{0}, digest[:4]...)
	sig = append(sig, encrypted...)
	return base64.URLEncoding.EncodeToString(sig), nil
}

// parseKeyStruct reads <len><modulus><len><exponent>, big-endian.
func parseKeyStruct(raw []byte) (*rsa.PublicKey, error) {
	read := func(b []byte) ([]byte, []byte, error) {
		if len(b) < 4 {
			return nil, nil, errors.New("short key")
		}
		n := int(binary.BigEndian.Uint32(b))
		if len(b) < 4+n {
			return nil, nil, errors.New("short key")
		}
		return b[4 : 4+n], b[4+n:], nil
	}
	mod, rest, err := read(raw)
	if err != nil {
		return nil, err
	}
	exp, _, err := read(rest)
	if err != nil {
		return nil, err
	}
	e := new(big.Int).SetBytes(exp)
	if !e.IsInt64() {
		return nil, errors.New("bad key exponent")
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(mod), E: int(e.Int64())}, nil
}
