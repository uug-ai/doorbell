package liveview

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/uug-ai/doorbell/internal/agent"
	"github.com/uug-ai/doorbell/internal/hubmqtt"
	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/record"
	"github.com/uug-ai/doorbell/internal/upload"
)

// RecordingConfig sets up the live view's record button, which works like
// the Kerberos Agent's manual recording: Hub's viewer publishes `record`
// (start, a keep-alive every 15 s, stop) and the agent answers `recording`
// (true/false) so the viewer shows the REC badge. The camera's Google stream
// is recorded to a fragmented MP4 and delivered like an event clip.
type RecordingConfig struct {
	// Dir is where recordings are written; empty turns recording off.
	Dir string
	// Deliver uploads a finished recording (or keeps it on disk).
	Deliver func(ctx context.Context, cam agent.Camera, f record.File) error
	// HeartbeatTimeout stops a recording when the viewer that started it
	// stopped sending keep-alives (closed the page, went idle). It only
	// applies once a keep-alive arrived, like the Kerberos Agent.
	HeartbeatTimeout time.Duration
	// MaxDuration caps one recording.
	MaxDuration time.Duration
	// StartTimeout stops a recording that got no picture from the camera.
	StartTimeout time.Duration
}

func (c RecordingConfig) withDefaults() RecordingConfig {
	if c.HeartbeatTimeout <= 0 {
		c.HeartbeatTimeout = 45 * time.Second
	}
	if c.MaxDuration <= 0 {
		c.MaxDuration = 5 * time.Minute
	}
	if c.StartTimeout <= 0 {
		c.StartTimeout = 45 * time.Second
	}
	return c
}

// recordSource is what a recording needs from a camera's relay.
type recordSource interface {
	StartRecording(live.VideoSink) error
	StopRecording(live.VideoSink)
}

type manualRecording struct {
	cam     agent.Camera
	log     *slog.Logger
	started time.Time
	done    chan struct{}

	// Guarded by Service.mu.
	rec           *record.Recorder // nil while starting
	source        recordSource
	lastHeartbeat time.Time
	heartbeatSeen bool
}

// deliveryBackoff is the wait before each retry of a failed upload.
var deliveryBackoff = []time.Duration{10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute}

func (s *Service) handleRecord(cam agent.Camera, cmd hubmqtt.RecordCommand, log *slog.Logger) {
	if s.Recording.Dir == "" || s.Recording.Deliver == nil {
		log.Debug("ignoring record request: recording is off")
		return
	}
	now := time.Now()
	s.mu.Lock()
	m := s.recordings[cam.Key]
	switch {
	case cmd.Recording && cmd.Heartbeat:
		// A keep-alive only extends a running recording: one that arrives
		// after an auto-stop must not start a new one.
		if m != nil {
			m.lastHeartbeat, m.heartbeatSeen = now, true
		}
		s.mu.Unlock()
		if m == nil {
			// The viewer still shows REC (it missed the stop): correct it.
			s.publishRecording(cam.Key, false)
		}
	case cmd.Recording:
		if m != nil {
			m.lastHeartbeat = now
			running := m.rec != nil
			s.mu.Unlock()
			if running {
				s.publishRecording(cam.Key, true) // another viewer: show it the badge
			}
			return
		}
		if s.closing {
			s.mu.Unlock()
			return
		}
		m = &manualRecording{cam: cam, log: log, started: now, lastHeartbeat: now, done: make(chan struct{})}
		if s.recordings == nil {
			s.recordings = map[string]*manualRecording{}
		}
		s.recordings[cam.Key] = m
		s.mu.Unlock()
		log.Info("recording requested from the live view")
		go s.startRecording(m)
	default:
		s.mu.Unlock()
		if m == nil {
			s.publishRecording(cam.Key, false)
			return
		}
		s.stopRecording(m, "stopped from the live view")
	}
}

// startRecording opens the camera's stream for the recording.
func (s *Service) startRecording(m *manualRecording) {
	cfg := s.Recording.withDefaults()
	fail := func(err error) {
		m.log.Warn("could not start recording", "error", err)
		s.mu.Lock()
		if s.recordings[m.cam.Key] == m {
			delete(s.recordings, m.cam.Key)
			close(m.done)
		}
		s.mu.Unlock()
		s.publishRecording(m.cam.Key, false)
	}
	source, err := s.recordSourceFor(m.cam)
	if err != nil {
		fail(err)
		return
	}
	path := filepath.Join(cfg.Dir, recordingName(m.started, m.cam.Key))
	rec, err := record.New(path, m.log)
	if err != nil {
		fail(err)
		return
	}
	if err := source.StartRecording(rec); err != nil {
		_, _ = rec.Close()
		fail(err)
		return
	}
	s.mu.Lock()
	if s.recordings[m.cam.Key] != m {
		// Stopped while starting.
		s.mu.Unlock()
		source.StopRecording(rec)
		_, _ = rec.Close()
		return
	}
	m.rec, m.source = rec, source
	s.mu.Unlock()
	s.publishRecording(m.cam.Key, true)
	go s.watchRecording(m, cfg)
}

func (s *Service) recordSourceFor(cam agent.Camera) (recordSource, error) {
	if s.recordSource != nil {
		return s.recordSource(cam)
	}
	return s.relay(cam)
}

// watchRecording stops the recording at its limits.
func (s *Service) watchRecording(m *manualRecording, cfg RecordingConfig) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-m.done:
			return
		case <-tick.C:
		}
		now := time.Now()
		s.mu.Lock()
		last, seen, rec := m.lastHeartbeat, m.heartbeatSeen, m.rec
		s.mu.Unlock()
		var reason string
		switch {
		case now.Sub(m.started) >= cfg.MaxDuration:
			reason = fmt.Sprintf("reached the maximum length (%s)", cfg.MaxDuration)
		case seen && now.Sub(last) >= cfg.HeartbeatTimeout:
			reason = "the viewer left (no keep-alive)"
		case !rec.HasKeyframe() && now.Sub(m.started) >= cfg.StartTimeout:
			reason = "no picture from the camera"
		}
		if reason != "" {
			s.stopRecording(m, reason)
			return
		}
	}
}

// stopRecording ends m, tells the viewers, and delivers the file in the
// background.
func (s *Service) stopRecording(m *manualRecording, reason string) {
	s.mu.Lock()
	if s.recordings[m.cam.Key] != m {
		s.mu.Unlock()
		return
	}
	delete(s.recordings, m.cam.Key)
	close(m.done)
	rec, source := m.rec, m.source
	s.mu.Unlock()
	m.log.Info("recording stopped", "reason", reason, "after", time.Since(m.started).Round(time.Second))
	s.publishRecording(m.cam.Key, false)
	if rec == nil {
		return // still starting: startRecording cleans up
	}
	s.deliveries.Add(1)
	go func() {
		defer s.deliveries.Done()
		s.finishRecording(context.Background(), m, rec, source)
	}()
}

// finishRecording writes the MP4 and delivers it, retrying a failed upload.
func (s *Service) finishRecording(ctx context.Context, m *manualRecording, rec *record.Recorder, source recordSource) {
	source.StopRecording(rec)
	f, err := rec.Close()
	if errors.Is(err, record.ErrEmpty) {
		m.log.Warn("nothing recorded: no picture from the camera")
		return
	}
	if err != nil {
		m.log.Warn("could not write the recording", "error", err)
		return
	}
	// Name it after its first frame, like the agent's recordings.
	if named := filepath.Join(filepath.Dir(f.Path), recordingName(f.Start, m.cam.Key)); named != f.Path {
		if err := os.Rename(f.Path, named); err == nil {
			f.Path = named
		}
	}
	log := m.log.With("file", filepath.Base(f.Path), "duration", f.Duration.Round(100*time.Millisecond))
	log.Info("recording written")
	for attempt := 0; ; attempt++ {
		err := s.Recording.Deliver(ctx, m.cam, f)
		if err == nil {
			return
		}
		if attempt >= len(deliveryBackoff) || ctx.Err() != nil {
			log.Warn("could not deliver the recording, kept on disk", "path", f.Path, "error", err)
			return
		}
		wait := deliveryBackoff[attempt]
		var throttled *upload.ThrottledError
		if errors.As(err, &throttled) && throttled.RetryAfter > wait {
			wait = min(throttled.RetryAfter, 10*time.Minute)
		}
		log.Warn("could not deliver the recording, retrying", "error", err, "in", wait)
		select {
		case <-ctx.Done():
			log.Warn("could not deliver the recording, kept on disk", "path", f.Path, "error", ctx.Err())
			return
		case <-time.After(wait):
		}
	}
}

// closeRecordings finishes the running recordings on shutdown: the files
// are written and given a short while to upload; what is not delivered
// stays on disk.
func (s *Service) closeRecordings() {
	type stopped struct {
		m      *manualRecording
		rec    *record.Recorder
		source recordSource
	}
	s.mu.Lock()
	s.closing = true
	var running []stopped
	for _, m := range s.recordings {
		close(m.done)
		running = append(running, stopped{m, m.rec, m.source})
	}
	s.recordings = nil
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, r := range running {
		s.publishRecording(r.m.cam.Key, false)
		if r.rec == nil {
			continue // still starting: startRecording cleans up
		}
		r.m.log.Info("recording stopped", "reason", "agent shutting down")
		s.deliveries.Add(1)
		go func() {
			defer s.deliveries.Done()
			s.finishRecording(ctx, r.m, r.rec, r.source)
		}()
	}
	waited := make(chan struct{})
	go func() {
		s.deliveries.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-ctx.Done():
	}
}

func (s *Service) publishRecording(deviceKey string, recording bool) {
	err := s.publish(deviceKey, "recording", map[string]any{"timestamp": time.Now().Unix(), "recording": recording})
	if err != nil {
		s.Log.Debug("could not publish recording state", "device_key", deviceKey, "error", err)
	}
}

// recordingName names a recording like the agent's: <unix ms>-<device key>.mp4.
func recordingName(start time.Time, deviceKey string) string {
	return fmt.Sprintf("%d-%s.mp4", start.UnixMilli(), deviceKey)
}
