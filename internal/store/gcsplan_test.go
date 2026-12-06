package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

type fakePlanObjects map[string][]byte

func (o fakePlanObjects) Create(ctx context.Context, name string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, exists := o[name]; exists {
		return errors.New("object already exists")
	}
	o[name] = append([]byte(nil), data...)
	return nil
}

func (o fakePlanObjects) Read(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, exists := o[name]
	if !exists {
		return nil, errors.New("object not found")
	}
	return append([]byte(nil), data...), nil
}

func TestGCSPlanStoreStoresUniquePlans(t *testing.T) {
	objects := fakePlanObjects{}
	s := &GCSPlanStore{objects: objects, prefix: "plans"}
	id := "0123456789abcdef0123456789abcdef"
	data := []byte(`{"plan":[]}`)

	if err := s.Save(t.Context(), id, data); err != nil {
		t.Fatal(err)
	}
	data[0] = '!'
	got, err := s.Load(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != `{"plan":[]}` {
		t.Fatalf("Load() = %q, want original saved data", got)
	}
	if err := s.Save(t.Context(), id, []byte(`{}`)); err == nil {
		t.Fatal("Save() replaced an existing plan object")
	}
}

func TestGCSPlanStoreRejectsInvalidPlanID(t *testing.T) {
	s := &GCSPlanStore{objects: fakePlanObjects{}, prefix: "plans"}
	for _, id := range []string{"", "../plan", "ABCDEF0123456789ABCDEF0123456789", fmt.Sprintf("%032d", 7)} {
		if _, err := s.Load(t.Context(), id); err == nil {
			t.Errorf("Load(%q) succeeded, want invalid-ID error", id)
		}
	}
}
