package ring

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/provider"
)

// Name is the provider's name in DOORBELL_PROVIDER.
const Name = "ring"

// Provider is the Ring provider.
type Provider struct {
	Client *Client
	// SignalURL overrides the live view signalling websocket (tests).
	SignalURL string
}

func (p *Provider) Name() string { return Name }

// Cameras lists the account's Ring doorbells and cameras.
func (p *Provider) Cameras(ctx context.Context) ([]provider.Camera, error) {
	devices, err := p.Client.Devices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]provider.Camera, 0, len(devices))
	for _, d := range devices {
		out = append(out, provider.Camera{
			ID: strconv.FormatInt(d.ID, 10), Name: d.Description, Model: d.Kind, Battery: d.Battery(),
		})
	}
	return out, nil
}

// Events lists the camera's recorded events. Live views (kind on_demand)
// are left out: the agent's own live view would come back as events.
func (p *Provider) Events(ctx context.Context, cameraID string, start, end time.Time) ([]provider.Event, error) {
	id, err := strconv.ParseInt(cameraID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("not a Ring device id: %q", cameraID)
	}
	recs, err := p.Client.History(ctx, id, start, end)
	if err != nil {
		return nil, err
	}
	return Events(recs), nil
}

// Events turns recordings into events, without live views.
func Events(recs []Recording) []provider.Event {
	out := make([]provider.Event, 0, len(recs))
	for _, r := range recs {
		if r.Kind == "on_demand" || r.CreatedAt == 0 {
			continue
		}
		attrs := map[string]string{"kind": r.Kind}
		if r.State != "" {
			attrs["state"] = r.State
		}
		out = append(out, provider.Event{
			ID:       r.DingID,
			Start:    time.UnixMilli(r.CreatedAt).UTC(),
			Duration: time.Duration(r.Duration * float64(time.Second)),
			Attrs:    attrs,
		})
	}
	return out
}

// Download saves the event's recording. Ring serves whole recordings: end
// is ignored.
func (p *Provider) Download(ctx context.Context, cameraID string, ev provider.Event, end time.Time, dst string) (int64, error) {
	if ev.ID == "" {
		return 0, fmt.Errorf("Ring event at %s has no id", ev.Start.Format(time.RFC3339))
	}
	return p.Client.Download(ctx, ev.ID, dst)
}

// LiveStream implements provider.LiveProvider.
func (p *Provider) LiveStream(ctx context.Context, cam provider.Camera) (live.Opener, error) {
	id, err := strconv.ParseInt(cam.ID, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("not a Ring device id: %q", cam.ID)
	}
	return Opener{Client: p.Client, Device: id, Battery: cam.Battery, SignalURL: p.SignalURL}, nil
}
