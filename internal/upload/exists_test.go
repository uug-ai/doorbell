package upload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestVaultExisting(t *testing.T) {
	stored := map[string]bool{"1-cam.mp4": true, "700-cam.mp4": true}
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/storage/exists" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Kerberos-Storage-AccessKey") != "ak" || r.Header.Get("X-Kerberos-Storage-SecretAccessKey") != "sk" ||
			r.Header.Get("X-Kerberos-Storage-Directory") != "dir" {
			http.Error(w, "bad credentials", http.StatusUnauthorized)
			return
		}
		requests++
		var req struct {
			Files []string `json:"files"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Files) > existsBatch {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		existing := []string{}
		for _, f := range req.Files {
			if stored[f] {
				existing = append(existing, f)
			}
		}
		json.NewEncoder(w).Encode(map[string][]string{"existing": existing})
	}))
	defer srv.Close()

	var names []string
	for i := 1; i <= 1200; i++ {
		names = append(names, fmt.Sprintf("%d-cam.mp4", i))
	}
	v := &Vault{URI: srv.URL + "/api/", AccessKey: "ak", SecretKey: "sk", Directory: "dir", Client: srv.Client()}
	got, err := v.Existing(context.Background(), names)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "1-cam.mp4" || got[1] != "700-cam.mp4" {
		t.Fatalf("existing %v", got)
	}
	if requests != 3 {
		t.Fatalf("%d requests, want 3 batches of at most %d", requests, existsBatch)
	}

	v.SecretKey = "wrong"
	if _, err := v.Existing(context.Background(), names[:1]); err == nil || errors.Is(err, ErrCheckUnsupported) {
		t.Fatalf("wrong credentials: got %v, want a real error", err)
	}
}

func TestVaultExistingUnsupported(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler()) // an older Vault
	defer srv.Close()
	v := &Vault{URI: srv.URL, AccessKey: "ak", SecretKey: "sk", Directory: "dir", Client: srv.Client()}
	if _, err := v.Existing(context.Background(), []string{"1-cam.mp4"}); !errors.Is(err, ErrCheckUnsupported) {
		t.Fatalf("got %v, want ErrCheckUnsupported", err)
	}
}
