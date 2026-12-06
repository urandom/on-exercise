package main

import (
	"strings"
	"testing"

	"github.com/urandom/on-exercise/internal/app"
	"github.com/urandom/on-exercise/internal/state"
)

func TestVerifySavedPlan(t *testing.T) {
	prepared := app.Prepared{
		Result: app.Result{
			ID: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Plan: state.Plan{
				Actions: []state.Action{{Op: state.OpEnable, EmployeeID: "E001"}},
			},
		},
		Hashes: app.InputHashes{
			ApplicationState: "state-hash",
			Employees:        "hr-hash",
			Policy:           "policy-hash",
		},
	}
	saved := savedPlan{
		Version: storedPlanVersion,
		ID:      prepared.Result.ID,
		Hashes:  prepared.Hashes,
		Plan:    prepared.Result.Plan,
	}
	if err := verifySavedPlan(saved, saved.ID, prepared); err != nil {
		t.Fatalf("verifySavedPlan() error = %v", err)
	}

	tests := []struct {
		name     string
		mutate   func(*savedPlan)
		id       string
		contains string
	}{
		{
			name: "different app state",
			mutate: func(p *savedPlan) {
				p.Hashes.ApplicationState = "changed"
			},
			id:       saved.ID,
			contains: "inputs do not match",
		},
		{
			name: "different plan",
			mutate: func(p *savedPlan) {
				p.Plan.Actions[0].Op = state.OpDisable
			},
			id:       saved.ID,
			contains: "does not match the plan",
		},
		{
			name: "different plan ID",
			mutate: func(p *savedPlan) {
				p.ID = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
			},
			id:       saved.ID,
			contains: "does not match requested ID",
		},
		{
			name: "unsupported version",
			mutate: func(p *savedPlan) {
				p.Version++
			},
			id:       saved.ID,
			contains: "unsupported version",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			candidate := saved
			candidate.Plan.Actions = append([]state.Action(nil), saved.Plan.Actions...)
			tt.mutate(&candidate)
			if err := verifySavedPlan(candidate, tt.id, prepared); err == nil || !strings.Contains(err.Error(), tt.contains) {
				t.Fatalf("verifySavedPlan() error = %v, want substring %q", err, tt.contains)
			}
		})
	}
}
