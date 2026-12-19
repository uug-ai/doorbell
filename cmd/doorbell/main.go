// Command doorbell forwards doorbell and camera event clips from a vendor
// cloud (Google Nest by default, or Ring: DOORBELL_PROVIDER) to Kerberos
// Vault or Hub, and serves Hub's live view.
//
//	doorbell run      poll the account's cameras and forward new event clips (default)
//	doorbell list     print the cameras and their recent events
//	doorbell login    Nest: get a master token (app password, or --oauth-token)
//	doorbell sdm-login  Nest: sign in to a Device Access project once (live view)
//	doorbell ring-login Ring: sign in once and get a refresh token
//	doorbell live-test  open a live stream to a camera and save some video
//	doorbell version  print the version
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/term"

	"github.com/uug-ai/doorbell/internal/agent"
	"github.com/uug-ai/doorbell/internal/checkpoint"
	"github.com/uug-ai/doorbell/internal/config"
	"github.com/uug-ai/doorbell/internal/google"
	"github.com/uug-ai/doorbell/internal/heartbeat"
	"github.com/uug-ai/doorbell/internal/provider"
	"github.com/uug-ai/doorbell/internal/upload"
)

var version = "dev"

func main() {
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd {
	case "run":
		err = run(ctx)
	case "list":
		err = list(ctx)
	case "login":
		err = login(ctx, os.Args[2:])
	case "sdm-login":
		err = sdmLogin(ctx, os.Args[2:])
	case "ring-login":
		err = ringLogin(ctx, os.Args[2:])
	case "live-test":
		err = liveTest(ctx, os.Args[2:])
	case "version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "usage: doorbell [run|list|login|sdm-login|ring-login|live-test|version]\n")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "doorbell:", err)
		os.Exit(1)
	}
}

type setup struct {
	cfg      config.Config
	log      *slog.Logger
	source   provider.Provider
	uploader upload.Uploader
	store    *checkpoint.Store
}

func load() (*setup, error) {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return nil, err
	}
	log := newLogger(cfg)

	source, err := newProvider(cfg, log)
	if err != nil {
		return nil, err
	}

	client := upload.NewHTTPClient(cfg.TLSInsecure)
	tusDir := filepath.Join(cfg.DataDir, "tus")
	var uploader upload.Uploader
	target := "local " + filepath.Join(cfg.DataDir, "recordings")
	switch cfg.Cloud {
	case config.CloudVault:
		uploader = &upload.Vault{
			URI: cfg.Vault.URI, AccessKey: cfg.Vault.AccessKey, SecretKey: cfg.Vault.SecretKey,
			Directory: cfg.Vault.Directory, Provider: cfg.Vault.Provider, CloudKey: cfg.Hub.PublicKey,
			Client: client, StateDir: tusDir,
		}
	case config.CloudHub:
		uploader = &upload.Hub{
			URI: cfg.Hub.URI, PublicKey: cfg.Hub.PublicKey, PrivateKey: cfg.Hub.PrivateKey,
			Region: cfg.Hub.Region, Client: client, StateDir: tusDir,
		}
	}
	if uploader != nil {
		target = uploader.Target()
	}
	store, err := checkpoint.Open(filepath.Join(cfg.DataDir, "checkpoint.json"), target, cfg.Backlog, time.Now())
	if err != nil {
		return nil, err
	}
	return &setup{cfg: cfg, log: log, source: source, uploader: uploader, store: store}, nil
}

func run(ctx context.Context) error {
	s, err := load()
	if err != nil {
		return err
	}
	cfg := s.cfg
	sender := &heartbeat.Sender{
		HubURI: cfg.Hub.URI, HubKey: cfg.Hub.PublicKey, HubSite: cfg.Hub.Site,
		Version: "doorbell-" + version, Started: time.Now(), Client: upload.NewHTTPClient(cfg.TLSInsecure),
	}
	if cfg.Cloud == config.CloudVault {
		sender.VaultURI, sender.VaultAccessKey, sender.VaultSecretKey = cfg.Vault.URI, cfg.Vault.AccessKey, cfg.Vault.SecretKey
		sender.VaultDirectory = cfg.Vault.Directory
	}
	since := "whole lookback window"
	if t := s.store.Since(); !t.IsZero() {
		since = t.Format(time.RFC3339)
	}
	target := "local disk"
	if s.uploader != nil {
		target = s.uploader.Target()
	}
	account := cfg.GoogleEmail
	if cfg.Provider != config.ProviderNest {
		account = ""
	}
	s.log.Info("doorbell agent started", "version", version, "provider", s.source.Name(), "google_account", account,
		"target", target, "since", since, "lookback", cfg.Lookback, "poll", cfg.PollInterval)
	ag := agent.New(cfg, s.source, s.uploader, s.store, sender, s.log)
	if missing := cfg.LiveViewMissing(); len(missing) == 0 {
		stop, err := startLiveView(ctx, cfg, ag, s.source, s.log)
		if err != nil {
			return err
		}
		defer stop()
	} else {
		s.log.Info("live view off", "missing", strings.Join(missing, ", "))
	}
	return ag.Run(ctx)
}

func list(ctx context.Context) error {
	s, err := load()
	if err != nil {
		return err
	}
	a := agent.New(s.cfg, s.source, s.uploader, s.store, &heartbeat.Sender{}, slog.New(slog.DiscardHandler))
	cams, err := a.LoadCameras(ctx)
	if err != nil {
		return err
	}
	if len(cams) == 0 {
		fmt.Printf("No cameras or doorbells in this %s account.\n", s.source.Name())
		return nil
	}
	now := time.Now()
	for _, cam := range cams {
		key := cam.Key
		if key == "" {
			key = "(skipped)"
		}
		fmt.Printf("%s  model=%q  device_key=%s\n  id=%s\n", cam.Label, cam.Model, key, cam.ID)
		events, err := s.source.Events(ctx, cam.ID, now.Add(-s.cfg.Lookback), now)
		if err != nil {
			fmt.Printf("  events: %v\n\n", err)
			continue
		}
		pending := map[string]bool{}
		for _, ev := range agent.Pending(events, agent.Filter{Now: now, Since: s.store.Since(), Settle: s.cfg.Settle, Done: s.store.Done, Key: cam.Key}) {
			pending[agent.RecordingName(ev, cam.Key)] = true
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "  START (UTC)\tDURATION\tSTATUS\tOTHER ATTRIBUTES")
		for _, ev := range events {
			name := agent.RecordingName(ev, cam.Key)
			status := "skipped (before backlog)"
			switch {
			case s.store.Done(name):
				status = "forwarded"
			case pending[name]:
				status = "pending"
			case ev.End().After(now.Add(-s.cfg.Settle)):
				status = "recording"
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", ev.Start.Format("2006-01-02 15:04:05"), ev.Duration.Round(100*time.Millisecond), status, otherAttrs(ev.Attrs))
		}
		w.Flush()
		fmt.Printf("  %d events in the last %s, %d pending\n\n", len(events), s.cfg.Lookback, len(pending))
	}
	return nil
}

func otherAttrs(attrs map[string]string) string {
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		if k != "programDateTime" && k != "duration" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + attrs[k]
	}
	return strings.Join(parts, " ")
}

// login gets a master token, from an app password (default) or, with
// --oauth-token, from the oauth_token cookie of a browser sign-in at
// https://accounts.google.com/EmbeddedSetup. Secrets are read from the
// terminal without echo (or GOOGLE_APP_PASSWORD / GOOGLE_OAUTH_TOKEN), used
// once, and not stored. Only the two .env lines go to stdout.
func login(ctx context.Context, args []string) error {
	useCookie := false
	for _, a := range args {
		switch a {
		case "--oauth-token":
			useCookie = true
		default:
			fmt.Fprintf(os.Stderr, "usage: doorbell login [--oauth-token]\n")
			os.Exit(2)
		}
	}
	in := bufio.NewReader(os.Stdin)
	email := strings.TrimSpace(os.Getenv("GOOGLE_EMAIL"))
	if email == "" {
		line, err := prompt(in, "Google account email: ", false)
		if err != nil {
			return err
		}
		email = line
	}

	var token string
	var err error
	client := google.AuthHTTPClient()
	if useCookie {
		cookie := strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_TOKEN"))
		if cookie == "" {
			if cookie, err = prompt(in, "oauth_token cookie (sign in at https://accounts.google.com/EmbeddedSetup, then copy the cookie oauth_token): ", true); err != nil {
				return err
			}
		}
		if email == "" || cookie == "" {
			return errors.New("email and oauth_token are required")
		}
		token, err = google.ExchangeOAuthToken(ctx, client, email, cookie, google.AndroidID(email))
	} else {
		password := os.Getenv("GOOGLE_APP_PASSWORD")
		if password == "" {
			if password, err = prompt(in, fmt.Sprintf("App password for %s (create one at https://myaccount.google.com/apppasswords): ", email), true); err != nil {
				return err
			}
		}
		password = strings.ReplaceAll(strings.TrimSpace(password), " ", "")
		if email == "" || password == "" {
			return errors.New("email and app password are required")
		}
		token, err = google.MasterLogin(ctx, client, email, password, google.AndroidID(email))
		var ae *google.AuthError
		if errors.As(err, &ae) && ae.Code == "BadAuthentication" {
			err = fmt.Errorf("%w: check the email and use an app password, not the account password; if it keeps failing, try: doorbell login --oauth-token", err)
		}
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Signed in. Put these in .env.local (the token gives access to the Google account: keep it secret):")
	fmt.Printf("GOOGLE_EMAIL=%s\nGOOGLE_MASTER_TOKEN=%s\n", email, token)
	return nil
}

// prompt reads a line from the terminal; secret input is not echoed.
func prompt(in *bufio.Reader, label string, secret bool) (string, error) {
	fmt.Fprint(os.Stderr, label)
	if secret && term.IsTerminal(int(os.Stdin.Fd())) {
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return strings.TrimSpace(string(b)), err
	}
	line, err := in.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func newLogger(cfg config.Config) *slog.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(cfg.LogLevel) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.LogFormat == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
