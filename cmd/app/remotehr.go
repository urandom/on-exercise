package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/urandom/on-exercise/internal/hr"
	"github.com/urandom/on-exercise/internal/state"
)

// maxSnapshotBytes bounds the HR snapshot read from the server, so a
// misbehaving server cannot exhaust memory.
const maxSnapshotBytes = 10 << 20

const gcpIdentityTokenEndpoint = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity"

// remoteHR loads the HR snapshot from an HTTP server. Unlike hr.Loader, it can
// be loaded any number of times: every Load makes a new request.
type remoteHR struct {
	url       string
	tokenFile string
	gcp       bool
	client    *http.Client

	// metadataEndpoint is injectable for tests; production uses the GCP metadata server.
	metadataEndpoint string
}

func (h remoteHR) Load(ctx context.Context) (state.Employees, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url, nil)
	if err != nil {
		return nil, fmt.Errorf("building HR request: %w", err)
	}
	req.Header.Set("Accept", "application/json")

	switch {
	case h.gcp && h.tokenFile != "":
		return nil, errors.New("GCP metadata identity and token-file authentication cannot be combined")
	case h.gcp:
		audience, err := gcpIdentityAudience(h.url)
		if err != nil {
			return nil, fmt.Errorf("building GCP identity audience: %w", err)
		}
		metadataEndpoint := h.metadataEndpoint
		if metadataEndpoint == "" {
			metadataEndpoint = gcpIdentityTokenEndpoint
		}
		token, err := gcpIdentityToken(ctx, h.client, metadataEndpoint, audience)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	case h.tokenFile != "":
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

func gcpIdentityAudience(requestURL string) (string, error) {
	u, err := url.Parse(requestURL)
	if err != nil {
		return "", err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("URL must have an HTTP(S) scheme and host")
	}
	return u.Scheme + "://" + u.Host, nil
}

func gcpIdentityToken(ctx context.Context, client *http.Client, metadataEndpoint, audience string) (string, error) {
	endpoint, err := url.Parse(metadataEndpoint)
	if err != nil {
		return "", fmt.Errorf("parsing metadata endpoint: %w", err)
	}
	query := endpoint.Query()
	query.Set("audience", audience)
	endpoint.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return "", fmt.Errorf("building metadata request: %w", err)
	}
	req.Header.Set("Metadata-Flavor", "Google")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("requesting GCP identity token: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("requesting GCP identity token: metadata server returned %s", resp.Status)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return "", fmt.Errorf("reading GCP identity token: %w", err)
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("GCP metadata server returned an empty identity token")
	}
	return token, nil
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
