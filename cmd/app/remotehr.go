package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/urandom/on-exercise/internal/hr"
	"github.com/urandom/on-exercise/internal/state"
)

// maxSnapshotBytes bounds the HR snapshot read from the server, so a
// misbehaving server cannot exhaust memory.
const maxSnapshotBytes = 10 << 20

// remoteHR loads the HR snapshot from an HTTP server. Unlike hr.Loader, it can
// be loaded any number of times: every Load makes a new request.
type remoteHR struct {
	url string
	// tokenFile, if set, holds the bearer token sent with each request.
	tokenFile string
	client    *http.Client
}

func (h remoteHR) Load(ctx context.Context) (state.Employees, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url, nil)
	if err != nil {
		return nil, fmt.Errorf("building HR request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	if h.tokenFile != "" {
		token, err := readToken(h.tokenFile)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching HR snapshot: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		// Include the start of the body: servers often explain a rejection.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("fetching HR snapshot: %s: %s", resp.Status, bytes.TrimSpace(msg))
	}

	// Read one byte past the limit to tell a snapshot of exactly the limit
	// apart from a larger one.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSnapshotBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading HR snapshot: %w", err)
	}
	if len(data) > maxSnapshotBytes {
		return nil, fmt.Errorf("reading HR snapshot: larger than %d bytes", maxSnapshotBytes)
	}

	return hr.NewLoader(bytes.NewReader(data)).Load(ctx)
}

// readToken reads the bearer token from path. It is called before every
// request, because the kubelet rotates projected service account tokens by
// replacing the file's contents; a token read once at startup would expire.
func readToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token: %w", err)
	}

	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("reading token: file is empty")
	}

	return token, nil
}
