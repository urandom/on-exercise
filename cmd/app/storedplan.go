package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"

	"github.com/urandom/on-exercise/internal/app"
	"github.com/urandom/on-exercise/internal/jsonx"
	"github.com/urandom/on-exercise/internal/policy"
	"github.com/urandom/on-exercise/internal/state"
	"github.com/urandom/on-exercise/internal/store"
)

const storedPlanVersion = 1

type storedPlanStore interface {
	Save(context.Context, string, []byte) error
	Load(context.Context, string) ([]byte, error)
	ObjectURI(string) (string, error)
}

type savedPlan struct {
	Version int             `json:"version"`
	ID      string          `json:"id"`
	Hashes  app.InputHashes `json:"input_hashes"`
	Plan    state.Plan      `json:"plan"`
}

func newReconciler(appStore store.Store, employees employeeLoader, policyF *os.File) app.App {
	return app.New(
		failingStore{Store: appStore, target: state.EmployeeID(*fFailOn)},
		employees,
		policy.NewLoader(policyF),
		slog.New(slog.NewJSONHandler(os.Stderr, nil)),
	)
}

func runConfigured(
	ctx context.Context,
	employees employeeLoader,
	appStore store.Store,
	policyF *os.File,
	plans storedPlanStore,
) error {
	if *fExecPlan != "" {
		return executeSavedPlan(ctx, employees, appStore, policyF, plans, *fExecPlan)
	}
	if plans != nil {
		return createSavedPlan(ctx, employees, appStore, policyF, plans)
	}
	return run(ctx, employees, appStore, policyF)
}

func createSavedPlan(
	ctx context.Context,
	employees employeeLoader,
	appStore store.Store,
	policyF *os.File,
	plans storedPlanStore,
) error {
	reconciler := newReconciler(appStore, employees, policyF)
	prepared, err := reconciler.Prepare(ctx)
	if err != nil {
		return fmt.Errorf("preparing plan: %w", err)
	}

	saved := savedPlan{
		Version: storedPlanVersion,
		ID:      prepared.Result.ID,
		Hashes:  prepared.Hashes,
		Plan:    prepared.Result.Plan,
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return fmt.Errorf("encoding saved plan: %w", err)
	}
	if err := plans.Save(ctx, saved.ID, data); err != nil {
		return err
	}
	objectURI, err := plans.ObjectURI(saved.ID)
	if err != nil {
		return err
	}

	if err := printStoredPlan(os.Stdout, prepared.Result, objectURI); err != nil {
		return fmt.Errorf("printing stored plan: %w", err)
	}
	return nil
}

func executeSavedPlan(
	ctx context.Context,
	employees employeeLoader,
	appStore store.Store,
	policyF *os.File,
	plans storedPlanStore,
	id string,
) error {
	data, err := plans.Load(ctx, id)
	if err != nil {
		return err
	}
	var saved savedPlan
	if err := jsonx.DecodeStrict(bytes.NewReader(data), &saved); err != nil {
		return fmt.Errorf("decoding saved plan %s: %w", id, err)
	}
	reconciler := newReconciler(appStore, employees, policyF)
	prepared, err := reconciler.Prepare(ctx)
	if err != nil {
		return fmt.Errorf("checking inputs for saved plan %s: %w", id, err)
	}
	if err := verifySavedPlan(saved, id, prepared); err != nil {
		return err
	}

	prepared.Result.Plan = saved.Plan
	runErr := reconciler.ApplyPrepared(ctx, prepared)
	if runErr == nil || len(prepared.Result.Plan.Actions) > 0 {
		if err := printResultWithRetryHint(os.Stdout, prepared.Result, true, runErr == nil,
			"Stored-plan execution failed; some earlier actions may already be applied. "+
				"Generate a new plan from the current state before retrying."); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("printing plan: %w", err))
		}
	}
	if runErr != nil {
		return fmt.Errorf("executing saved plan %s: %w", id, runErr)
	}
	_, err = fmt.Fprintf(os.Stdout, "Executed saved plan ID: %s\n", id)
	if err != nil {
		return fmt.Errorf("printing executed plan ID: %w", err)
	}
	return nil
}

func verifySavedPlan(saved savedPlan, requestedID string, prepared app.Prepared) error {
	if saved.Version != storedPlanVersion {
		return fmt.Errorf("saved plan %s has unsupported version %d", requestedID, saved.Version)
	}
	if saved.ID != requestedID {
		return fmt.Errorf("saved plan ID %q does not match requested ID %q", saved.ID, requestedID)
	}
	if prepared.Hashes != saved.Hashes {
		return fmt.Errorf("inputs do not match saved plan %s; refusing to execute it", requestedID)
	}
	if !reflect.DeepEqual(prepared.Result.Plan, saved.Plan) {
		return fmt.Errorf("saved plan %s does not match the plan computed from its inputs; refusing to execute it", requestedID)
	}
	return nil
}

func printStoredPlan(w io.Writer, result app.Result, objectURI string) error {
	if _, err := fmt.Fprintf(w, "Run %s (plan stored; use -exec %s after input hashes match)\n", result.ID, result.ID); err != nil {
		return err
	}
	if _, err := result.Plan.WriteTo(w); err != nil {
		return err
	}
	_, err := fmt.Fprintf(w, "Stored plan: %s\n", objectURI)
	return err
}
