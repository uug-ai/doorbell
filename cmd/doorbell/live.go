package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media/h264writer"

	"github.com/uug-ai/doorbell/internal/agent"
	"github.com/uug-ai/doorbell/internal/config"
	"github.com/uug-ai/doorbell/internal/heartbeat"
	"github.com/uug-ai/doorbell/internal/hubmqtt"
	"github.com/uug-ai/doorbell/internal/live"
	"github.com/uug-ai/doorbell/internal/liveview"
	"github.com/uug-ai/doorbell/internal/provider"
	"github.com/uug-ai/doorbell/internal/record"
	"github.com/uug-ai/doorbell/internal/sdm"
	"github.com/uug-ai/doorbell/internal/upload"
)

// sdmLogin signs the Google account in to a Device Access project once and
// prints the GOOGLE_SDM_* lines for .env.local. The client secret is read
// without echo (or from GOOGLE_SDM_CLIENT_SECRET); only the .env lines go to
// stdout.
func sdmLogin(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sdm-login", flag.ExitOnError)
	redirect := fs.String("redirect-uri", sdm.DefaultRedirectURI, "authorized redirect URI of the OAuth client")
	_ = fs.Parse(args)

	in := bufio.NewReader(os.Stdin)
	ask := func(env, label string, secret bool) (string, error) {
		if v := strings.TrimSpace(os.Getenv(env)); v != "" {
			return v, nil
		}
		return prompt(in, label, secret)
	}
	project, err := ask("GOOGLE_SDM_PROJECT_ID", "Device Access project ID: ", false)
	if err != nil {
		return err
	}
	clientID, err := ask("GOOGLE_SDM_CLIENT_ID", "OAuth client ID: ", false)
	if err != nil {
		return err
	}
	secret, err := ask("GOOGLE_SDM_CLIENT_SECRET", "OAuth client secret: ", true)
	if err != nil {
		return err
	}
	if project == "" || clientID == "" || secret == "" {
		return errors.New("project ID, client ID and client secret are required")
	}

	fmt.Fprintf(os.Stderr, "\n1. Open this link, sign in with the Google account of the cameras, and allow access to them:\n\n   %s\n\n", sdm.AuthURL(project, clientID, *redirect))
	fmt.Fprintf(os.Stderr, "   If Google says it hasn't verified this app, click Advanced and continue: it is your own project.\n")
	fmt.Fprintf(os.Stderr, "2. Google then opens %s (the page itself does not matter).\n   Copy the whole address from the address bar; it contains ?code=...\n\n", *redirect)
	answer, err := prompt(in, "Address (or just the code): ", true)
	if err != nil {
		return err
	}
	code := sdm.CodeFromInput(answer)
	if code == "" {
		return errors.New("that address holds no code: copy it only once the browser shows www.google.com (on Google's \"hasn't verified this app\" page, click Advanced and continue first)")
	}

	oauth := &sdm.OAuth{ClientID: clientID, ClientSecret: secret, HTTP: upload.NewHTTPClient(false)}
	refresh, err := oauth.Exchange(ctx, code, *redirect)
	if err != nil {
		return err
	}
	client := &sdm.Client{ProjectID: project, Auth: oauth, HTTP: oauth.HTTP}
	devices, err := client.Devices(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Signed in, but listing the cameras failed:", err)
	} else {
		fmt.Fprintf(os.Stderr, "Signed in. Cameras this project can see: %d\n", len(devices))
		for _, d := range devices {
			fmt.Fprintf(os.Stderr, "  %s  %s  live=%s\n", d.Label, strings.TrimPrefix(d.Type, "sdm.devices.types."), strings.Join(d.LiveStreamProtocols(), ","))
		}
	}
	fmt.Fprintln(os.Stderr, "Put these in .env.local (the secret and token give access to the cameras: keep them secret):")
	fmt.Printf("GOOGLE_SDM_PROJECT_ID=%s\nGOOGLE_SDM_CLIENT_ID=%s\nGOOGLE_SDM_CLIENT_SECRET=%s\nGOOGLE_SDM_REFRESH_TOKEN=%s\n", project, clientID, secret, refresh)
	return nil
}

func newSDMClient(cfg config.Config) (*sdm.Client, error) {
	if !cfg.SDM.Enabled() {
		return nil, errors.New("live view is not configured: run doorbell sdm-login and add the GOOGLE_SDM_* lines to the environment")
	}
	httpClient := upload.NewHTTPClient(false)
	return &sdm.Client{
		ProjectID: cfg.SDM.ProjectID,
		HTTP:      httpClient,
		Auth: &sdm.OAuth{
			ClientID: cfg.SDM.ClientID, ClientSecret: cfg.SDM.ClientSecret,
			RefreshToken: cfg.SDM.RefreshToken, HTTP: httpClient,
		},
	}, nil
}

// liveTest opens a live stream to one camera, saves its video as raw H.264
// and prints what arrived. It checks the vendor side of live view.
func liveTest(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("live-test", flag.ExitOnError)
	seconds := fs.Int("seconds", 20, "how long to receive")
	_ = fs.Parse(args)
	match := strings.Join(fs.Args(), " ")

	s, err := load()
	if err != nil {
		return err
	}
	cfg, log := s.cfg, s.log
	lp, ok := s.source.(provider.LiveProvider)
	if !ok {
		return fmt.Errorf("the %s provider has no live view", s.source.Name())
	}
	ag := agent.New(cfg, s.source, nil, s.store, &heartbeat.Sender{}, slog.New(slog.DiscardHandler))
	cams, err := ag.LoadCameras(ctx)
	if err != nil {
		return err
	}
	var cam *agent.Camera
	var names []string
	for i, c := range cams {
		names = append(names, fmt.Sprintf("%q", c.Label))
		if cam == nil && (match == "" || strings.EqualFold(c.Label, match) || c.ID == match) {
			cam = &cams[i]
		}
	}
	if cam == nil {
		return fmt.Errorf("no camera matches %q; the account has: %s", match, strings.Join(names, ", "))
	}
	opener, err := lp.LiveStream(ctx, cam.Provider())
	if err != nil {
		return err
	}

	dir := filepath.Join(cfg.DataDir, "live")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.h264", strings.ReplaceAll(strings.ToLower(cam.Label), " ", "-"), time.Now().Unix()))
	writer, err := h264writer.New(path)
	if err != nil {
		return err
	}
	defer writer.Close()

	var videoPackets, videoBytes, audioPackets atomic.Int64
	var firstPacket atomic.Int64
	started := time.Now()
	onTrack := func(t live.Track) {
		log.Info("track", "kind", t.Kind, "codec", t.Codec)
		go func() {
			for {
				pkt, _, err := t.Track.ReadRTP()
				if err != nil {
					return
				}
				firstPacket.CompareAndSwap(0, int64(time.Since(started)))
				if t.Kind == "video" {
					videoPackets.Add(1)
					videoBytes.Add(int64(len(pkt.Payload)))
					if strings.EqualFold(t.Codec, webrtc.MimeTypeH264) {
						_ = writer.WriteRTP(pkt)
					}
				} else {
					audioPackets.Add(1)
				}
			}
		}()
	}

	log.Info("opening live stream", "provider", s.source.Name(), "camera", cam.Label, "id", cam.ID)
	session, err := opener.Open(ctx, onTrack, log, live.Options{NoExtend: cam.Battery})
	if err != nil {
		return err
	}
	defer session.Close()
	connectCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = session.WaitConnected(connectCtx)
	cancel()
	if err != nil {
		return fmt.Errorf("connect to the camera: %w", err)
	}
	log.Info("connected", "after", time.Since(started).Round(time.Millisecond))

	select {
	case <-ctx.Done():
	case err := <-session.Failed():
		log.Warn("stream ended early", "error", err)
	case <-time.After(time.Duration(*seconds) * time.Second):
	}
	session.Close()

	fmt.Fprintf(os.Stderr, "video: %d RTP packets, %d KB; audio: %d RTP packets; first media after %s\n",
		videoPackets.Load(), videoBytes.Load()/1024, audioPackets.Load(), time.Duration(firstPacket.Load()).Round(time.Millisecond))
	fmt.Fprintln(os.Stderr, "saved video to", path)
	if videoPackets.Load() == 0 {
		return errors.New("no video arrived")
	}
	return nil
}

// iceServers builds the viewer-side ICE servers from the agent's STUN and
// TURN settings.
func iceServers(m config.MQTT) []webrtc.ICEServer {
	stun := m.STUNURI
	if stun == "" {
		stun = "stun:stun.l.google.com:19302"
	}
	servers := []webrtc.ICEServer{{URLs: []string{stun}}}
	if m.TURNURI != "" {
		servers = append(servers, webrtc.ICEServer{URLs: []string{m.TURNURI}, Username: m.TURNUsername, Credential: m.TURNPassword})
	}
	return servers
}

// startLiveView connects to Hub's MQTT broker and serves live view for the
// agent's cameras through the provider's WebRTC streams.
func startLiveView(ctx context.Context, cfg config.Config, ag *agent.Agent, source provider.Provider, log *slog.Logger) (func(), error) {
	lp, ok := source.(provider.LiveProvider)
	if !ok {
		log.Info("live view off: the provider cannot stream", "provider", source.Name())
		return func() {}, nil
	}
	var err error
	svc := &liveview.Service{
		Provider: lp,
		Cameras:  ag.Cameras,
		Relay:    live.RelayConfig{ICEServers: iceServers(cfg.MQTT), ForceTURN: cfg.MQTT.ForceTURN},
		Log:      log,
		Recording: liveview.RecordingConfig{
			Dir: filepath.Join(cfg.DataDir, "recordings"),
			Deliver: func(ctx context.Context, cam agent.Camera, f record.File) error {
				return ag.DeliverRecording(ctx, cam, f.Path, f.Start, f.Duration)
			},
		},
	}
	var keys *hubmqtt.Keys
	if cfg.MQTT.Encryption {
		if keys, err = hubmqtt.ParseKeys(cfg.MQTT.EncryptionPrivateKey, cfg.MQTT.EncryptionSymmetricKey); err != nil {
			return nil, err
		}
	}
	mq, err := hubmqtt.Connect(ctx, hubmqtt.Config{
		Brokers: cfg.MQTT.URI, Username: cfg.MQTT.Username, Password: cfg.MQTT.Password,
		HubKey: cfg.Hub.PublicKey, HubPrivateKey: cfg.Hub.PrivateKey, Hide: cfg.MQTT.HubEncryption,
		Keys: keys, ClientID: cfg.DeviceKey,
	}, svc.Handle, log)
	if err != nil {
		return nil, err
	}
	svc.SetPublisher(mq)
	log.Info("live view on", "turn", cfg.MQTT.TURNURI != "", "force_turn", cfg.MQTT.ForceTURN, "end_to_end_encryption", keys != nil)
	return func() {
		mq.Close()
		svc.Close()
	}, nil
}
