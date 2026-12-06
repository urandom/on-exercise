package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
)

type fakeStateObject struct {
	data       []byte
	generation int64
	missing    bool
}

func (o *fakeStateObject) Read(ctx context.Context) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if o.missing {
		return nil, 0, errStateObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(o.data))), o.generation, nil
}

func (o *fakeStateObject) Write(ctx context.Context, data []byte, generation int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if generation != o.generation || (o.missing && generation != 0) {
		return 0, errors.New("generation precondition failed")
	}
	o.data = bytes.Clone(data)
	o.missing = false
	o.generation++
	return o.generation, nil
}

func TestGCSStoreDefaultsMissingObjectToEmptyAndCreatesOnFirstWrite(t *testing.T) {
	object := &fakeStateObject{missing: true}
	s := &GCSStore{object: object, objectName: "gs://test-bucket/app.json"}

	accounts, err := s.Load(t.Context())
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if accounts == nil || len(accounts) != 0 {
		t.Fatalf("Load() accounts = %#v, want non-nil empty map", accounts)
	}
	if s.accounts == nil || len(s.accounts) != 0 || s.generation != 0 {
		t.Fatalf("loaded state = %#v at generation %d, want empty at generation 0", s.accounts, s.generation)
	}

	if err := s.CreateAccount(t.Context(), "E001"); err != nil {
		t.Fatalf("CreateAccount() error = %v", err)
	}
	if object.missing || object.generation != 1 {
		t.Fatalf("first write left object missing=%t at generation %d", object.missing, object.generation)
	}
	got, err := decode(bytes.NewReader(object.data), "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].EmployeeID != "E001" {
		t.Fatalf("created state = %#v, want E001", got)
	}
}

func TestGCSStoreFirstWriteDoesNotReplaceConcurrentCreate(t *testing.T) {
	object := &fakeStateObject{missing: true}
	s := &GCSStore{object: object, objectName: "gs://test-bucket/app.json"}
	if _, err := s.Load(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := object.Write(t.Context(), []byte(`[]`), 0); err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(object.data)
	if err := s.CreateAccount(t.Context(), "E001"); err == nil {
		t.Fatal("CreateAccount() succeeded with a stale generation 0; want precondition error")
	}
	if !bytes.Equal(object.data, before) {
		t.Fatal("first write replaced an object created by another run")
	}
}

func TestWriteConditionUsesDoesNotExistForFirstWrite(t *testing.T) {
	first := writeCondition(0)
	if !first.DoesNotExist || first.GenerationMatch != 0 {
		t.Errorf("first-write condition = %#v, want DoesNotExist", first)
	}

	existing := writeCondition(17)
	if existing.DoesNotExist || existing.GenerationMatch != 17 {
		t.Errorf("existing-object condition = %#v, want GenerationMatch 17", existing)
	}
}

func TestGCSStoreWritesAndRefreshesGeneration(t *testing.T) {
	object := &fakeStateObject{
		data:       []byte(`[{"employee_id":"E001","enabled":true,"groups":["retail"]}]`),
		generation: 1,
	}
	s := &GCSStore{object: object, objectName: "gs://test-bucket/reconcile/app.json"}

	if _, err := s.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled(t.Context(), "E001", false); err != nil {
		t.Fatalf("SetEnabled() error = %v", err)
	}
	if s.generation != 2 || object.generation != 2 {
		t.Fatalf("generation = store %d, object %d; want both 2", s.generation, object.generation)
	}
	got, err := decode(bytes.NewReader(object.data), "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Enabled {
		t.Fatalf("saved accounts = %#v, want E001 disabled", got)
	}

	// A new invocation reloads current state and generation before planning.
	if _, err := s.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGroup(t.Context(), "E001", "finance"); err != nil {
		t.Fatalf("AddGroup() after reload error = %v", err)
	}
	if s.generation != 3 {
		t.Fatalf("generation after second write = %d, want 3", s.generation)
	}
}

func TestGCSStoreDoesNotOverwriteConcurrentWrite(t *testing.T) {
	object := &fakeStateObject{
		data:       []byte(`[{"employee_id":"E001","enabled":true,"groups":[]}]`),
		generation: 1,
	}
	s := &GCSStore{object: object, objectName: "gs://test-bucket/app.json"}
	if _, err := s.Load(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Simulate another Job execution writing a newer generation after this
	// store loaded the object.
	if _, err := object.Write(t.Context(), []byte(`[{"employee_id":"E001","enabled":false,"groups":[]}]`), 1); err != nil {
		t.Fatal(err)
	}
	before := bytes.Clone(object.data)
	if err := s.SetEnabled(t.Context(), "E001", false); err == nil {
		t.Fatal("SetEnabled() succeeded with a stale generation; want precondition error")
	}
	if !bytes.Equal(object.data, before) {
		t.Fatal("stale store overwrote the newer object contents")
	}
	if s.generation != 1 {
		t.Errorf("failed write changed cached generation to %d, want 1", s.generation)
	}
}

func TestGCSStoreRejectsInvalidState(t *testing.T) {
	s := &GCSStore{
		object:     &fakeStateObject{data: []byte(`[{"employee_id":"E001"}]`), generation: 1},
		objectName: "gs://test-bucket/app.json",
	}
	if _, err := s.Load(t.Context()); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("Load() error = %v, want ErrInvalidState", err)
	}
}

func TestValidateGCSURI(t *testing.T) {
	for _, uri := range []string{
		"gs://bucket/app.json",
		"gs://bucket/reconcile/state/app.json",
	} {
		if err := ValidateGCSURI(uri); err != nil {
			t.Errorf("ValidateGCSURI(%q) error = %v", uri, err)
		}
	}
	for _, uri := range []string{
		"",
		"https://bucket/app.json",
		"gs://bucket",
		"gs://bucket/",
		"gs://bucket/app.json?generation=1",
	} {
		if err := ValidateGCSURI(uri); err == nil {
			t.Errorf("ValidateGCSURI(%q) succeeded, want error", uri)
		}
	}
	bucket, object, err := parseGCSURI("gs://bucket/with%20space.json")
	if err != nil {
		t.Fatal(err)
	}
	if bucket != "bucket" || object != "with space.json" {
		t.Errorf("parsed URI as bucket %q, object %q", bucket, object)
	}
}

var _ Store = (*GCSStore)(nil)
var _ Store = (*JSONStore)(nil)
