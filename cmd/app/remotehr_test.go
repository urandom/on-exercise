package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const snapshot = `[
  {"employee_id": "E001", "status": "active", "department": "Retail"},
  {"employee_id": "E002", "status": "inactive", "department": "Finance"}
]`

// recordingServer serves status and body, and records the Authorization
// header of every request.
func recordingServer(t *testing.T, status int, body string) (*httptest.Server, func() []string) {
	t.Helper()

	var (
		mu      sync.Mutex
		headers []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()

		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), headers...)
	}
}

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteHRRereadsTokenForEveryRequest(t *testing.T) {
	srv, headers := recordingServer(t, http.StatusOK, snapshot)
	tokenFile := filepath.Join(t.TempDir(), "token")
	h := remoteHR{url: srv.URL, tokenFile: tokenFile, client: srv.Client()}

	// The kubelet rotates the token by replacing the file's contents; a
	// trailing newline must not end up in the header.
	writeToken(t, tokenFile, "first\n")
	employees, err := h.Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(employees) != 2 {
		t.Errorf("got %d employees, want 2", len(employees))
	}

	writeToken(t, tokenFile, "second")
	if _, err := h.Load(t.Context()); err != nil {
		t.Fatal(err)
	}

	got := headers()
	want := []string{"Bearer first", "Bearer second"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Authorization headers = %q, want %q", got, want)
	}
}

func TestRemoteHRWithoutTokenFileSendsNoAuthorization(t *testing.T) {
	srv, headers := recordingServer(t, http.StatusOK, snapshot)
	h := remoteHR{url: srv.URL, client: srv.Client()}

	if _, err := h.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := headers(); len(got) != 1 || got[0] != "" {
		t.Errorf("Authorization headers = %q, want one empty header", got)
	}
}

func TestRemoteHRRejectsNonOKStatus(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv, _ := recordingServer(t, status, "denied\n")
			h := remoteHR{url: srv.URL, client: srv.Client()}

			_, err := h.Load(t.Context())
			if err == nil {
				t.Fatal("Load succeeded, want an error")
			}
			if msg := err.Error(); !strings.Contains(msg, http.StatusText(status)) || !strings.Contains(msg, "denied") {
				t.Errorf("error = %q, want the status and the body", msg)
			}
		})
	}
}

func TestRemoteHREmptyTokenFileMakesNoRequest(t *testing.T) {
	srv, headers := recordingServer(t, http.StatusOK, snapshot)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeToken(t, tokenFile, "  \n")
	h := remoteHR{url: srv.URL, tokenFile: tokenFile, client: srv.Client()}

	if _, err := h.Load(t.Context()); err == nil {
		t.Fatal("Load succeeded, want an error")
	}
	if got := headers(); len(got) != 0 {
		t.Errorf("made %d requests, want none", len(got))
	}
}

func TestRemoteHRRejectsInvalidSnapshot(t *testing.T) {
	srv, _ := recordingServer(t, http.StatusOK, `[]`)
	h := remoteHR{url: srv.URL, client: srv.Client()}

	if _, err := h.Load(t.Context()); err == nil {
		t.Fatal("Load succeeded for an empty snapshot, want an error")
	}
}

func TestRemoteHRUsesGCPMetadataIdentity(t *testing.T) {
	srv, headers := recordingServer(t, http.StatusOK, snapshot)
	var gotAudience string
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Metadata-Flavor"); got != "Google" {
			t.Errorf("Metadata-Flavor = %q, want Google", got)
		}
		gotAudience = r.URL.Query().Get("audience")
		fmt.Fprint(w, "gcp-test-token")
	}))
	t.Cleanup(metadata.Close)

	h := remoteHR{
		url:              srv.URL + "/snapshot",
		gcp:              true,
		client:           srv.Client(),
		metadataEndpoint: metadata.URL,
	}
	if _, err := h.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gotAudience != srv.URL {
		t.Errorf("metadata audience = %q, want %q", gotAudience, srv.URL)
	}
	if got, want := headers(), []string{"Bearer gcp-test-token"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Authorization headers = %q, want %q", got, want)
	}
}

func TestGCPIdentityAndTokenFileAreMutuallyExclusive(t *testing.T) {
	h := remoteHR{url: "http://hr.example/snapshot", tokenFile: "token", gcp: true}
	if _, err := h.Load(t.Context()); err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("Load error = %v, want mutually exclusive authentication error", err)
	}
}
