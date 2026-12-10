// Package upload forwards recordings to Kerberos Vault or Kerberos Hub, with
// the same requests the Kerberos Agent makes: tus resumable uploads first,
// the legacy single POST for servers without tus.
package upload

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Recording is a downloaded clip, named like an agent recording
// (<unix ms>-<device key>.mp4).
type Recording struct {
	Path       string
	FileName   string
	DeviceKey  string
	DeviceName string
	Timestamp  time.Time
	Duration   time.Duration
}

// Uploader sends recordings to one target.
type Uploader interface {
	// Target identifies the destination; it keys the checkpoint.
	Target() string
	Upload(ctx context.Context, rec Recording) error
}

// capture is the X-Kerberos-Storage-Capture value. Vault and Hub only know
// the agent's capture types, so Nest clips travel as IPCamera recordings.
const capture = "IPCamera"

// NewHTTPClient returns the client used for uploads: no overall timeout (large
// files), but bounded dialing and waiting for response headers.
func NewHTTPClient(insecure bool) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	transport.ResponseHeaderTimeout = 5 * time.Minute
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in, like AGENT_TLS_INSECURE
	}
	return &http.Client{Transport: transport, CheckRedirect: sameHostRedirectsOnly}
}

// sameHostRedirectsOnly refuses redirects to another host: our credentials
// travel in custom headers, which net/http would forward.
func sameHostRedirectsOnly(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("refusing redirect to another host (%s)", req.URL.Host)
	}
	return nil
}

func recordingHeaders(h http.Header, rec Recording) {
	h.Set("X-Kerberos-Storage-FileName", rec.FileName)
	h.Set("X-Kerberos-Storage-Timestamp", strconv.FormatInt(rec.Timestamp.UnixMilli(), 10))
	h.Set("X-Kerberos-Storage-Duration", strconv.FormatInt(rec.Duration.Milliseconds(), 10))
	if rec.DeviceName != "" {
		h.Set("X-Kerberos-Storage-DeviceName", rec.DeviceName)
	}
}

func recordingMetadata(rec Recording) map[string]string {
	return map[string]string{
		"filename":    rec.FileName,
		"device":      rec.DeviceKey,
		"capture":     capture,
		"device_name": rec.DeviceName,
		"timestamp":   strconv.FormatInt(rec.Timestamp.UnixMilli(), 10),
		"duration":    strconv.FormatInt(rec.Duration.Milliseconds(), 10),
	}
}

func statePath(dir, fileName, slot string) string {
	return filepath.Join(dir, strings.TrimSuffix(fileName, filepath.Ext(fileName))+"."+slot+".json")
}

// Vault uploads straight to a Kerberos Vault (AGENT_CLOUD=kstorage).
type Vault struct {
	URI       string
	AccessKey string
	SecretKey string
	Directory string
	Provider  string
	CloudKey  string // the Hub public key of the account, sent as CloudKey
	Client    *http.Client
	StateDir  string
}

func (v *Vault) Target() string {
	return "vault " + strings.TrimRight(v.URI, "/") + " " + v.Directory
}

func (v *Vault) headers(rec Recording) func(http.Header, bool) {
	return func(h http.Header, create bool) {
		h.Set("X-Kerberos-Storage-CloudKey", v.CloudKey)
		h.Set("X-Kerberos-Storage-AccessKey", v.AccessKey)
		h.Set("X-Kerberos-Storage-SecretAccessKey", v.SecretKey)
		h.Set("X-Kerberos-Storage-Provider", v.Provider)
		h.Set("X-Kerberos-Storage-Directory", v.Directory)
		h.Set("X-Kerberos-Storage-Device", rec.DeviceKey)
		h.Set("X-Kerberos-Storage-Capture", capture)
		if create {
			recordingHeaders(h, rec)
		}
	}
}

func (v *Vault) Upload(ctx context.Context, rec Recording) error {
	base := strings.TrimRight(v.URI, "/")
	metadata := recordingMetadata(rec)
	metadata["directory"] = v.Directory
	metadata["provider"] = v.Provider
	metadata["cloudkey"] = v.CloudKey
	session := &tusSession{
		client:    v.Client,
		baseURL:   base + tusUploadPath,
		headers:   v.headers(rec),
		statePath: statePath(v.StateDir, rec.FileName, "vault"),
	}
	err := session.upload(ctx, rec.Path, encodeMetadata(metadata))
	if errors.Is(err, errTusUnsupported) {
		return legacyPost(ctx, v.Client, base+"/storage", rec, v.headers(rec))
	}
	return err
}

// Hub uploads through Kerberos Hub (AGENT_CLOUD=kerberoshub), which checks the
// subscription and forwards to the account's Vault.
type Hub struct {
	URI        string
	PublicKey  string
	PrivateKey string
	Region     string
	Client     *http.Client
	StateDir   string
}

func (u *Hub) Target() string { return "hub " + strings.TrimRight(u.URI, "/") }

func (u *Hub) headers(rec Recording) func(http.Header, bool) {
	return func(h http.Header, create bool) {
		h.Set("X-Kerberos-Hub-PublicKey", u.PublicKey)
		h.Set("X-Kerberos-Hub-PrivateKey", u.PrivateKey)
		h.Set("X-Kerberos-Hub-Region", u.Region)
		h.Set("X-Kerberos-Storage-Device", rec.DeviceKey)
		h.Set("X-Kerberos-Storage-Capture", capture)
		if create {
			recordingHeaders(h, rec)
		}
	}
}

func (u *Hub) Upload(ctx context.Context, rec Recording) error {
	base := strings.TrimRight(u.URI, "/")
	session := &tusSession{
		client:          u.Client,
		baseURL:         base + tusUploadPath,
		headers:         u.headers(rec),
		statePath:       statePath(u.StateDir, rec.FileName, "hub"),
		stopOnRateLimit: true,
	}
	err := session.upload(ctx, rec.Path, encodeMetadata(recordingMetadata(rec)))
	if errors.Is(err, errTusUnsupported) {
		return legacyPost(ctx, u.Client, base+"/storage/upload", rec, u.headers(rec))
	}
	return err
}

// legacyPost sends the whole file in one POST, for servers without tus.
func legacyPost(ctx context.Context, client *http.Client, uri string, rec Recording, headers func(http.Header, bool)) error {
	f, err := os.Open(rec.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, f)
	if err != nil {
		return err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "video/mp4")
	headers(req.Header, true)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return responseError("upload", resp)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}
