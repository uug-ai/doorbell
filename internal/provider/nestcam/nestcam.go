// Package nestcam is the Google Nest provider: cameras from the account's
// home graph, event clips from the Nest camera frontend (signed in with a
// master token), and live view through a Device Access (SDM) project.
package nestcam

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uug-ai/doorbell/internal/google"
	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/nest"
	"github.com/uug-ai/doorbell/internal/provider"
	"github.com/uug-ai/doorbell/internal/sdm"
)

// Name is the provider's name in DOORBELL_PROVIDER.
const Name = "nest"

// DeviceLister lists the SDM devices; *sdm.Client implements it.
type DeviceLister interface {
	Devices(ctx context.Context) ([]sdm.Device, error)
}

// Provider is the Google Nest provider.
type Provider struct {
	Auth *google.Auth
	HTTP *http.Client // HTTP/2 capable, for the home graph and the camera frontend
	Nest *nest.Client
	// SDM serves live view; nil: no live view.
	SDM interface {
		live.Streamer
		DeviceLister
	}

	cameras atomic.Int32 // Nest cameras in the last list

	mu       sync.Mutex
	sdmCache []sdm.Device
	sdmRead  time.Time
}

// New builds the provider for a Google account.
func New(auth *google.Auth, httpClient *http.Client) *Provider {
	return &Provider{
		Auth: auth,
		HTTP: httpClient,
		Nest: &nest.Client{Tokens: nestTokens{auth}, HTTP: httpClient},
	}
}

func (p *Provider) Name() string { return Name }

// Cameras lists the Nest cameras and doorbells of the home graph.
func (p *Provider) Cameras(ctx context.Context) ([]provider.Camera, error) {
	devices, err := p.Auth.HomeGraph(ctx, p.HTTP)
	if err != nil {
		return nil, err
	}
	cams := FromHomeGraph(devices)
	p.cameras.Store(int32(len(cams)))
	return cams, nil
}

// FromHomeGraph picks the Nest cameras from the home graph's devices.
func FromHomeGraph(devices []google.Device) []provider.Camera {
	var out []provider.Camera
	for _, d := range devices {
		if d.IsNestCamera() {
			out = append(out, provider.Camera{ID: d.ID, Name: d.Name, Model: d.Model,
				Battery: strings.Contains(strings.ToLower(d.Model), "battery")})
		}
	}
	return out
}

func (p *Provider) Events(ctx context.Context, id string, start, end time.Time) ([]provider.Event, error) {
	events, err := p.Nest.Events(ctx, id, start, end)
	if err != nil {
		return nil, err
	}
	out := make([]provider.Event, len(events))
	for i, ev := range events {
		out[i] = provider.Event{ID: ev.ID, Start: ev.Start, Duration: ev.Duration, Attrs: ev.Attrs}
	}
	return out, nil
}

func (p *Provider) Download(ctx context.Context, id string, ev provider.Event, end time.Time, dst string) (int64, error) {
	return p.Nest.Download(ctx, id, ev.Start, end, dst)
}

// LiveStream finds the camera's SDM device: SDM and the home graph use
// different IDs, so cameras are matched by name, or paired when there is
// only one of each.
func (p *Provider) LiveStream(ctx context.Context, cam provider.Camera) (live.Opener, error) {
	if p.SDM == nil {
		return nil, errors.New("live view needs a Device Access project (doorbell sdm-login)")
	}
	devices, err := p.sdmDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("list SDM devices: %w", err)
	}
	var webrtc []sdm.Device
	for _, d := range devices {
		if d.SupportsWebRTC() {
			webrtc = append(webrtc, d)
		}
	}
	for _, d := range webrtc {
		if strings.EqualFold(strings.TrimSpace(d.Label), strings.TrimSpace(cam.Name)) {
			return live.SDMOpener{Streamer: p.SDM, Device: d.Name}, nil
		}
	}
	if len(webrtc) == 1 && p.cameras.Load() <= 1 {
		return live.SDMOpener{Streamer: p.SDM, Device: webrtc[0].Name}, nil
	}
	return nil, fmt.Errorf("no SDM camera named %q streams WebRTC (check the cameras shared in doorbell sdm-login)", cam.Name)
}

func (p *Provider) sdmDevices(ctx context.Context) ([]sdm.Device, error) {
	p.mu.Lock()
	if p.sdmCache != nil && time.Since(p.sdmRead) < 10*time.Minute {
		d := p.sdmCache
		p.mu.Unlock()
		return d, nil
	}
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	devices, err := p.SDM.Devices(ctx)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.sdmCache, p.sdmRead = devices, time.Now()
	p.mu.Unlock()
	return devices, nil
}

// nestTokens adapts Auth to nest.TokenSource.
type nestTokens struct{ auth *google.Auth }

func (t nestTokens) NestToken(ctx context.Context) (string, error) {
	return t.auth.AccessToken(ctx, google.ScopeNest)
}

func (t nestTokens) InvalidateNestToken() { t.auth.Invalidate(google.ScopeNest) }
