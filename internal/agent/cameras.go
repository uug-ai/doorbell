package agent

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/uug-ai/doorbell/internal/config"
	"github.com/uug-ai/doorbell/internal/provider"
)

// Camera is a camera or doorbell of the provider and the Hub device its
// clips go to.
type Camera struct {
	ID      string // the provider's device ID
	Label   string // name in the vendor's app
	Model   string
	Battery bool
	Key     string // Hub device key; empty: skipped
	Name    string // Hub device name
}

// Provider returns the provider's view of the camera.
func (c Camera) Provider() provider.Camera {
	return provider.Camera{ID: c.ID, Name: c.Label, Model: c.Model, Battery: c.Battery}
}

// skipKey in DOORBELL_CAMERAS leaves a camera out.
const skipKey = "-"

// Cameras names the Hub devices of the provider's cameras: DOORBELL_CAMERAS
// maps a camera by name or ID; otherwise the only camera is AGENT_KEY, and
// with several each is AGENT_KEY-<camera name>.
func Cameras(cams []provider.Camera, cfg config.Config) []Camera {
	out := make([]Camera, 0, len(cams))
	for _, d := range cams {
		c := Camera{ID: d.ID, Label: d.Name, Model: d.Model, Battery: d.Battery, Name: d.Name}
		if c.Name == "" {
			c.Name = d.Model
		}
		mapped := false
		for _, m := range cfg.Cameras {
			if m.Match == d.ID || strings.EqualFold(m.Match, d.Name) {
				c.Key, mapped = m.Key, true
				break
			}
		}
		switch {
		case mapped && c.Key == skipKey:
			c.Key = ""
		case mapped:
			// A key chosen in DOORBELL_CAMERAS is also the name Hub shows.
			c.Name = c.Key
		case len(cams) == 1:
			c.Key = cfg.DeviceKey
			if cfg.DeviceName != "" {
				c.Name = cfg.DeviceName
			}
		default:
			suffix := slug(d.Name)
			if suffix == "" {
				suffix = strings.ToLower(lastN(d.ID, 6))
			}
			c.Key = cfg.DeviceKey + "-" + suffix
		}
		out = append(out, c)
	}
	return out
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	return strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

func lastN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// RecordingName names a clip like an agent recording: <unix ms>-<device key>.mp4.
// It also keys the checkpoint.
func RecordingName(ev provider.Event, deviceKey string) string {
	return fmt.Sprintf("%d-%s.mp4", ev.Start.UnixMilli(), deviceKey)
}

// Filter selects the events to forward.
type Filter struct {
	Now    time.Time
	Since  time.Time     // skip events that started before this; zero: no limit
	Settle time.Duration // forward once the event ended this long ago
	Done   func(recordingName string) bool
	Key    string
}

// Pending returns the finished events not forwarded yet, oldest first.
func Pending(events []provider.Event, f Filter) []provider.Event {
	var out []provider.Event
	for _, ev := range events {
		switch {
		case !f.Since.IsZero() && ev.Start.Before(f.Since):
		case ev.End().After(f.Now.Add(-f.Settle)):
		case f.Done != nil && f.Done(RecordingName(ev, f.Key)):
		default:
			out = append(out, ev)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Start.Before(out[j].Start) })
	return out
}
