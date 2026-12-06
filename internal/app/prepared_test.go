package app_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/urandom/on-exercise/internal/app"
	"github.com/urandom/on-exercise/internal/hr"
	"github.com/urandom/on-exercise/internal/policy"
	"github.com/urandom/on-exercise/internal/store"
)

func TestPrepareFingerprintsStableInputsWithoutWriting(t *testing.T) {
	appPath := setupApp(t, "joiner")
	before, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}

	prepare := func() app.Prepared {
		t.Helper()
		f, err := os.Open(appPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		reconciler := app.New(
			store.NewJSONStore(f),
			hr.NewLoader(bytes.NewReader(fixture(t, "joiner", "hr.json"))),
			policy.NewLoader(bytes.NewReader(fixture(t, "joiner", "policy.json"))),
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)
		prepared, err := reconciler.Prepare(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return prepared
	}

	first := prepare()
	second := prepare()
	if first.Result.ID == "" || first.Result.ID == second.Result.ID {
		t.Errorf("plan IDs = %q and %q, want distinct non-empty IDs", first.Result.ID, second.Result.ID)
	}
	if first.Hashes != second.Hashes {
		t.Errorf("hashes differ for the same inputs: %#v vs %#v", first.Hashes, second.Hashes)
	}
	for name, hash := range map[string]string{
		"app state": first.Hashes.ApplicationState,
		"employees": first.Hashes.Employees,
		"policy":    first.Hashes.Policy,
	} {
		if len(hash) != 64 {
			t.Errorf("%s hash length = %d, want 64 hex characters", name, len(hash))
		}
	}
	after, err := os.ReadFile(filepath.Clean(appPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Error("Prepare() modified application state")
	}
}
