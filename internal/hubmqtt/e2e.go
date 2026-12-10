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
	"errors"
	"fmt"
	"strings"
)

// Keys are the account's end-to-end encryption keys (the Kerberos Agent's
// AGENT_ENCRYPTION_PRIVATE_KEY and AGENT_ENCRYPTION_SYMMETRIC_KEY). With
// them, Hub encrypts each request's payload with the symmetric key and sends
// that key RSA-encrypted for the agent; the agent's answers are encrypted
// with the symmetric key and signed with the private key.
type Keys struct {
	Private   *rsa.PrivateKey
	Symmetric string
}

// ParseKeys reads a PKCS#8 PEM private key ("\n" escapes allowed, as in an
// env file) and the symmetric key.
func ParseKeys(privatePEM, symmetric string) (*Keys, error) {
	if strings.TrimSpace(privatePEM) == "" || symmetric == "" {
		return nil, errors.New("end-to-end encryption needs AGENT_ENCRYPTION_PRIVATE_KEY and AGENT_ENCRYPTION_SYMMETRIC_KEY")
	}
	block, _ := pem.Decode([]byte(normalizePEM(privatePEM)))
	if block == nil {
		return nil, errors.New("AGENT_ENCRYPTION_PRIVATE_KEY: no PEM block")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("AGENT_ENCRYPTION_PRIVATE_KEY: %w", err)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("AGENT_ENCRYPTION_PRIVATE_KEY is not an RSA key")
	}
	return &Keys{Private: rsaKey, Symmetric: symmetric}, nil
}

// normalizePEM undoes the ways env files store a PEM on one line: "\n" or
// "\\n" escapes, a backslash left before real line breaks (VS Code's env
// file loader), surrounding quotes.
func normalizePEM(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.ReplaceAll(s, "\\\n", "\n")
	s = strings.Trim(strings.TrimSpace(s), `"'`)
	s = strings.ReplaceAll(s, `\\n`, "\n")
	s = strings.ReplaceAll(s, `\n`, "\n")
	return strings.TrimRight(s, `\`)
}

// open decrypts an encrypted_value: "<RSA-encrypted symmetric key>:::<AES
// payload>", both base64.
func (k *Keys) open(value string) (Payload, error) {
	wrapped, body, ok := strings.Cut(value, ":::")
	if !ok {
		return Payload{}, errors.New("encrypted value without key part")
	}
	rsaCT, err := base64.StdEncoding.DecodeString(wrapped)
	if err != nil {
		return Payload{}, fmt.Errorf("encrypted key: %w", err)
	}
	sym, err := rsa.DecryptPKCS1v15(nil, k.Private, rsaCT)
	if err != nil {
		return Payload{}, fmt.Errorf("unwrap symmetric key: %w", err)
	}
	if string(sym) != k.Symmetric {
		return Payload{}, errors.New("message was encrypted for other keys")
	}
	ct, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return Payload{}, fmt.Errorf("encrypted payload: %w", err)
	}
	plain, err := aesDecrypt(ct, k.Symmetric)
	if err != nil {
		return Payload{}, fmt.Errorf("decrypt payload: %w", err)
	}
	var p Payload
	if err := json.Unmarshal(plain, &p); err != nil {
		return Payload{}, fmt.Errorf("decrypted payload: %w", err)
	}
	return p, nil
}

// seal encrypts and signs a payload the way the Kerberos Agent does.
func (k *Keys) seal(p Payload) (Payload, error) {
	plain, err := json.Marshal(p)
	if err != nil {
		return Payload{}, err
	}
	ct, err := aesEncrypt(plain, k.Symmetric)
	if err != nil {
		return Payload{}, err
	}
	data := base64.StdEncoding.EncodeToString(ct)
	sum := sha256.Sum256([]byte(data))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.Private, crypto.SHA256, sum[:])
	if err != nil {
		return Payload{}, err
	}
	p.EncryptedValue = data
	p.Signature = base64.StdEncoding.EncodeToString(sig)
	p.Value = map[string]any{}
	return p, nil
}
