// Package agent runs the doorbell agent: it reads the Nest cameras of a
// Google account, lists their recorded events, and forwards each finished
// event's clip to Vault or Hub, the way the Kerberos Agent uploads its own
// recordings.
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/uug-ai/doorbell/internal/checkpoint"
	"github.com/uug-ai/doorbell/internal/config"
	"github.com/uug-ai/doorbell/internal/google"
	"github.com/uug-ai/doorbell/internal/heartbeat"
	"github.com/uug-ai/doorbell/internal/mp4"
	"github.com/uug-ai/doorbell/internal/nest"
	"github.com/uug-ai/doorbell/internal/upload"
)

// Source is the Google side: the camera list and the cameras' events and clips.
type Source interface {
	Devices(ctx context.Context) ([]google.Device, error)
	Events(ctx context.Context, deviceID string, start, end time.Time) ([]nest.Event, error)
	Download(ctx context.Context, deviceID string, start, end time.Time, dst string) (int64, error)
}

// GoogleSource is the Source for a real Google account.
type GoogleSource struct {
	Auth *google.Auth
	HTTP *http.Client // HTTP/2 capable, for the home graph and the camera frontend
	Nest *nest.Client
}

func (g *GoogleSource) Devices(ctx context.Context) ([]google.Device, error) {
	return g.Auth.HomeGraph(ctx, g.HTTP)
}

func (g *GoogleSource) Events(ctx context.Context, id string, start, end time.Time) ([]nest.Event, error) {
	return g.Nest.Events(ctx, id, start, end)
}

func (g *GoogleSource) Download(ctx context.Context, id string, start, end time.Time, dst string) (int64, error) {
	return g.Nest.Download(ctx, id, start, end, dst)
}

// NestTokens adapts Auth to nest.TokenSource.
type NestTokens struct{ Auth *google.Auth }

func (t NestTokens) NestToken(ctx context.Context) (string, error) {
	return t.Auth.AccessToken(ctx, google.ScopeNest)
}

func (t NestTokens) InvalidateNestToken() { t.Auth.Invalidate(google.ScopeNest) }

// Agent forwards the event clips of the account's Nest cameras.
type Agent struct {
	cfg        config.Config
	source     Source
	uploader   upload.Uploader // nil: keep clips on disk only
	store      *checkpoint.Store
	heartbeats *heartbeat.Sender
	log        *slog.Logger
	now        func() time.Time

	cameras   atomic.Pointer[[]Camera]
	camerasAt time.Time
	online    atomic.Bool

	pauseUntil             time.Time
	checkUnsupportedLogged bool
}

// New builds an agent; uploader may be nil for local-only mode.
func New(cfg config.Config, source Source, uploader upload.Uploader, store *checkpoint.Store, heartbeats *heartbeat.Sender, log *slog.Logger) *Agent {
	return &Agent{cfg: cfg, source: source, uploader: uploader, store: store, heartbeats: heartbeats, log: log, now: time.Now}
}

// Run blocks until ctx is cancelled.
// Cameras returns the cameras of the last successful camera list read.
func (a *Agent) Cameras() []Camera {
	if p := a.cameras.Load(); p != nil {
		return *p
	}
	return nil
}

func (a *Agent) Run(ctx context.Context) error {
	go a.heartbeatLoop(ctx)
	for {
		if err := a.Poll(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("poll failed, retrying next round", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(a.cfg.PollInterval):
		}
	}
}

// LoadCameras reads the camera list again when it is older than the refresh
// interval. A failed refresh keeps the previous list.
func (a *Agent) LoadCameras(ctx context.Context) ([]Camera, error) {
	if cams := a.cameras.Load(); cams != nil && a.now().Sub(a.camerasAt) < a.cfg.HomeGraphRefresh {
		return *cams, nil
	}
	devices, err := a.source.Devices(ctx)
	if err != nil {
		if cams := a.cameras.Load(); cams != nil {
			a.log.Warn("could not refresh the camera list, keeping the previous one", "error", err)
			return *cams, nil
		}
		return nil, fmt.Errorf("read the cameras of the Google account: %w", err)
	}
	cams := Cameras(devices, a.cfg)
	previous := a.cameras.Load()
	a.cameras.Store(&cams)
	a.camerasAt = a.now()
	if previous == nil || !sameCameras(*previous, cams) {
		for _, c := range cams {
			if c.Key == "" {
				a.log.Info("camera skipped (DOORBELL_CAMERAS)", "camera", c.Label, "model", c.Model, "id", c.ID)
				continue
			}
			a.log.Info("camera", "camera", c.Label, "model", c.Model, "device_key", c.Key, "id", c.ID)
		}
		if len(cams) == 0 {
			a.log.Warn("the Google account has no Nest cameras or doorbells", "devices", len(devices))
		}
	}
	return cams, nil
}

func sameCameras(a, b []Camera) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Poll forwards the finished events of every camera once.
func (a *Agent) Poll(ctx context.Context) error {
	cams, err := a.LoadCameras(ctx)
	if err != nil {
		a.setOnline(false, err)
		return err
	}
	now := a.now()
	a.prune(now)

	if wait := time.Until(a.pauseUntil); wait > 0 {
		a.log.Debug("uploads paused by Hub", "remaining", wait.Round(time.Second))
		return nil
	}

	var errs []error
	reached := false
	for _, cam := range cams {
		if cam.Key == "" {
			continue
		}
		events, err := a.source.Events(ctx, cam.ID, now.Add(-a.cfg.Lookback), now)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: list events: %w", cam.Label, err))
			continue
		}
		reached = true
		pending := Pending(events, Filter{Now: now, Since: a.store.Since(), Settle: a.cfg.Settle, Done: a.store.Done, Key: cam.Key})
		pending = a.skipExisting(ctx, cam, pending)
		if len(pending) == 0 {
			a.log.Debug("no new events", "camera", cam.Label, "events", len(events))
			continue
		}
		a.log.Info("forwarding new events", "camera", cam.Label, "pending", len(pending), "events", len(events))
		if err := a.forward(ctx, cam, pending); err != nil {
			var throttled *upload.ThrottledError
			if errors.As(err, &throttled) {
				a.pauseUntil = time.Now().Add(throttled.RetryAfter)
				a.log.Warn("Hub upload limit reached, pausing uploads", "retry_after", throttled.RetryAfter)
				return nil
			}
			errs = append(errs, fmt.Errorf("%s: %w", cam.Label, err))
		}
	}
	if reached {
		a.setOnline(true, nil)
	} else if len(errs) > 0 {
		a.setOnline(false, errors.Join(errs...))
	}
	return errors.Join(errs...)
}

// prune forgets events that fell out of the lookback window: they are not
// listed again.
func (a *Agent) prune(now time.Time) {
	cutoff := now.Add(-a.cfg.Lookback - time.Hour).UnixMilli()
	removed, err := a.store.Prune(func(name string) bool {
		ms, _, ok := strings.Cut(name, "-")
		if !ok {
			return false
		}
		t, err := strconv.ParseInt(ms, 10, 64)
		return err == nil && t >= cutoff
	})
	if err != nil {
		a.log.Warn("could not save checkpoint", "error", err)
	} else if removed > 0 {
		a.log.Debug("forgot events older than the lookback window", "count", removed)
	}
}

func (a *Agent) setOnline(online bool, reason error) {
	if a.online.Swap(online) == online {
		return
	}
	if online {
		a.log.Info("Google reachable, sending heartbeats")
	} else {
		a.log.Warn("Google not reachable, heartbeats stopped", "reason", reason)
	}
}

func (a *Agent) devices() []heartbeat.Device {
	cams := a.cameras.Load()
	if cams == nil {
		return nil
	}
	var out []heartbeat.Device
	for _, c := range *cams {
		if c.Key != "" {
			out = append(out, heartbeat.Device{Key: c.Key, Name: c.Name})
		}
	}
	return out
}

func (a *Agent) heartbeatLoop(ctx context.Context) {
	if !a.heartbeats.HubConfigured() && !a.heartbeats.VaultConfigured() {
		a.log.Info("heartbeats disabled: no Hub (AGENT_HUB_URI + AGENT_HUB_KEY) or Vault configured")
		return
	}
	ticker := time.NewTicker(a.cfg.HeartbeatInterval)
	defer ticker.Stop()
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if !a.online.Load() {
			continue
		}
		var errs []error
		for _, d := range a.devices() {
			if err := a.heartbeats.Send(ctx, d); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", d.Key, err))
			}
		}
		if err := errors.Join(errs...); err != nil {
			if !failing {
				a.log.Warn("heartbeat failed", "error", err)
			}
			failing = true
		} else if failing {
			a.log.Info("heartbeats delivered again")
			failing = false
		}
	}
}

// skipExisting drops the events the target already has (forwarded by another
// agent on the same account, or before the checkpoint was lost).
func (a *Agent) skipExisting(ctx context.Context, cam Camera, pending []nest.Event) []nest.Event {
	checker, ok := a.uploader.(upload.Checker)
	if !ok || len(pending) == 0 {
		return pending
	}
	names := make([]string, len(pending))
	for i, ev := range pending {
		names[i] = RecordingName(ev, cam.Key)
	}
	existing, err := checker.Existing(ctx, names)
	if err != nil {
		if errors.Is(err, upload.ErrCheckUnsupported) {
			if !a.checkUnsupportedLogged {
				a.log.Info("the target cannot check for existing recordings (Vault without /storage/exists); relying on the local checkpoint")
				a.checkUnsupportedLogged = true
			}
		} else if ctx.Err() == nil {
			a.log.Warn("could not check the target for existing recordings, forwarding as usual", "error", err)
		}
		return pending
	}
	have := make(map[string]bool, len(existing))
	for _, n := range existing {
		have[n] = true
	}
	kept := pending[:0:0]
	for i, ev := range pending {
		if have[names[i]] {
			if err := a.store.MarkDone(names[i], time.Now()); err == nil {
				continue
			}
		}
		kept = append(kept, ev)
	}
	if skipped := len(pending) - len(kept); skipped > 0 {
		a.log.Info("skipped events already in the target", "camera", cam.Label, "count", skipped)
	}
	return kept
}

// stageError tells which step of forwarding a clip failed.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

// forward downloads, remuxes and uploads the events one by one, oldest first.
// A failed download skips to the next event (retried next round); a failed
// upload stops the round, as it would fail for every clip alike.
func (a *Agent) forward(ctx context.Context, cam Camera, pending []nest.Event) error {
	dir := filepath.Join(a.cfg.DataDir, "recordings")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	var errs []error
	for i, ev := range pending {
		name := RecordingName(ev, cam.Key)
		log := a.log.With("camera", cam.Label, "file", name, "start", ev.Start.Format(time.RFC3339), "n", fmt.Sprintf("%d/%d", i+1, len(pending)))
		local := filepath.Join(dir, name)
		duration, err := a.prepare(ctx, cam, ev, local, log)
		if err == nil {
			err = a.deliver(ctx, cam, ev.Start, name, local, duration, log)
		}
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var throttled *upload.ThrottledError
		var se *stageError
		if errors.As(err, &throttled) || (errors.As(err, &se) && se.stage == "upload") {
			return err
		}
		log.Warn("could not forward event, retrying next round", "error", err)
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return fmt.Errorf("%d of %d events not forwarded", len(errs), len(pending))
	}
	return nil
}

// prepare downloads the event's clip and remuxes it into a fragmented,
// video-only MP4, the format Vault and the Hub player expect. A clip already
// prepared by an interrupted run is reused.
func (a *Agent) prepare(ctx context.Context, cam Camera, ev nest.Event, local string, log *slog.Logger) (time.Duration, error) {
	if fragmented, err := mp4.IsFragmented(local); err == nil && fragmented {
		if d, err := mp4.FileDuration(local); err == nil && d > 0 {
			return d, nil
		}
		return ev.Duration, nil
	}
	raw := local + ".raw"
	end := ev.End()
	if a.cfg.MaxClip > 0 && ev.Duration > a.cfg.MaxClip {
		end = ev.Start.Add(a.cfg.MaxClip)
		log.Info("event longer than DOORBELL_MAX_CLIP, clip cut", "event_duration", ev.Duration, "max", a.cfg.MaxClip)
	}
	started := time.Now()
	size, err := a.source.Download(ctx, cam.ID, ev.Start, end, raw)
	if err != nil {
		return 0, &stageError{"download", err}
	}
	log.Debug("downloaded", "mb", fmt.Sprintf("%.1f", float64(size)/1e6), "took", time.Since(started).Round(time.Millisecond))

	result, err := mp4.Fragment(raw, local)
	if err != nil {
		_ = os.Remove(raw)
		return 0, &stageError{"fragment", fmt.Errorf("could not remux the clip, removed to download again: %w", err)}
	}
	if err := os.Remove(raw); err != nil {
		log.Warn("could not remove the downloaded original", "error", err)
	}
	if result.Duration <= 0 {
		result.Duration = end.Sub(ev.Start)
	}
	return result.Duration, nil
}

// DeliverRecording uploads a recording made from the live view's record
// button (or keeps it on disk without a target), like an event clip. It is
// named <unix ms>-<device key>.mp4 too.
func (a *Agent) DeliverRecording(ctx context.Context, cam Camera, local string, start time.Time, duration time.Duration) error {
	name := filepath.Base(local)
	log := a.log.With("camera", cam.Label, "file", name, "source", "live view")
	return a.deliver(ctx, cam, start, name, local, duration, log)
}

// deliver uploads a prepared clip (or keeps it on disk without a target) and
// checkpoints it.
func (a *Agent) deliver(ctx context.Context, cam Camera, start time.Time, name, local string, duration time.Duration, log *slog.Logger) error {
	if a.uploader == nil {
		if err := a.store.MarkDone(name, time.Now()); err != nil {
			return &stageError{"checkpoint", err}
		}
		log.Info("kept on disk (no upload target)", "path", local, "duration", duration)
		return nil
	}
	started := time.Now()
	err := a.uploader.Upload(ctx, upload.Recording{
		Path:       local,
		FileName:   name,
		DeviceKey:  cam.Key,
		DeviceName: cam.Name,
		Timestamp:  start,
		Duration:   duration,
	})
	if err != nil {
		return &stageError{"upload", err}
	}
	if err := a.store.MarkDone(name, time.Now()); err != nil {
		return &stageError{"checkpoint", err}
	}
	log.Info("uploaded", "target", a.uploader.Target(), "took", time.Since(started).Round(time.Millisecond), "duration", duration)
	if a.cfg.RemoveAfterUpload {
		if err := os.Remove(local); err != nil {
			log.Warn("could not remove uploaded clip", "error", err)
		}
	}
	return nil
}
