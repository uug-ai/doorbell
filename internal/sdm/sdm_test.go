package sdm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAuthURL(t *testing.T) {
	u, err := url.Parse(AuthURL("proj-1", "cid.apps.googleusercontent.com", DefaultRedirectURI))
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "nestservices.google.com" || u.Path != "/partnerconnections/proj-1/auth" {
		t.Fatalf("url %s", u)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"client_id": "cid.apps.googleusercontent.com", "redirect_uri": "https://www.google.com",
		"access_type": "offline", "prompt": "consent", "response_type": "code", "scope": Scope,
	} {
		if q.Get(k) != want {
			t.Errorf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
}

func TestCodeFromInput(t *testing.T) {
	for in, want := range map[string]string{
		"4/0Abc": "4/0Abc",
		" https://www.google.com/?code=4/0Abc&scope=x \n": "4/0Abc",
		"https://www.google.com/?code=4%2F0Abc&scope=x":   "4/0Abc",
	} {
		if got := CodeFromInput(in); got != want {
			t.Errorf("CodeFromInput(%q) = %q, want %q", in, got, want)
		}
	}
}

func tokenServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "sec" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"The OAuth client was not found."}`)
			return
		}
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "4/0Abc" || r.Form.Get("redirect_uri") != DefaultRedirectURI {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at1","refresh_token":"1//rt","expires_in":3599}`)
		case "refresh_token":
			if r.Form.Get("refresh_token") != "1//rt" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at2","expires_in":3599}`)
		}
	}))
}

func TestOAuthExchangeAndRefresh(t *testing.T) {
	var calls atomic.Int32
	srv := tokenServer(t, &calls)
	defer srv.Close()

	o := &OAuth{ClientID: "cid", ClientSecret: "sec", TokenURL: srv.URL}
	rt, err := o.Exchange(context.Background(), "4/0Abc", DefaultRedirectURI)
	if err != nil || rt != "1//rt" {
		t.Fatalf("exchange: %q %v", rt, err)
	}
	if tok, _ := o.AccessToken(context.Background()); tok != "at1" || calls.Load() != 1 {
		t.Fatalf("first token must be cached: %q calls=%d", tok, calls.Load())
	}
	o.Invalidate()
	if tok, err := o.AccessToken(context.Background()); tok != "at2" || err != nil {
		t.Fatalf("refresh: %q %v", tok, err)
	}

	bad := &OAuth{ClientID: "cid", ClientSecret: "sec", RefreshToken: "old", TokenURL: srv.URL}
	_, err = bad.AccessToken(context.Background())
	var te *TokenError
	if !asTokenError(err, &te) || te.Code != "invalid_grant" || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("revoked token: %v", err)
	}
	if _, err := (&OAuth{}).AccessToken(context.Background()); err == nil || !strings.Contains(err.Error(), "sdm-login") {
		t.Fatalf("missing refresh token: %v", err)
	}
}

func asTokenError(err error, te **TokenError) bool {
	e, ok := err.(*TokenError)
	if ok {
		*te = e
	}
	return ok
}

const devicesJSON = `{"devices":[
 {"name":"enterprises/p/devices/AVPHw","type":"sdm.devices.types.DOORBELL",
  "traits":{"sdm.devices.traits.Info":{"customName":""},
            "sdm.devices.traits.CameraLiveStream":{"supportedProtocols":["WEB_RTC"]}},
  "parentRelations":[{"parent":"enterprises/p/structures/s/rooms/r","displayName":"Front door"}]},
 {"name":"enterprises/p/devices/AVPHx","type":"sdm.devices.types.CAMERA",
  "traits":{"sdm.devices.traits.Info":{"customName":"Garden cam"},
            "sdm.devices.traits.CameraLiveStream":{"supportedProtocols":["RTSP"]}}},
 {"name":"enterprises/p/devices/T","type":"sdm.devices.types.THERMOSTAT","traits":{}}]}`

func TestParseDevices(t *testing.T) {
	devs, err := ParseDevices([]byte(devicesJSON))
	if err != nil || len(devs) != 3 {
		t.Fatalf("%v %v", devs, err)
	}
	if devs[0].Label != "Front door" || devs[0].ID() != "AVPHw" || !devs[0].SupportsWebRTC() {
		t.Errorf("doorbell: %+v", devs[0])
	}
	if devs[1].Label != "Garden cam" || devs[1].SupportsWebRTC() {
		t.Errorf("rtsp camera: %+v", devs[1])
	}
	if devs[2].LiveStreamProtocols() != nil {
		t.Errorf("thermostat has no live stream")
	}
}

func TestClientCommands(t *testing.T) {
	var tokenCalls, unauthorized atomic.Int32
	tokens := tokenServer(t, &tokenCalls)
	defer tokens.Close()
	var commands []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer stale" {
			unauthorized.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer at2" {
			t.Errorf("auth header %q", r.Header.Get("Authorization"))
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/enterprises/p/devices":
			_, _ = io.WriteString(w, devicesJSON)
		case r.Method == http.MethodPost && r.URL.Path == "/enterprises/p/devices/AVPHw:executeCommand":
			var req struct {
				Command string            `json:"command"`
				Params  map[string]string `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			commands = append(commands, req.Command)
			switch {
			case strings.HasSuffix(req.Command, "GenerateWebRtcStream"):
				if req.Params["offerSdp"] != "v=0 offer" {
					t.Errorf("offer %q", req.Params["offerSdp"])
				}
				_, _ = io.WriteString(w, `{"results":{"answerSdp":"v=0 answer","expiresAt":"2026-12-10T12:05:00.123Z","mediaSessionId":"m1"}}`)
			case strings.HasSuffix(req.Command, "ExtendWebRtcStream"):
				if req.Params["mediaSessionId"] != "m1" {
					t.Errorf("extend session %q", req.Params["mediaSessionId"])
				}
				_, _ = io.WriteString(w, `{"results":{"expiresAt":"2026-12-10T12:10:00Z","mediaSessionId":"m2"}}`)
			case strings.HasSuffix(req.Command, "StopWebRtcStream"):
				_, _ = io.WriteString(w, `{}`)
			default:
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`)
		}
	}))
	defer api.Close()

	o := &OAuth{ClientID: "cid", ClientSecret: "sec", RefreshToken: "1//rt", TokenURL: tokens.URL}
	o.token, o.expires = "stale", time.Now().Add(time.Hour) // revoked behind our back
	c := &Client{ProjectID: "p", Auth: o, APIURL: api.URL}
	ctx := context.Background()

	devs, err := c.Devices(ctx)
	if err != nil || len(devs) != 3 || unauthorized.Load() != 1 {
		t.Fatalf("devices after 401 retry: %d %v (401s: %d)", len(devs), err, unauthorized.Load())
	}
	s, err := c.GenerateWebRTCStream(ctx, devs[0].Name, "v=0 offer")
	if err != nil || s.AnswerSDP != "v=0 answer" || s.MediaSessionID != "m1" || s.ExpiresAt.IsZero() {
		t.Fatalf("generate: %+v %v", s, err)
	}
	s, err = c.ExtendWebRTCStream(ctx, devs[0].Name, "m1")
	if err != nil || s.MediaSessionID != "m2" || s.ExpiresAt.Minute() != 10 {
		t.Fatalf("extend: %+v %v", s, err)
	}
	if err := c.StopWebRTCStream(ctx, devs[0].Name, "m2"); err != nil {
		t.Fatal(err)
	}
	if len(commands) != 3 {
		t.Fatalf("commands %v", commands)
	}
	_, err = c.GenerateWebRTCStream(ctx, "enterprises/p/devices/nope", "v=0 offer")
	if e, ok := err.(*StatusError); !ok || e.Status != http.StatusNotFound {
		t.Fatalf("unknown device: %v", err)
	}
}

func TestRefusedAndExtendUnsupported(t *testing.T) {
	notAvailable := &StatusError{Status: 400, Body: `{"error":{"code":400,"message":"The camera is not available for streaming.","status":"FAILED_PRECONDITION"}}`}
	limited := &StatusError{Status: 429, Body: `{"error":{"code":429,"message":"Rate limited for the GenerateWebRtcStream command."}}`}
	battery := &StatusError{Status: 400, Body: `{"error":{"code":400,"message":"Command sdm.devices.commands.CameraLiveStream.ExtendWebRtcStream is not supported for battery-powered doorbell.","status":"FAILED_PRECONDITION"}}`}
	other := &StatusError{Status: 400, Body: `{"error":{"code":400,"message":"Invalid offer"}}`}
	wrapped := fmt.Errorf("open live stream: %w", notAvailable)
	for _, c := range []struct {
		err              error
		refused, battery bool
	}{
		{notAvailable, true, false},
		{wrapped, true, false},
		{limited, true, false},
		{battery, false, true},
		{other, false, false},
		{errors.New("network down"), false, false},
	} {
		if got := Refused(c.err); got != c.refused {
			t.Errorf("Refused(%v) = %v", c.err, got)
		}
		if got := ExtendUnsupported(c.err); got != c.battery {
			t.Errorf("ExtendUnsupported(%v) = %v", c.err, got)
		}
	}
}
