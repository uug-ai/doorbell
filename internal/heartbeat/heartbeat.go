// Package heartbeat sends the Kerberos Agent heartbeat for each Nest camera,
// so it shows up in Kerberos Hub like a camera. Heartbeats are sent while the
// agent reaches the camera's events at Google.
package heartbeat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Device is one Nest camera, as Hub sees it.
type Device struct {
	Key  string
	Name string
}

// Sender posts heartbeats to Hub and/or Vault, whichever is configured.
type Sender struct {
	HubURI  string // AGENT_HUB_URI; heartbeats go to <HubURI>/devices/heartbeat
	HubKey  string // AGENT_HUB_KEY (the account's public key)
	HubSite string

	VaultURI       string
	VaultAccessKey string
	VaultSecretKey string
	VaultDirectory string

	Version string
	Started time.Time
	Client  *http.Client
}

// HubConfigured reports whether Hub heartbeats can be sent.
func (s *Sender) HubConfigured() bool { return s.HubURI != "" && s.HubKey != "" }

// VaultConfigured reports whether Vault heartbeats can be sent.
func (s *Sender) VaultConfigured() bool {
	return s.VaultURI != "" && s.VaultAccessKey != "" && s.VaultSecretKey != ""
}

// Send posts one heartbeat for the device.
func (s *Sender) Send(ctx context.Context, d Device) error {
	payload, err := json.Marshal(s.payload(d))
	if err != nil {
		return err
	}
	var errs []error
	if s.HubConfigured() {
		if err := s.post(ctx, strings.TrimRight(s.HubURI, "/")+"/devices/heartbeat", payload); err != nil {
			errs = append(errs, fmt.Errorf("hub: %w", err))
		}
	}
	if s.VaultConfigured() {
		if err := s.post(ctx, strings.TrimRight(s.VaultURI, "/")+"/devices/heartbeat", payload); err != nil {
			errs = append(errs, fmt.Errorf("vault: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (s *Sender) post(ctx context.Context, uri string, payload []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, uri, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// payload mirrors the Kerberos Agent heartbeat (cloud.HandleHeartBeat), with
// the fields that make no sense for a Nest camera (ONVIF, live view) switched off.
func (s *Sender) payload(d Device) map[string]any {
	hostname, _ := os.Hostname()
	macs, ips := interfaces()
	total, free := memory()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	uptime := humanize(time.Since(s.Started))
	return map[string]any{
		"key":                 d.Key,
		"version":             s.Version,
		"hub_encryption":      "false",
		"e2e_encryption":      "false",
		"release":             runtime.Version(),
		"cpuid":               "",
		"clouduser":           s.VaultDirectory,
		"cloudpublickey":      s.HubKey,
		"cameraname":          d.Name,
		"enterprise":          false,
		"hostname":            hostname,
		"architecture":        runtime.GOARCH,
		"totalMemory":         strconv.FormatUint(total, 10),
		"usedMemory":          strconv.FormatUint(total-free, 10),
		"freeMemory":          strconv.FormatUint(free, 10),
		"processMemory":       strconv.FormatUint(ms.Sys, 10),
		"mac_list":            macs,
		"ip_list":             ips,
		"board":               "",
		"disk1size":           "0",
		"disk3size":           "0",
		"diskvdasize":         "0",
		"uptime":              uptime,
		"boot_time":           hostUptime(),
		"siteID":              s.HubSite,
		"onvif":               "false",
		"onvif_zoom":          "false",
		"onvif_pantilt":       "false",
		"onvif_presets":       "false",
		"onvif_presets_list":  []any{},
		"onvif_events_list":   []any{},
		"cameraConnected":     "true", // only sent while Google answers
		"hasBackChannel":      "false",
		"continuousRecording": "false", // "true" makes Hub show a permanent recording badge on the live view
		"livePreviewHttp":     false,
		"numberoffiles":       "0",
		"timestamp":           time.Now().Unix(),
		"cameratype":          "Doorbell",
		"docker":              runningInContainer(),
		"kios":                false,
		"raspberrypi":         false,
	}
}

func interfaces() (macs, ips []string) {
	macs, ips = []string{}, []string{}
	list, err := net.Interfaces()
	if err != nil {
		return macs, ips
	}
	for _, iface := range list {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		if mac := iface.HardwareAddr.String(); mac != "" {
			macs = append(macs, mac)
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				ips = append(ips, ipnet.IP.String())
			}
		}
	}
	return macs, ips
}

// memory reads total and available memory in bytes from /proc/meminfo.
func memory() (total, free uint64) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			free = kb * 1024
		}
	}
	if free > total {
		free = total
	}
	return total, free
}

func hostUptime() string {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return ""
	}
	seconds, err := strconv.ParseFloat(strings.Fields(string(data) + " 0")[0], 64)
	if err != nil {
		return ""
	}
	return humanize(time.Duration(seconds) * time.Second)
}

func runningInContainer() bool {
	_, err := os.Stat("/.dockerenv")
	return err == nil || os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// humanize formats a duration the way the agent shows uptime: "3 hours".
func humanize(d time.Duration) string {
	unit := func(n int64, name string) string {
		if n == 1 {
			return "1 " + name
		}
		return strconv.FormatInt(n, 10) + " " + name + "s"
	}
	switch {
	case d < time.Minute:
		return unit(int64(d/time.Second), "second")
	case d < time.Hour:
		return unit(int64(d/time.Minute), "minute")
	case d < 24*time.Hour:
		return unit(int64(d/time.Hour), "hour")
	default:
		return unit(int64(d/(24*time.Hour)), "day")
	}
}
