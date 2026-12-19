// Package provider is the seam between the doorbell agent and a camera
// vendor's cloud. The agent forwards event clips and serves Hub's live view
// for any Provider; DOORBELL_PROVIDER picks which one runs (Google Nest by
// default, or Ring). A vendor plugs in by implementing Provider, and
// LiveProvider when it can stream live video.
package provider

import (
	"context"
	"time"

	"github.com/uug-ai/doorbell/internal/live"
)

// Camera is a camera or doorbell of the vendor account.
type Camera struct {
	ID    string // the vendor's device id
	Name  string // the name the vendor's app shows
	Model string
	// Battery is a battery-powered camera: its live stream is kept short so
	// it can sleep again.
	Battery bool
}

// Event is one recorded camera event (motion, ring, ...).
type Event struct {
	// ID is the vendor's id of the event, when it has one.
	ID       string
	Start    time.Time
	Duration time.Duration
	// Attrs holds what else the vendor tells about the event (kind, ...),
	// for `doorbell list`.
	Attrs map[string]string
}

// End is when the event stopped (or the last moment recorded so far).
func (e Event) End() time.Time { return e.Start.Add(e.Duration) }

// Provider is a camera vendor's cloud: its cameras, their recorded events
// and the events' clips.
type Provider interface {
	// Name is the provider's short name, as in DOORBELL_PROVIDER.
	Name() string
	// Cameras lists the account's cameras the provider can serve.
	Cameras(ctx context.Context) ([]Camera, error)
	// Events lists the camera's events that started between start and end.
	Events(ctx context.Context, cameraID string, start, end time.Time) ([]Event, error)
	// Download saves the event's clip as an MP4 at dst and returns its size.
	// end may be earlier than ev.End() to cut a long clip; a provider that
	// cannot cut returns the whole clip.
	Download(ctx context.Context, cameraID string, ev Event, end time.Time, dst string) (int64, error)
}

// LiveProvider is a Provider that can stream a camera's live video over
// WebRTC, for Hub's live view and its record button.
type LiveProvider interface {
	Provider
	// LiveStream returns what opens the camera's stream. It fails when the
	// camera cannot stream live.
	LiveStream(ctx context.Context, cam Camera) (live.Opener, error)
}
