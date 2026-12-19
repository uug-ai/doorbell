package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/uug-ai/doorbell/internal/config"
	"github.com/uug-ai/doorbell/internal/google"
	"github.com/uug-ai/doorbell/internal/provider"
	"github.com/uug-ai/doorbell/internal/provider/nestcam"
	"github.com/uug-ai/doorbell/internal/provider/ring"
	"github.com/uug-ai/doorbell/internal/upload"
)

// newProvider builds the camera provider DOORBELL_PROVIDER names.
func newProvider(cfg config.Config, log *slog.Logger) (provider.Provider, error) {
	switch cfg.Provider {
	case config.ProviderRing:
		return newRingProvider(cfg, log)
	default:
		p := nestcam.New(google.NewAuth(cfg.GoogleEmail, cfg.GoogleMasterToken), upload.NewHTTPClient(false))
		if cfg.SDM.Enabled() {
			client, err := newSDMClient(cfg)
			if err != nil {
				return nil, err
			}
			p.SDM = client
		}
		return p, nil
	}
}

// newRingProvider starts from the newest saved Ring token: Ring replaces it
// on every refresh, and the agent saves each new one in its data directory.
func newRingProvider(cfg config.Config, log *slog.Logger) (*ring.Provider, error) {
	file := ring.TokenFile{Path: filepath.Join(cfg.DataDir, "ring-token.json")}
	token, err := file.Load(cfg.Ring.RefreshToken)
	if err != nil {
		return nil, fmt.Errorf("RING_REFRESH_TOKEN: %w", err)
	}
	httpClient := upload.NewHTTPClient(false)
	auth := ring.NewAuth(token, httpClient, func(t ring.Token) {
		if err := file.Save(cfg.Ring.RefreshToken, t); err != nil {
			log.Error("could not save the new Ring refresh token: the agent will need doorbell ring-login after a restart", "path", file.Path, "error", err)
			return
		}
		log.Debug("saved the new Ring refresh token", "path", file.Path)
	})
	return &ring.Provider{Client: &ring.Client{Auth: auth, HTTP: httpClient}}, nil
}

// ringLogin signs in to Ring once with the account's email, password and
// (two-factor) code, and prints the RING_REFRESH_TOKEN line for .env.local.
// The password is read without echo (or RING_PASSWORD); only the .env line
// goes to stdout.
func ringLogin(ctx context.Context, args []string) error {
	if len(args) > 0 {
		fmt.Fprintf(os.Stderr, "usage: doorbell ring-login\n")
		os.Exit(2)
	}
	in := bufio.NewReader(os.Stdin)
	email := strings.TrimSpace(os.Getenv("RING_EMAIL"))
	var err error
	if email == "" {
		if email, err = prompt(in, "Ring account email: ", false); err != nil {
			return err
		}
	}
	password := os.Getenv("RING_PASSWORD")
	if password == "" {
		if password, err = prompt(in, "Ring password: ", true); err != nil {
			return err
		}
	}
	if email == "" || password == "" {
		return errors.New("email and password are required")
	}
	client := upload.NewHTTPClient(false)
	hardwareID := ring.NewHardwareID()
	token, err := ring.Login(ctx, client, email, password, "", hardwareID)
	var tfa *ring.TwoFactorError
	for attempt := 0; errors.As(err, &tfa) && attempt < 3; attempt++ {
		code, perr := prompt(in, fmt.Sprintf("Verification code %s: ", tfa.Prompt), false)
		if perr != nil {
			return perr
		}
		token, err = ring.Login(ctx, client, email, password, strings.TrimSpace(code), hardwareID)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, "Signed in. Put this in .env.local with DOORBELL_PROVIDER=ring (it gives access to the Ring account: keep it secret).")
	fmt.Fprintln(os.Stderr, "Ring replaces the token as it is used: the agent keeps the newest one in its data directory, so give each agent its own sign-in.")
	fmt.Printf("RING_REFRESH_TOKEN=%s\n", token.Encode())
	return nil
}
