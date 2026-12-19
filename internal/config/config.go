// Package config reads the doorbell agent settings from the environment. Hub
// and Vault settings use the Kerberos Agent's AGENT_* names, so an agent
// configuration can be reused; DOORBELL_PROVIDER picks the camera vendor,
// whose account is set with GOOGLE_* (Nest) or RING_* (Ring), and the
// agent's behaviour is set with DOORBELL_*.
package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Camera providers (DOORBELL_PROVIDER).
const (
	ProviderNest = "nest"
	ProviderRing = "ring"
)

// Ring is the Ring account (an unofficial API, the one the Ring app uses).
type Ring struct {
	// RefreshToken comes from doorbell ring-login. Ring replaces it on every
	// use; the agent keeps the newest one in its data directory.
	RefreshToken string
}

// Cloud targets.
const (
	CloudLocal = "local" // keep clips on disk, upload nothing
	CloudVault = "vault"
	CloudHub   = "hub"
)

type Hub struct {
	URI        string
	PublicKey  string
	PrivateKey string
	Region     string
	Site       string
}

type Vault struct {
	URI       string
	AccessKey string
	SecretKey string
	Directory string
	Provider  string
}

// SDM is the Device Access project used for live view (Google's official
// Smart Device Management API). Optional: without it there is no live view.
type SDM struct {
	ProjectID    string
	ClientID     string
	ClientSecret string
	RefreshToken string
}

// MQTT is the Hub broker used for live view signaling, with the WebRTC
// relay settings (the Kerberos Agent's AGENT_MQTT_*, AGENT_STUN_URI,
// AGENT_TURN_*, AGENT_FORCE_TURN, AGENT_HUB_ENCRYPTION).
type MQTT struct {
	URI           string
	Username      string
	Password      string
	STUNURI       string
	TURNURI       string
	TURNUsername  string
	TURNPassword  string
	ForceTURN     bool
	HubEncryption bool
	// End-to-end encryption with the account's own keys (AGENT_ENCRYPTION*).
	Encryption             bool
	EncryptionPrivateKey   string
	EncryptionSymmetricKey string
}

// Enabled tells whether live view is configured.
func (s SDM) Enabled() bool { return s.ProjectID != "" }

// Camera maps a camera (by name or the provider's device ID) to a Hub device.
type Camera struct {
	Match string // camera name (case-insensitive) or device ID
	Key   string // Hub device key
}

type Config struct {
	// DeviceKey is the Hub device of the only camera, or the prefix of the
	// keys of cameras DOORBELL_CAMERAS does not map.
	DeviceKey  string
	DeviceName string
	Cameras    []Camera

	// Provider is the camera vendor: ProviderNest (default) or ProviderRing.
	Provider string
	Ring     Ring

	GoogleEmail       string
	GoogleMasterToken string

	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	// Lookback is how far back each poll lists events. Without a Nest
	// subscription Google keeps 3 hours of event history; Ring keeps clips
	// only with a Ring Protect plan.
	Lookback time.Duration
	// Backlog: on first use of a target, skip events that started earlier
	// than this; 0 forwards everything in the lookback window.
	Backlog time.Duration
	// Settle: an event is forwarded once it ended this long ago (a running
	// event keeps growing).
	Settle time.Duration
	// MaxClip caps the length of one clip.
	MaxClip time.Duration
	// HomeGraphRefresh is how often the camera list is read again.
	HomeGraphRefresh time.Duration

	DataDir           string
	RemoveAfterUpload bool
	TLSInsecure       bool

	Cloud string // CloudLocal, CloudVault or CloudHub
	Hub   Hub
	Vault Vault
	SDM   SDM
	MQTT  MQTT

	LogFormat string // text or json
	LogLevel  string
}

// Load reads the configuration through getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	env := func(key, fallback string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return fallback
	}

	c := Config{
		DeviceKey:         env("AGENT_KEY", ""),
		DeviceName:        env("AGENT_NAME", ""),
		Provider:          strings.ToLower(env("DOORBELL_PROVIDER", ProviderNest)),
		Ring:              Ring{RefreshToken: env("RING_REFRESH_TOKEN", "")},
		GoogleEmail:       env("GOOGLE_EMAIL", ""),
		GoogleMasterToken: env("GOOGLE_MASTER_TOKEN", ""),
		DataDir:           env("DOORBELL_DATA_DIR", "data"),
		Hub: Hub{
			URI:        env("AGENT_HUB_URI", ""),
			PublicKey:  env("AGENT_HUB_KEY", ""),
			PrivateKey: env("AGENT_HUB_PRIVATE_KEY", ""),
			Region:     env("AGENT_HUB_REGION", ""),
			Site:       env("AGENT_HUB_SITE", ""),
		},
		Vault: Vault{
			URI:       env("AGENT_KERBEROSVAULT_URI", ""),
			AccessKey: env("AGENT_KERBEROSVAULT_ACCESS_KEY", ""),
			SecretKey: env("AGENT_KERBEROSVAULT_SECRET_KEY", ""),
			Directory: env("AGENT_KERBEROSVAULT_DIRECTORY", ""),
			Provider:  env("AGENT_KERBEROSVAULT_PROVIDER", ""),
		},
		SDM: SDM{
			ProjectID:    env("GOOGLE_SDM_PROJECT_ID", ""),
			ClientID:     env("GOOGLE_SDM_CLIENT_ID", ""),
			ClientSecret: env("GOOGLE_SDM_CLIENT_SECRET", ""),
			RefreshToken: env("GOOGLE_SDM_REFRESH_TOKEN", ""),
		},
		MQTT: MQTT{
			URI:           env("AGENT_MQTT_URI", ""),
			Username:      env("AGENT_MQTT_USERNAME", ""),
			Password:      env("AGENT_MQTT_PASSWORD", ""),
			STUNURI:       env("AGENT_STUN_URI", ""),
			TURNURI:       env("AGENT_TURN_URI", ""),
			TURNUsername:  env("AGENT_TURN_USERNAME", ""),
			TURNPassword:  env("AGENT_TURN_PASSWORD", ""),
			ForceTURN:     env("AGENT_FORCE_TURN", "false") == "true",
			HubEncryption: env("AGENT_HUB_ENCRYPTION", "true") != "false",

			Encryption:             env("AGENT_ENCRYPTION", "false") == "true",
			EncryptionPrivateKey:   env("AGENT_ENCRYPTION_PRIVATE_KEY", ""),
			EncryptionSymmetricKey: env("AGENT_ENCRYPTION_SYMMETRIC_KEY", ""),
		},
		LogFormat: env("LOG_FORMAT", "text"),
		LogLevel:  env("LOG_LEVEL", "info"),
	}

	var errs []error
	if c.DeviceKey == "" {
		errs = append(errs, errors.New("AGENT_KEY is required"))
	}
	switch c.Provider {
	case ProviderNest:
		if c.GoogleEmail == "" {
			errs = append(errs, errors.New("GOOGLE_EMAIL is required (the Google account of the Nest cameras)"))
		}
		if c.GoogleMasterToken == "" {
			errs = append(errs, errors.New("GOOGLE_MASTER_TOKEN is required (get one with: doorbell login)"))
		}
	case ProviderRing:
		if c.Ring.RefreshToken == "" {
			errs = append(errs, errors.New("RING_REFRESH_TOKEN is required with DOORBELL_PROVIDER=ring (get one with: doorbell ring-login)"))
		}
	default:
		errs = append(errs, fmt.Errorf("DOORBELL_PROVIDER: unsupported value %q (nest or ring)", c.Provider))
	}

	if c.Provider == ProviderNest && c.SDM.Enabled() {
		for _, kv := range [][2]string{
			{"GOOGLE_SDM_CLIENT_ID", c.SDM.ClientID},
			{"GOOGLE_SDM_CLIENT_SECRET", c.SDM.ClientSecret},
			{"GOOGLE_SDM_REFRESH_TOKEN", c.SDM.RefreshToken},
		} {
			if kv[1] == "" {
				errs = append(errs, fmt.Errorf("%s is required with GOOGLE_SDM_PROJECT_ID (live view; get the token with: doorbell sdm-login)", kv[0]))
			}
		}
	}

	if c.MQTT.Encryption && (c.MQTT.EncryptionPrivateKey == "" || c.MQTT.EncryptionSymmetricKey == "") {
		errs = append(errs, errors.New("AGENT_ENCRYPTION=true needs AGENT_ENCRYPTION_PRIVATE_KEY and AGENT_ENCRYPTION_SYMMETRIC_KEY"))
	}

	for _, entry := range splitList(env("DOORBELL_CAMERAS", "")) {
		match, key, ok := strings.Cut(entry, "=")
		match, key = strings.TrimSpace(match), strings.TrimSpace(key)
		if !ok || match == "" || key == "" {
			errs = append(errs, fmt.Errorf("DOORBELL_CAMERAS: %q is not <camera name or id>=<hub device key>", entry))
			continue
		}
		c.Cameras = append(c.Cameras, Camera{Match: match, Key: key})
	}

	durations := []struct {
		name     string
		fallback string
		dst      *time.Duration
		positive bool
	}{
		{"DOORBELL_POLL_INTERVAL", "1m", &c.PollInterval, true},
		{"DOORBELL_HEARTBEAT_INTERVAL", "10s", &c.HeartbeatInterval, true},
		{"DOORBELL_LOOKBACK", "3h", &c.Lookback, true},
		{"DOORBELL_BACKLOG", "3h", &c.Backlog, false},
		{"DOORBELL_SETTLE", "30s", &c.Settle, false},
		{"DOORBELL_MAX_CLIP", "5m", &c.MaxClip, true},
		{"DOORBELL_HOMEGRAPH_REFRESH", "1h", &c.HomeGraphRefresh, true},
	}
	for _, d := range durations {
		v, err := parseDuration(env(d.name, d.fallback))
		if err != nil || (d.positive && v <= 0) {
			errs = append(errs, fmt.Errorf("%s: invalid duration %q", d.name, env(d.name, d.fallback)))
			continue
		}
		*d.dst = v
	}
	if c.PollInterval > 0 && c.Lookback > 0 && c.PollInterval >= c.Lookback {
		errs = append(errs, errors.New("DOORBELL_POLL_INTERVAL must be shorter than DOORBELL_LOOKBACK"))
	}

	c.RemoveAfterUpload = env("AGENT_REMOVE_AFTER_UPLOAD", "true") != "false"
	c.TLSInsecure = env("AGENT_TLS_INSECURE", "false") == "true"

	switch strings.ToLower(env("AGENT_CLOUD", "")) {
	case "", "none", "local":
		c.Cloud = CloudLocal
	case "kstorage", "kerberosvault", "vault":
		c.Cloud = CloudVault
		for _, kv := range [][2]string{
			{"AGENT_KERBEROSVAULT_URI", c.Vault.URI},
			{"AGENT_KERBEROSVAULT_ACCESS_KEY", c.Vault.AccessKey},
			{"AGENT_KERBEROSVAULT_SECRET_KEY", c.Vault.SecretKey},
			{"AGENT_KERBEROSVAULT_DIRECTORY", c.Vault.Directory},
		} {
			if kv[1] == "" {
				errs = append(errs, fmt.Errorf("%s is required for AGENT_CLOUD=kstorage", kv[0]))
			}
		}
	case "kerberoshub", "s3", "hub":
		c.Cloud = CloudHub
		for _, kv := range [][2]string{
			{"AGENT_HUB_URI", c.Hub.URI},
			{"AGENT_HUB_KEY", c.Hub.PublicKey},
			{"AGENT_HUB_PRIVATE_KEY", c.Hub.PrivateKey},
			{"AGENT_HUB_REGION", c.Hub.Region},
		} {
			if kv[1] == "" {
				errs = append(errs, fmt.Errorf("%s is required for AGENT_CLOUD=kerberoshub", kv[0]))
			}
		}
	default:
		errs = append(errs, fmt.Errorf("AGENT_CLOUD: unsupported value %q (kstorage, kerberoshub or empty for local only)", getenv("AGENT_CLOUD")))
	}
	if c.Cloud == CloudLocal {
		// Clips are the only copy: never delete them.
		c.RemoveAfterUpload = false
	}

	return c, errors.Join(errs...)
}

// LiveViewMissing lists what live view still needs; empty when it can run.
func (c Config) LiveViewMissing() []string {
	var missing []string
	if c.Provider == ProviderNest && !c.SDM.Enabled() {
		missing = append(missing, "GOOGLE_SDM_* (doorbell sdm-login)")
	}
	if c.MQTT.URI == "" {
		missing = append(missing, "AGENT_MQTT_URI")
	}
	if c.Hub.PublicKey == "" {
		missing = append(missing, "AGENT_HUB_KEY")
	}
	return missing
}

func splitList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// parseDuration accepts Go durations plus a day suffix ("7d"); "0" is zero.
func parseDuration(v string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(v, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid duration %q", v)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid duration %q", v)
	}
	return d, nil
}
