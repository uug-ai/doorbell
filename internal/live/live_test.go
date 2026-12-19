package live

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/uug-ai/doorbell/internal/sdm"
)

func TestOfferShape(t *testing.T) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sdp, err := Offer(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, line := range strings.Split(sdp, "\n") {
		if strings.HasPrefix(line, "m=") {
			kinds = append(kinds, strings.Fields(strings.TrimPrefix(line, "m="))[0])
		}
	}
	if strings.Join(kinds, ",") != "audio,video,application" {
		t.Fatalf("Google needs audio, video, data channel in that order; got %v", kinds)
	}
	if !strings.Contains(sdp, "a=recvonly") || !strings.Contains(sdp, "H264") || !strings.Contains(sdp, "opus") {
		t.Fatalf("offer must receive H264 video and Opus audio:\n%s", sdp)
	}
	if !strings.Contains(sdp, "a=candidate:") {
		t.Fatalf("offer must carry its ICE candidates (no trickle ICE):\n%s", sdp)
	}
}

// camera answers like Google: a Pion peer that sends an H.264 track.
type camera struct {
	mu      sync.Mutex
	pc      *webrtc.PeerConnection
	track   *webrtc.TrackLocalStaticSample
	calls   []string
	expires time.Duration
	// refuse, when set, is Google's answer to GenerateWebRtcStream;
	// extendErr its answer to ExtendWebRtcStream.
	refuse    error
	extendErr error
}

func (c *camera) generates() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return strings.Count(strings.Join(c.calls, ","), "generate")
}

func (c *camera) GenerateWebRTCStream(ctx context.Context, device, offer string) (sdm.Stream, error) {
	c.mu.Lock()
	c.calls = append(c.calls, "generate")
	refuse := c.refuse
	c.mu.Unlock()
	if refuse != nil {
		return sdm.Stream{}, refuse
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return sdm.Stream{}, err
	}
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "nest")
	if err != nil {
		return sdm.Stream{}, err
	}
	if _, err := pc.AddTrack(track); err != nil {
		return sdm.Stream{}, err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		return sdm.Stream{}, err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return sdm.Stream{}, err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return sdm.Stream{}, err
	}
	<-gathered
	c.mu.Lock()
	c.pc, c.track = pc, track
	c.mu.Unlock()
	return sdm.Stream{AnswerSDP: pc.LocalDescription().SDP, MediaSessionID: "m1", ExpiresAt: time.Now().Add(c.expires)}, nil
}

func (c *camera) videoTrack() *webrtc.TrackLocalStaticSample {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.track
}

func (c *camera) ExtendWebRTCStream(ctx context.Context, device, id string) (sdm.Stream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, "extend "+id)
	if c.extendErr != nil {
		return sdm.Stream{}, c.extendErr
	}
	return sdm.Stream{MediaSessionID: "m2", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (c *camera) StopWebRTCStream(ctx context.Context, device, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, "stop "+id)
	if c.pc != nil {
		_ = c.pc.Close()
	}
	return nil
}

func TestOpenReceivesVideoExtendsAndStops(t *testing.T) {
	// The stream "expires" 30.2 s from now, so keepAlive extends it after
	// ~200 ms.
	cam := &camera{expires: 30*time.Second + 200*time.Millisecond}
	got := make(chan string, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	s, err := Open(ctx, cam, "enterprises/p/devices/d", func(tr Track) {
		if _, _, err := tr.Track.ReadRTP(); err == nil {
			select {
			case got <- tr.Kind + " " + tr.Codec:
			default:
			}
		}
	}, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	// Send keyframe-sized samples until the receiver sees one.
	go func() {
		nal := []byte{0, 0, 0, 1, 0x65, 0x88, 0x84, 0x00}
		for ctx.Err() == nil {
			_ = cam.videoTrack().WriteSample(mediaSample(nal))
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case kind := <-got:
		if kind != "video video/H264" {
			t.Fatalf("track %q", kind)
		}
	case <-ctx.Done():
		t.Fatal("no video received")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		cam.mu.Lock()
		n := len(cam.calls)
		cam.mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.Close()
	s.Close() // idempotent
	cam.mu.Lock()
	defer cam.mu.Unlock()
	if strings.Join(cam.calls, ",") != "generate,extend m1,stop m2" {
		t.Fatalf("calls %v", cam.calls)
	}
}

func TestSessionWithoutExtendEndsAtLimit(t *testing.T) {
	cam := &camera{expires: 300 * time.Millisecond}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := OpenWith(ctx, cam, "enterprises/p/devices/d", nil, log, Options{NoExtend: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	select {
	case err := <-s.Failed():
		if !errors.Is(err, ErrStreamLimit) {
			t.Fatalf("err %v, want ErrStreamLimit", err)
		}
	case <-ctx.Done():
		t.Fatal("stream did not end at its expiry")
	}
	cam.mu.Lock()
	defer cam.mu.Unlock()
	if strings.Contains(strings.Join(cam.calls, ","), "extend") {
		t.Fatalf("battery stream extended: %v", cam.calls)
	}
}

func TestSessionLearnsItCannotExtend(t *testing.T) {
	cam := &camera{
		expires:   30*time.Second + 200*time.Millisecond,
		extendErr: &sdm.StatusError{Status: 400, Body: `{"error":{"code":400,"message":"Command sdm.devices.commands.CameraLiveStream.ExtendWebRtcStream is not supported for battery-powered doorbell.","status":"FAILED_PRECONDITION"}}`},
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	s, err := Open(ctx, cam, "enterprises/p/devices/d", nil, log)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	deadline := time.Now().Add(5 * time.Second)
	for !s.NoExtend() {
		if time.Now().After(deadline) {
			t.Fatal("did not learn the stream cannot be extended")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The refused extend is not a failure: the stream runs to its expiry.
	select {
	case err := <-s.Failed():
		t.Fatalf("stream failed early: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
}
