package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/urandom/on-exercise/internal/hr"
	"github.com/urandom/on-exercise/internal/store"
)

type fakeStoredPlans map[string][]byte

func (p fakeStoredPlans) Save(_ context.Context, id string, data []byte) error {
	if _, exists := p[id]; exists {
		return errors.New("plan already exists")
	}
	p[id] = bytes.Clone(data)
	return nil
}

func (p fakeStoredPlans) Load(_ context.Context, id string) ([]byte, error) {
	data, exists := p[id]
	if !exists {
		return nil, errors.New("plan not found")
	}
	return bytes.Clone(data), nil
}

func (p fakeStoredPlans) ObjectURI(id string) (string, error) {
	return "gs://plans-bucket/plans/" + id + ".json", nil
}

func TestCreateAndExecuteStoredPlan(t *testing.T) {
	ctx := context.Background()
	plans := fakeStoredPlans{}
	appPath := writeTempFile(t, "app.json", `[]`)
	hrData := []byte(`[{"employee_id":"E001","status":"active","department":"finance"}]`)
	policyData := []byte(`{"finance":["finance"]}`)

	if err := createSavedPlan(ctx, hr.NewLoader(bytes.NewReader(hrData)), openAppStore(t, appPath), openPolicy(t, policyData), plans); err != nil {
		t.Fatalf("createSavedPlan() error = %v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("saved plans = %d, want 1", len(plans))
	}
	var id string
	for id = range plans {
	}
	if err := executeSavedPlan(ctx, hr.NewLoader(bytes.NewReader(hrData)), openAppStore(t, appPath), openPolicy(t, policyData), plans, id); err != nil {
		t.Fatalf("executeSavedPlan() error = %v", err)
	}
	data, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	accountsFile, err := os.Open(appPath)
	if err != nil {
		t.Fatal(err)
	}
	defer accountsFile.Close()
	accounts, err := store.NewJSONStore(accountsFile).Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(accounts) != 1 || !accounts["E001"].Enabled || len(accounts["E001"].Groups) != 1 {
		t.Fatalf("accounts after exec = %#v; raw state %s", accounts, data)
	}
}

func TestExecuteSavedPlanRejectsChangedInputsWithoutWriting(t *testing.T) {
	ctx := context.Background()
	plans := fakeStoredPlans{}
	appPath := writeTempFile(t, "app.json", `[]`)
	initialHR := []byte(`[{"employee_id":"E001","status":"active","department":"finance"}]`)
	changedHR := []byte(`[{"employee_id":"E002","status":"active","department":"finance"}]`)
	policyData := []byte(`{"finance":["finance"]}`)

	if err := createSavedPlan(ctx, hr.NewLoader(bytes.NewReader(initialHR)), openAppStore(t, appPath), openPolicy(t, policyData), plans); err != nil {
		t.Fatalf("createSavedPlan() error = %v", err)
	}
	var id string
	for id = range plans {
	}
	before, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := executeSavedPlan(ctx, hr.NewLoader(bytes.NewReader(changedHR)), openAppStore(t, appPath), openPolicy(t, policyData), plans, id); err == nil {
		t.Fatal("executeSavedPlan() succeeded with changed HR input")
	}
	after, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("app state changed after rejecting mismatched inputs")
	}
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func openAppStore(t *testing.T, path string) store.Store {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return store.NewJSONStore(f)
}

func openPolicy(t *testing.T, data []byte) *os.File {
	t.Helper()
	path := writeTempFile(t, "policy.json", string(data))
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}
