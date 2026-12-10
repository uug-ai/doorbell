package upload

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Checker is implemented by targets that can tell which recordings they
// already have. When the checkpoint is lost, or a second agent watches the
// same Google account, asking the target first keeps a clip from being
// downloaded, uploaded and processed twice.
type Checker interface {
	// Existing returns the file names (as in Recording.FileName) the target
	// already stored.
	Existing(ctx context.Context, fileNames []string) ([]string, error)
}

// ErrCheckUnsupported means the target cannot answer (an older Vault without
// /storage/exists); the agent then relies on its own checkpoint.
var ErrCheckUnsupported = errors.New("target cannot check for existing recordings")

// existsBatch matches Vault's limit per request.
const existsBatch = 500

// Existing asks Vault which of the recordings this account already stored
// (POST /storage/exists).
func (v *Vault) Existing(ctx context.Context, fileNames []string) ([]string, error) {
	var existing []string
	for start := 0; start < len(fileNames); start += existsBatch {
		batch := fileNames[start:min(start+existsBatch, len(fileNames))]
		found, err := v.existingBatch(ctx, batch)
		if err != nil {
			return nil, err
		}
		existing = append(existing, found...)
	}
	return existing, nil
}

func (v *Vault) existingBatch(ctx context.Context, fileNames []string) ([]string, error) {
	body, err := json.Marshal(struct {
		Files []string `json:"files"`
	}{fileNames})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(v.URI, "/")+"/storage/exists", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Kerberos-Storage-AccessKey", v.AccessKey)
	req.Header.Set("X-Kerberos-Storage-SecretAccessKey", v.SecretKey)
	req.Header.Set("X-Kerberos-Storage-Directory", v.Directory)
	resp, err := v.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, ErrCheckUnsupported
	default:
		return nil, responseError("check existing recordings", resp)
	}
	var result struct {
		Existing []string `json:"existing"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&result); err != nil {
		return nil, fmt.Errorf("check existing recordings: %w", err)
	}
	return result.Existing, nil
}
