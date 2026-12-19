package config

import (
	"strings"
	"testing"
	"time"
)

func getenv(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestLoadDefaults(t *testing.T) {
	c, err := Load(getenv(map[string]string{
		"AGENT_KEY": "home", "GOOGLE_EMAIL": "me@example.com", "GOOGLE_MASTER_TOKEN": "aas_et/x",
		"DOORBELL_CAMERAS": "Front door=fd, AVP2 = -",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Cloud != CloudLocal || c.RemoveAfterUpload {
		t.Fatalf("local mode: %+v", c)
	}
	if c.PollInterval != time.Minute || c.Lookback != 3*time.Hour || c.Backlog != 3*time.Hour || c.Settle != 30*time.Second || c.MaxClip != 5*time.Minute {
		t.Fatalf("durations: %+v", c)
	}
	if len(c.Cameras) != 2 || c.Cameras[0] != (Camera{"Front door", "fd"}) || c.Cameras[1] != (Camera{"AVP2", "-"}) {
		t.Fatalf("cameras %+v", c.Cameras)
	}
}

func TestLoadErrors(t *testing.T) {
	_, err := Load(getenv(map[string]string{
		"AGENT_CLOUD": "kstorage", "DOORBELL_CAMERAS": "nokey", "DOORBELL_POLL_INTERVAL": "4h",
	}))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"AGENT_KEY", "GOOGLE_EMAIL", "GOOGLE_MASTER_TOKEN", "DOORBELL_CAMERAS", "AGENT_KERBEROSVAULT_URI", "shorter than DOORBELL_LOOKBACK"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "aas_") {
		t.Fatal("error leaks a token")
	}
}

func TestLoadSDM(t *testing.T) {
	base := map[string]string{"AGENT_KEY": "home", "GOOGLE_EMAIL": "me@example.com", "GOOGLE_MASTER_TOKEN": "aas_et/x"}
	c, err := Load(getenv(base))
	if err != nil || c.SDM.Enabled() {
		t.Fatalf("live view must be off by default: %+v %v", c.SDM, err)
	}
	base["GOOGLE_SDM_PROJECT_ID"] = "p"
	if _, err := Load(getenv(base)); err == nil || !strings.Contains(err.Error(), "GOOGLE_SDM_REFRESH_TOKEN") {
		t.Fatalf("incomplete SDM settings: %v", err)
	}
	base["GOOGLE_SDM_CLIENT_ID"], base["GOOGLE_SDM_CLIENT_SECRET"], base["GOOGLE_SDM_REFRESH_TOKEN"] = "id", "secret", "1//r"
	c, err = Load(getenv(base))
	if err != nil || !c.SDM.Enabled() || c.SDM.RefreshToken != "1//r" {
		t.Fatalf("%+v %v", c.SDM, err)
	}
}

func TestLoadProvider(t *testing.T) {
	c, err := Load(getenv(map[string]string{"AGENT_KEY": "home", "GOOGLE_EMAIL": "me@example.com", "GOOGLE_MASTER_TOKEN": "x"}))
	if err != nil || c.Provider != ProviderNest {
		t.Fatalf("default provider: %q %v", c.Provider, err)
	}

	// Ring needs no Google account, and live view no SDM project.
	c, err = Load(getenv(map[string]string{"AGENT_KEY": "home", "DOORBELL_PROVIDER": "Ring", "RING_REFRESH_TOKEN": "rt",
		"AGENT_MQTT_URI": "wss://mq", "AGENT_HUB_KEY": "k"}))
	if err != nil || c.Provider != ProviderRing || c.Ring.RefreshToken != "rt" {
		t.Fatalf("ring: %+v %v", c, err)
	}
	if missing := c.LiveViewMissing(); len(missing) != 0 {
		t.Fatalf("ring live view missing %v", missing)
	}

	_, err = Load(getenv(map[string]string{"AGENT_KEY": "home", "DOORBELL_PROVIDER": "ring"}))
	if err == nil || !strings.Contains(err.Error(), "RING_REFRESH_TOKEN") || strings.Contains(err.Error(), "GOOGLE_EMAIL") {
		t.Fatalf("ring without token: %v", err)
	}
	_, err = Load(getenv(map[string]string{"AGENT_KEY": "home", "DOORBELL_PROVIDER": "arlo"}))
	if err == nil || !strings.Contains(err.Error(), "DOORBELL_PROVIDER") {
		t.Fatalf("unknown provider: %v", err)
	}
}
