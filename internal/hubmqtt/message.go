// Package hubmqtt speaks the Kerberos Agent's MQTT protocol with Hub: Hub
// publishes requests for an account's agents on kerberos/agent/<hub key>,
// agents answer on kerberos/hub/<hub key>. Each message names the device it
// is for; payloads can be hidden with the Hub private key.
package hubmqtt

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Message is the envelope on both topics.
type Message struct {
	Mid         string  `json:"mid"`
	DeviceID    string  `json:"device_id"`
	Timestamp   int64   `json:"timestamp"`
	Encrypted   bool    `json:"encrypted"`
	Hidden      bool    `json:"hidden"`
	PublicKey   string  `json:"public_key"`
	Fingerprint string  `json:"fingerprint"`
	Payload     Payload `json:"payload"`
}

// Payload carries the action; Value holds its fields, or HiddenValue the
// whole payload encrypted with the Hub private key.
type Payload struct {
	Version        string         `json:"version"`
	Action         string         `json:"action"`
	DeviceID       string         `json:"device_id"`
	Signature      string         `json:"signature"`
	EncryptedValue string         `json:"encrypted_value"`
	HiddenValue    string         `json:"hidden_value"`
	Value          map[string]any `json:"value"`
}

// ErrEndToEnd is returned for end-to-end encrypted messages when the
// agent has no encryption keys.
var ErrEndToEnd = errors.New("end-to-end encrypted message, but no AGENT_ENCRYPTION_* keys set")

// Decode parses a message from Hub, reveals a hidden payload with the Hub
// private key, and decrypts an end-to-end encrypted one with keys.
func Decode(raw []byte, hubPrivateKey string, keys *Keys) (Message, error) {
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		return Message{}, err
	}
	if m.Hidden && m.Payload.HiddenValue != "" {
		if hubPrivateKey == "" {
			return Message{}, errors.New("hidden message but no Hub private key")
		}
		ct, err := base64.StdEncoding.DecodeString(m.Payload.HiddenValue)
		if err != nil {
			return Message{}, fmt.Errorf("hidden value: %w", err)
		}
		plain, err := aesDecrypt(ct, hubPrivateKey)
		if err != nil {
			return Message{}, fmt.Errorf("reveal hidden message: %w", err)
		}
		var p Payload
		if err := json.Unmarshal(plain, &p); err != nil {
			return Message{}, fmt.Errorf("hidden payload: %w", err)
		}
		m.Payload = p
	}
	if m.Encrypted && m.Payload.EncryptedValue != "" {
		if keys == nil {
			return Message{}, ErrEndToEnd
		}
		p, err := keys.open(m.Payload.EncryptedValue)
		if err != nil {
			return Message{}, err
		}
		m.Payload = p
	}
	return m, nil
}

// Encode wraps an action for Hub: encrypted and signed with keys when set,
// then hidden with the Hub private key when hide is set (the Kerberos
// Agent's default).
func Encode(deviceID, action string, value map[string]any, hubPrivateKey string, hide bool, keys *Keys, now time.Time) ([]byte, error) {
	m := Message{
		Mid:       newID(),
		DeviceID:  deviceID,
		Timestamp: now.Unix(),
		Payload:   Payload{Action: action, DeviceID: deviceID, Value: value},
	}
	if keys != nil {
		p, err := keys.seal(m.Payload)
		if err != nil {
			return nil, fmt.Errorf("encrypt message: %w", err)
		}
		m.Payload = p
		m.Encrypted = true
	}
	if hide && hubPrivateKey != "" {
		plain, err := json.Marshal(m.Payload)
		if err != nil {
			return nil, err
		}
		ct, err := aesEncrypt(plain, hubPrivateKey)
		if err != nil {
			return nil, err
		}
		m.Hidden = true
		m.Payload.HiddenValue = base64.StdEncoding.EncodeToString(ct)
		m.Payload.EncryptedValue = ""
		m.Payload.Signature = ""
		m.Payload.Value = map[string]any{}
	}
	return json.Marshal(m)
}

// Into converts a payload value into a typed struct.
func Into(value map[string]any, dst any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, dst)
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// RequestHDStream is a viewer's WebRTC offer (request-hd-stream).
type RequestHDStream struct {
	Timestamp          int64  `json:"timestamp"`
	SessionID          string `json:"session_id"`
	SessionDescription string `json:"session_description"` // base64 SDP
	Quality            string `json:"quality,omitempty"`
}

// RecordCommand is the value of the live view's record request: start
// (Recording, not Heartbeat), keep alive (Recording and Heartbeat, every
// 15 s while the viewer stays), or stop (not Recording).
type RecordCommand struct {
	Timestamp int64 `json:"timestamp"`
	Recording bool  `json:"recording"`
	Heartbeat bool  `json:"heartbeat"`
}

// HDCandidate is one trickled ICE candidate (receive-hd-candidates).
type HDCandidate struct {
	Timestamp int64  `json:"timestamp"`
	SessionID string `json:"session_id"`
	Candidate string `json:"candidate"`
}
