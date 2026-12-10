package hubmqtt

import (
	"encoding/base64"
	"encoding/json"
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
	raw, err := Encode("front-door", "receive-hd-answer", map[string]any{"sdp": "djA=", "session_id": "s1"}, "hub-private", true, time.Unix(1796904000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "djA=") || !strings.Contains(string(raw), `"hidden":true`) {
		t.Fatalf("payload must be hidden: %s", raw)
	}
	m, err := Decode(raw, "hub-private")
	if err != nil {
		t.Fatal(err)
	}
	if m.DeviceID != "front-door" || m.Timestamp != 1796904000 || m.Mid == "" ||
		m.Payload.Action != "receive-hd-answer" || m.Payload.Value["session_id"] != "s1" {
		t.Fatalf("%+v", m)
	}
	if _, err := Decode(raw, "other"); err == nil {
		t.Fatal("wrong Hub private key must fail")
	}

	plain, _ := Encode("front-door", "receive-hd-candidates", map[string]any{"candidate": "c"}, "hub-private", false, time.Now())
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
	m, err := Decode([]byte(raw), "")
	if err != nil {
		t.Fatal(err)
	}
	var req RequestHDStream
	if err := Into(m.Payload.Value, &req); err != nil || req.SessionID != "s1" || req.SessionDescription != "dj0w" {
		t.Fatalf("%+v %v", req, err)
	}
	e2e := `{"mid":"m","device_id":"d","timestamp":1,"encrypted":true,"payload":{"encrypted_value":"x:::y"}}`
	if _, err := Decode([]byte(e2e), ""); err != ErrEndToEnd {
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
