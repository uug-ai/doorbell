// Package liveview serves Hub's live view for the doorbell agent's cameras:
// it takes viewers' WebRTC offers from Hub over MQTT (the Kerberos Agent's
// request-hd-stream protocol), and passes each camera's Google stream on to
// them through a live.Relay. The live view's record button records that
// stream (see record.go).
package liveview

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/uug-ai/doorbell/internal/agent"
	"github.com/uug-ai/doorbell/internal/hubmqtt"
	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/sdm"
)

// Publisher sends a message to Hub; *hubmqtt.Client implements it.
type Publisher interface {
	Publish(deviceID, action string, value map[string]any) error
}

// DeviceLister lists the SDM devices; *sdm.Client implements it.
type DeviceLister interface {
	Devices(ctx context.Context) ([]sdm.Device, error)
}

// Service routes Hub requests to one relay per camera.
type Service struct {
	Streamer  live.Streamer
	Devices   DeviceLister
	Cameras   func() []agent.Camera
	Relay     live.RelayConfig
	Log       *slog.Logger
	Recording RecordingConfig

	mu        sync.Mutex
	publisher Publisher
	relays    map[string]*live.Relay
	sdmCache  []sdm.Device
	sdmRead   time.Time

	recordings   map[string]*manualRecording // by device key
	closing      bool
	deliveries   sync.WaitGroup
	recordSource func(agent.Camera) (recordSource, error) // tests; default: the camera's relay
}

// SetPublisher sets where answers and candidates go.
func (s *Service) SetPublisher(p Publisher) {
	s.mu.Lock()
	s.publisher = p
	s.mu.Unlock()
}

// SendAnswer implements live.Signaler.
func (s *Service) SendAnswer(deviceKey, sessionID, sdpBase64 string) error {
	return s.publish(deviceKey, "receive-hd-answer", map[string]any{"sdp": sdpBase64, "session_id": sessionID})
}

// SendCandidate implements live.Signaler.
func (s *Service) SendCandidate(deviceKey, sessionID, candidate string) error {
	return s.publish(deviceKey, "receive-hd-candidates", map[string]any{"candidate": candidate, "session_id": sessionID})
}

func (s *Service) publish(deviceKey, action string, value map[string]any) error {
	s.mu.Lock()
	p := s.publisher
	s.mu.Unlock()
	if p == nil {
		return fmt.Errorf("not connected to Hub")
	}
	return p.Publish(deviceKey, action, value)
}

// Handle takes a message from Hub (hubmqtt.Handler). Messages for devices
// that are not this agent's cameras are ignored.
func (s *Service) Handle(deviceID string, p hubmqtt.Payload) {
	switch p.Action {
	case "request-hd-stream", "receive-hd-candidates", "record":
	default:
		return
	}
	cam, ok := s.camera(deviceID)
	if !ok {
		return
	}
	log := s.Log.With("camera", cam.Label, "device_key", cam.Key)
	switch p.Action {
	case "record":
		var cmd hubmqtt.RecordCommand
		if err := hubmqtt.Into(p.Value, &cmd); err != nil {
			log.Debug("ignoring malformed record request", "error", err)
			return
		}
		s.handleRecord(cam, cmd, log)
	case "request-hd-stream":
		var req hubmqtt.RequestHDStream
		if err := hubmqtt.Into(p.Value, &req); err != nil || req.SessionID == "" {
			log.Debug("ignoring malformed live view request", "error", err)
			return
		}
		go func() {
			relay, err := s.relay(cam)
			if err != nil {
				log.Warn("live view unavailable", "error", err)
				return
			}
			if err := relay.HandleOffer(req.SessionID, req.SessionDescription); err != nil {
				if errors.Is(err, live.ErrBackingOff) {
					// The viewer asks again every few seconds: answered
					// without waking the camera, logged once per refusal.
					log.Debug("live view request declined", "session", req.SessionID, "error", err)
					return
				}
				log.Warn("could not answer live view request", "session", req.SessionID, "error", err)
			}
		}()
	case "receive-hd-candidates":
		var c hubmqtt.HDCandidate
		if err := hubmqtt.Into(p.Value, &c); err != nil || c.SessionID == "" {
			return
		}
		s.mu.Lock()
		relay := s.relays[cam.Key]
		s.mu.Unlock()
		if relay != nil {
			relay.AddCandidate(c.SessionID, c.Candidate)
		}
	}
}

func (s *Service) camera(key string) (agent.Camera, bool) {
	for _, c := range s.Cameras() {
		if c.Key == key {
			return c, true
		}
	}
	return agent.Camera{}, false
}

// relay returns the camera's relay, creating it on first use.
func (s *Service) relay(cam agent.Camera) (*live.Relay, error) {
	s.mu.Lock()
	if r, ok := s.relays[cam.Key]; ok {
		s.mu.Unlock()
		return r, nil
	}
	s.mu.Unlock()

	device, err := s.sdmDevice(cam)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.relays[cam.Key]; ok {
		return r, nil
	}
	if s.closing {
		// Close already stopped the relays (a recording was still starting).
		return nil, errors.New("live view closed")
	}
	r, err := live.NewRelay(cam.Key, device.Name, s.Streamer, s, s.Relay, s.Log)
	if err != nil {
		return nil, err
	}
	if s.relays == nil {
		s.relays = map[string]*live.Relay{}
	}
	s.relays[cam.Key] = r
	s.Log.Info("live view ready", "camera", cam.Label, "device_key", cam.Key)
	return r, nil
}

// sdmDevice finds the SDM device of a camera: SDM and the home graph use
// different IDs, so cameras are matched by name, or paired when there is
// only one of each.
func (s *Service) sdmDevice(cam agent.Camera) (sdm.Device, error) {
	devices, err := s.sdmDevices()
	if err != nil {
		return sdm.Device{}, fmt.Errorf("list SDM devices: %w", err)
	}
	var webrtc []sdm.Device
	for _, d := range devices {
		if d.SupportsWebRTC() {
			webrtc = append(webrtc, d)
		}
	}
	for _, d := range webrtc {
		if strings.EqualFold(strings.TrimSpace(d.Label), strings.TrimSpace(cam.Label)) {
			return d, nil
		}
	}
	if len(webrtc) == 1 && len(s.Cameras()) == 1 {
		return webrtc[0], nil
	}
	return sdm.Device{}, fmt.Errorf("no SDM camera named %q streams WebRTC (check the cameras shared in doorbell sdm-login)", cam.Label)
}

func (s *Service) sdmDevices() ([]sdm.Device, error) {
	s.mu.Lock()
	if s.sdmCache != nil && time.Since(s.sdmRead) < 10*time.Minute {
		d := s.sdmCache
		s.mu.Unlock()
		return d, nil
	}
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	devices, err := s.Devices.Devices(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.sdmCache, s.sdmRead = devices, time.Now()
	s.mu.Unlock()
	return devices, nil
}

// Close finishes the recordings and stops all relays.
func (s *Service) Close() {
	s.closeRecordings()
	s.mu.Lock()
	relays := s.relays
	s.relays = nil
	s.mu.Unlock()
	for _, r := range relays {
		r.Close()
	}
}
