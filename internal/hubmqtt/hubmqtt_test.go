package hubmqtt

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

// OpenSSL (and CryptoJS, which Hub uses) output for
// `openssl enc -aes-256-cbc -md md5 -pass pass:hub-private -S 0102030405060708`.
const opensslBody = "DczjzCDsudgJqpNytGNQmCsyDzff+8JILrsy3MLCSdM="

func TestDecryptMatchesOpenSSL(t *testing.T) {
	body, _ := base64.StdEncoding.DecodeString(opensslBody)
	ct := append(append([]byte("Salted__"), 1, 2, 3, 4, 5, 6, 7, 8), body...)
	plain, err := aesDecrypt(ct, "hub-private")
	if err != nil || string(plain) != `{"action":"request-hd-stream"}` {
		t.Fatalf("%q %v", plain, err)
	}
	if _, err := aesDecrypt(ct, "wrong key"); err == nil {
		t.Fatal("wrong key must fail")
	}
}

func TestEncodeDecodeHidden(t *testing.T) {
	raw, err := Encode("front-door", "receive-hd-answer", map[string]any{"sdp": "djA=", "session_id": "s1"}, "hub-private", true, nil, time.Unix(1796904000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "djA=") || !strings.Contains(string(raw), `"hidden":true`) {
		t.Fatalf("payload must be hidden: %s", raw)
	}
	m, err := Decode(raw, "hub-private", nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.DeviceID != "front-door" || m.Timestamp != 1796904000 || m.Mid == "" ||
		m.Payload.Action != "receive-hd-answer" || m.Payload.Value["session_id"] != "s1" {
		t.Fatalf("%+v", m)
	}
	if _, err := Decode(raw, "other", nil); err == nil {
		t.Fatal("wrong Hub private key must fail")
	}

	plain, _ := Encode("front-door", "receive-hd-candidates", map[string]any{"candidate": "c"}, "hub-private", false, nil, time.Now())
	var env Message
	_ = json.Unmarshal(plain, &env)
	if env.Hidden || env.Payload.Value["candidate"] != "c" {
		t.Fatalf("not hidden: %s", plain)
	}
}

func TestDecodeFromHub(t *testing.T) {
	// What the Hub viewer publishes: a plain request with the offer.
	raw := `{"mid":"m","device_id":"front-door","timestamp":1796904000,"hidden":false,"encrypted":false,
	 "payload":{"action":"request-hd-stream","device_id":"front-door",
	  "value":{"timestamp":1796904000,"session_id":"s1","session_description":"dj0w","quality":"auto"}}}`
	m, err := Decode([]byte(raw), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var req RequestHDStream
	if err := Into(m.Payload.Value, &req); err != nil || req.SessionID != "s1" || req.SessionDescription != "dj0w" {
		t.Fatalf("%+v %v", req, err)
	}
	e2e := `{"mid":"m","device_id":"d","timestamp":1,"encrypted":true,"payload":{"encrypted_value":"x:::y"}}`
	if _, err := Decode([]byte(e2e), "", nil); err != ErrEndToEnd {
		t.Fatalf("end-to-end: %v", err)
	}
}

func TestParseBrokers(t *testing.T) {
	for in, want := range map[string]string{
		"tcp://mqtt.kerberos.io:1883":          "tcp://mqtt.kerberos.io:1883",
		"ssl://a:8883, wss://b:443/mqtt":       "ssl://a:8883|wss://b:443/mqtt",
		"failover:(ssl://a:8883,ssl://b:8883)": "ssl://a:8883|ssl://b:8883",
		"wss://b:443/mqtt?x=1,2":               "wss://b:443/mqtt?x=1,2",
		"":                                     "",
	} {
		if got := strings.Join(ParseBrokers(in), "|"); got != want {
			t.Errorf("ParseBrokers(%q) = %q, want %q", in, got, want)
		}
	}
}

func testKeys(t *testing.T) (*Keys, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	// As an env file stores it: one line with \n escapes.
	pemText := strings.ReplaceAll(string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), "\n", `\n`)
	keys, err := ParseKeys(pemText, "sym-key-1234567")
	if err != nil {
		t.Fatal(err)
	}
	return keys, pemText
}

// hubEncrypted builds a request the way Hub sends it with end-to-end
// encryption on, hidden with the Hub private key on top.
func hubEncrypted(t *testing.T, keys *Keys, p Payload) []byte {
	t.Helper()
	plain, _ := json.Marshal(p)
	body, err := aesEncrypt(plain, keys.Symmetric)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := rsa.EncryptPKCS1v15(rand.Reader, &keys.Private.PublicKey, []byte(keys.Symmetric))
	if err != nil {
		t.Fatal(err)
	}
	inner := Payload{EncryptedValue: base64.StdEncoding.EncodeToString(wrapped) + ":::" + base64.StdEncoding.EncodeToString(body)}
	innerJSON, _ := json.Marshal(inner)
	hidden, _ := aesEncrypt(innerJSON, "hub-private")
	m := Message{Mid: "m", DeviceID: "front-door", Timestamp: 1, Encrypted: true, Hidden: true,
		Payload: Payload{HiddenValue: base64.StdEncoding.EncodeToString(hidden)}}
	raw, _ := json.Marshal(m)
	return raw
}

func TestEndToEnd(t *testing.T) {
	keys, _ := testKeys(t)
	raw := hubEncrypted(t, keys, Payload{Action: "request-hd-stream", DeviceID: "front-door",
		Value: map[string]any{"session_id": "s1", "session_description": "dj0w", "timestamp": 1}})

	if _, err := Decode(raw, "hub-private", nil); err != ErrEndToEnd {
		t.Fatalf("without keys: %v", err)
	}
	m, err := Decode(raw, "hub-private", keys)
	if err != nil {
		t.Fatal(err)
	}
	if m.Payload.Action != "request-hd-stream" || m.Payload.Value["session_id"] != "s1" {
		t.Fatalf("%+v", m.Payload)
	}
	other, _ := testKeys(t)
	if _, err := Decode(raw, "hub-private", other); err == nil {
		t.Fatal("other keys must fail")
	}

	// The answer: encrypted + signed, then hidden.
	out, err := Encode("front-door", "receive-hd-answer", map[string]any{"sdp": "djA=", "session_id": "s1"}, "hub-private", true, keys, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var env Message
	_ = json.Unmarshal(out, &env)
	if !env.Encrypted || !env.Hidden || env.Payload.EncryptedValue != "" || strings.Contains(string(out), "djA=") {
		t.Fatalf("envelope %s", out)
	}
	ct, _ := base64.StdEncoding.DecodeString(env.Payload.HiddenValue)
	innerJSON, err := aesDecrypt(ct, "hub-private")
	if err != nil {
		t.Fatal(err)
	}
	var inner Payload
	_ = json.Unmarshal(innerJSON, &inner)
	sig, _ := base64.StdEncoding.DecodeString(inner.Signature)
	sum := sha256.Sum256([]byte(inner.EncryptedValue))
	if err := rsa.VerifyPKCS1v15(&keys.Private.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
	body, _ := base64.StdEncoding.DecodeString(inner.EncryptedValue)
	plain, err := aesDecrypt(body, keys.Symmetric)
	if err != nil || !strings.Contains(string(plain), `"sdp":"djA="`) {
		t.Fatalf("%s %v", plain, err)
	}

	if _, err := ParseKeys("", "x"); err == nil {
		t.Fatal("missing key")
	}
}

func TestParseKeysEnvForms(t *testing.T) {
	_, oneLine := testKeys(t) // "\n" escapes
	real := strings.ReplaceAll(oneLine, `\n`, "\n")
	forms := map[string]string{
		"escaped":          oneLine,
		"double escaped":   strings.ReplaceAll(oneLine, `\n`, `\\n`),
		"real newlines":    real,
		"VS Code envFile":  strings.ReplaceAll(real, "\n", "\\\n"),
		"quoted":           `"` + oneLine + `"`,
		"windows newlines": strings.ReplaceAll(real, "\n", "\r\n"),
	}
	for name, v := range forms {
		if _, err := ParseKeys(v, "sym"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
