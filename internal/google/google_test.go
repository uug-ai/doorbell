package google

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestParseAuthResponse(t *testing.T) {
	got := ParseAuthResponse("SID=abc\nAuth=ya29.token=with=equals\r\nExpiry=1796900000\n\n")
	if got["Auth"] != "ya29.token=with=equals" || got["Expiry"] != "1796900000" || got["SID"] != "abc" {
		t.Fatalf("parsed %v", got)
	}
}

func TestAccessTokenCachesPerScope(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		for key, want := range map[string]string{
			"Email":           "me%2Btag@example.com",
			"EncryptedPasswd": "aas_et/master",
			"app":             homeApp,
			"client_sig":      homeClientSig,
			"androidId":       AndroidID("me+tag@example.com"),
		} {
			if got := r.PostForm.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		if r.Header.Get("User-Agent") != userAgent {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		expiry := time.Now().Add(time.Hour).Unix()
		w.Write([]byte("Auth=token-for-" + r.PostForm.Get("service") + "\nExpiry=" + strconv.FormatInt(expiry, 10) + "\n"))
	}))
	defer srv.Close()

	a := NewAuth("me+tag@example.com", "aas_et/master")
	a.AuthURL, a.Client = srv.URL, srv.Client()
	ctx := context.Background()
	for range 3 {
		tok, err := a.AccessToken(ctx, ScopeNest)
		if err != nil || tok != "token-for-"+ScopeNest {
			t.Fatalf("nest token %q, %v", tok, err)
		}
	}
	if tok, _ := a.AccessToken(ctx, ScopeHome); tok != "token-for-"+ScopeHome {
		t.Fatalf("home token %q", tok)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d sign-in calls, want 2 (one per scope)", n)
	}
	a.Invalidate(ScopeNest)
	if _, err := a.AccessToken(ctx, ScopeNest); err != nil || calls.Load() != 3 {
		t.Fatalf("after invalidate: %v, %d calls", err, calls.Load())
	}
}

func TestAccessTokenRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte("Error=BadAuthentication\n"))
	}))
	defer srv.Close()
	a := NewAuth("me@example.com", "aas_et/revoked")
	a.AuthURL, a.Client = srv.URL, srv.Client()
	_, err := a.AccessToken(context.Background(), ScopeNest)
	var ae *AuthError
	if !errors.As(err, &ae) || ae.Code != "BadAuthentication" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "revoked") {
		t.Fatal("error leaks the master token")
	}
}

func TestAccessTokenNeedsAccount(t *testing.T) {
	if _, err := NewAuth("", "").AccessToken(context.Background(), ScopeNest); err == nil {
		t.Fatal("expected an error without an account")
	}
}

func TestEncryptLogin(t *testing.T) {
	sig, err := encryptLogin("me@example.com", "abcdabcdabcdabcd")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.URLEncoding.DecodeString(sig)
	if err != nil {
		t.Fatal(err)
	}
	// 0x00, 4 byte key hash, 128 byte RSA-1024 ciphertext.
	if len(raw) != 133 || raw[0] != 0 {
		t.Fatalf("signature is %d bytes, first %#x", len(raw), raw[0])
	}
	again, _ := encryptLogin("me@example.com", "abcdabcdabcdabcd")
	if again == sig {
		t.Fatal("OAEP must be randomized")
	}
}

func TestAndroidIDStable(t *testing.T) {
	id := AndroidID("Me@Example.com ")
	if len(id) != 16 || id != AndroidID("me@example.com") || id == AndroidID("other@example.com") {
		t.Fatalf("android id %q", id)
	}
}

func TestParseHomeGraph(t *testing.T) {
	bytesField := func(num protowire.Number, v []byte) []byte {
		b := protowire.AppendTag(nil, num, protowire.BytesType)
		return protowire.AppendBytes(b, v)
	}
	str := func(num protowire.Number, s string) []byte { return bytesField(num, []byte(s)) }
	join := func(parts ...[]byte) []byte {
		var out []byte
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	device := func(id, name, model string, traits ...string) []byte {
		parts := [][]byte{
			bytesField(1, join(str(1, "ignored"), bytesField(2, join(str(1, "project"), str(2, id))))),
			str(4, name),
			str(6, "action.devices.types.DOORBELL"),
			protowire.AppendVarint(protowire.AppendTag(nil, 19, protowire.VarintType), 12345),
			bytesField(17, join(str(1, "Google"), str(2, model))),
		}
		for _, tr := range traits {
			parts = append(parts, str(7, tr))
		}
		return join(parts...)
	}
	home1 := join(str(1, "home-1"), str(2, "Home"),
		bytesField(7, device("AVPHw1", "Front door", "Nest Doorbell (battery)", "action.devices.traits.OnOff", cameraTrait)),
		bytesField(7, device("light-1", "Hall", "Hue bulb", "action.devices.traits.OnOff")))
	home2 := join(str(1, "home-2"), bytesField(7, device("AVPHw2", "Garden", "Nest Cam (outdoor)", cameraTrait)))
	resp := join(protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1), bytesField(2, home1), bytesField(2, home2))

	devices, err := ParseHomeGraph(resp)
	if err != nil {
		t.Fatal(err)
	}
	if len(devices) != 3 {
		t.Fatalf("%d devices: %+v", len(devices), devices)
	}
	d := devices[0]
	if d.ID != "AVPHw1" || d.Name != "Front door" || d.Model != "Nest Doorbell (battery)" || !d.IsNestCamera() {
		t.Fatalf("device 0: %+v", d)
	}
	if devices[1].IsNestCamera() {
		t.Fatal("a light is not a camera")
	}
	if devices[2].ID != "AVPHw2" || !devices[2].IsNestCamera() {
		t.Fatalf("second home's camera: %+v", devices[2])
	}

	if _, err := ParseHomeGraph([]byte{0x12, 0x05, 0x01}); err == nil {
		t.Fatal("expected an error for a truncated message")
	}
}
