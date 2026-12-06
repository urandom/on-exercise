package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/urandom/on-exercise/internal/app"
	"github.com/urandom/on-exercise/internal/hr"
	"github.com/urandom/on-exercise/internal/state"
	"github.com/urandom/on-exercise/internal/store"
)

var (
	fApply  = flag.Bool("apply", false, "set to true to apply the plan")
	fFailOn = flag.String("fail-on", "", "fail the first write for `employee_id` without performing it "+
		"(for demonstrating failure recovery)")

	fHRURL = flag.String("hr-url", "", "fetch the HR snapshot from `URL` instead of -hr, "+
		"and run every -interval until stopped")
	fTokenFile = flag.String("token-file", "", "send the token in `FILE` as a bearer token with every "+
		"-hr-url request; the file is re-read before each request")
	fInterval      = flag.Duration("interval", time.Minute, "time between runs with -hr-url; 0 runs once")
	fGCP           = flag.Bool("gcp", false, "use a GCP metadata ID token for each -hr-url request")
	fAppGCS        = flag.String("app-gcs", "", "GCS URI for persistent application state (mutually exclusive with -app)")
	fPlanGCSPrefix = flag.String("plan-gcs-prefix", "", "GCS prefix for immutable stored plans")
	fExecPlan      = flag.String("exec", "", "execute a stored plan by its 32-character plan ID")

	// Input files, opened and validated during flag parsing.
	hrFile, appFile, policyFile *os.File
)

// httpTimeout bounds a single HR snapshot request, including reading the body.
const httpTimeout = 30 * time.Second

// employeeLoader is the HR source: a snapshot file (-hr) or a server (-hr-url).
type employeeLoader interface {
	Load(context.Context) (state.Employees, error)
}

func init() {
	flag.Func("hr", "path to the HR snapshot JSON file (required unless -hr-url is set)", fileFlag(&hrFile))
	flag.Func("app", "path to the application state JSON file (mutually exclusive with -app-gcs)", fileFlag(&appFile))
	flag.Func("policy", "path to the department to group policy JSON file (required)", fileFlag(&policyFile))

	flag.Usage = usage
}

func main() {
	flag.Parse()

	// Usage errors exit with 2, matching the flag package's own behaviour.
	if err := validateArgs(); err != nil {
		fmt.Fprintln(flag.CommandLine.Output(), err)
		flag.Usage()
		os.Exit(2)
	}

	if err := start(); err != nil {
		slog.Error("Error running app", slog.String("error", err.Error()))

		os.Exit(1)
	}
}

// start runs once with -hr, or repeatedly with -hr-url until interrupted.
func start() error {
	ctx, stop := signal.NotifyContext(context.Background(),
		os.Interrupt, syscall.SIGTERM)
	defer stop()

	var plans *store.GCSPlanStore
	if *fPlanGCSPrefix != "" {
		var err error
		plans, err = store.NewGCSPlanStore(ctx, *fPlanGCSPrefix)
		if err != nil {
			return err
		}
		defer plans.Close()
	}

	if *fAppGCS != "" {
		appStore, err := store.NewGCSStore(ctx, *fAppGCS)
		if err != nil {
			return err
		}
		defer appStore.Close()

		if *fHRURL == "" {
			defer hrFile.Close()
			defer policyFile.Close()
			return runConfigured(ctx, hr.NewLoader(hrFile), appStore, policyFile, plans)
		}

		remote := newRemoteHR()
		if *fInterval == 0 {
			defer policyFile.Close()
			return runConfigured(ctx, remote, appStore, policyFile, plans)
		}
		return loopGCS(ctx, remote, appStore, plans)
	}

	if *fHRURL == "" {
		defer hrFile.Close()
		defer appFile.Close()
		defer policyFile.Close()
		return runConfigured(ctx, hr.NewLoader(hrFile), store.NewJSONStore(appFile), policyFile, plans)
	}

	remote := newRemoteHR()
	if *fInterval == 0 {
		defer appFile.Close()
		defer policyFile.Close()
		return runConfigured(ctx, remote, store.NewJSONStore(appFile), policyFile, plans)
	}
	return loop(ctx, remote, plans)
}

func newRemoteHR() remoteHR {
	return remoteHR{
		url:       *fHRURL,
		tokenFile: *fTokenFile,
		gcp:       *fGCP,
		client:    &http.Client{Timeout: httpTimeout},
	}
}

func loopGCS(ctx context.Context, employees employeeLoader, appStore store.Store, plans *store.GCSPlanStore) error {
	policyPath := policyFile.Name()
	policyFile.Close()

	ticker := time.NewTicker(*fInterval)
	defer ticker.Stop()
	for {
		policyF, err := openRegular(policyPath)
		if err == nil {
			err = runConfigured(ctx, employees, appStore, policyF, plans)
			policyF.Close()
		}
		if err != nil && ctx.Err() == nil {
			slog.Error("Run failed; retrying next interval", slog.String("error", err.Error()))
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// loop runs the reconciler now and then every -interval until ctx is
// cancelled. A failed run is logged and the next one still happens: the next
// run re-plans from the saved state, like a manual rerun would.
func loop(ctx context.Context, employees employeeLoader, plans *store.GCSPlanStore) error {
	// The handles opened during flag parsing only validated the paths. Each
	// run reopens them, because the loaders read a file once and -apply
	// replaces the app file with a new one.
	appPath, policyPath := appFile.Name(), policyFile.Name()
	appFile.Close()
	policyFile.Close()

	ticker := time.NewTicker(*fInterval)
	defer ticker.Stop()

	for {
		if err := runFromPaths(ctx, employees, appPath, policyPath, plans); err != nil && ctx.Err() == nil {
			slog.Error("Run failed; retrying next interval", slog.String("error", err.Error()))
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func runFromPaths(ctx context.Context, employees employeeLoader, appPath, policyPath string, plans *store.GCSPlanStore) error {
	appF, err := openRegular(appPath)
	if err != nil {
		return err
	}
	defer appF.Close()

	policyF, err := openRegular(policyPath)
	if err != nil {
		return err
	}
	defer policyF.Close()

	return runConfigured(ctx, employees, store.NewJSONStore(appF), policyF, plans)
}

// run performs one reconciliation and prints its plan.
func run(ctx context.Context, employees employeeLoader, appStore store.Store, policyF *os.File) error {
	reconciler := newReconciler(appStore, employees, policyF)

	res, runErr := reconciler.Run(ctx, *fApply)

	// The plan is only set once the inputs have been validated. A failed
	// apply always has at least one action (the write that failed), so an
	// empty plan alongside an error means the run stopped before planning
	// and there is nothing meaningful to print.
	if runErr == nil || len(res.Plan.Actions) > 0 {
		if err := printResult(os.Stdout, res, *fApply, runErr == nil); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("printing plan: %w", err))
		}
	}

	if runErr != nil {
		return fmt.Errorf("run %s: %w", res.ID, runErr)
	}

	return nil
}

// printResult writes the run's plan to w, prefixed with the run ID and mode
// and, for an apply with actions, followed by whether it completed.
func printResult(w io.Writer, res app.Result, apply, succeeded bool) error {
	return printResultWithRetryHint(w, res, apply, succeeded, "")
}

func printResultWithRetryHint(w io.Writer, res app.Result, apply, succeeded bool, retryHint string) error {
	mode := "plan only, nothing written; rerun with -apply to apply it"
	if apply {
		mode = "apply"
	}
	if _, err := fmt.Fprintf(w, "Run %s (%s)\n", res.ID, mode); err != nil {
		return err
	}

	if _, err := res.Plan.WriteTo(w); err != nil {
		return err
	}

	if !apply || len(res.Plan.Actions) == 0 {
		return nil
	}

	status := "All actions applied."
	if !succeeded {
		status = "Apply failed; actions after the failed one were not attempted. " +
			"Fix the cause and rerun to complete the remaining actions."
		if retryHint != "" {
			status = retryHint
		}
	}
	_, err := fmt.Fprintln(w, status)

	return err
}

// validateArgs rejects stray positional arguments and reports every required
// file flag that was not provided, and every invalid combination of the HR
// source flags. flag.Func handlers only run for flags that are present, so
// absence has to be checked after parsing.
func validateArgs() error {
	required := []struct {
		name string
		file *os.File
	}{{"policy", policyFile}}

	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	var errs []error
	// Boolean flags only accept "-apply=false"; "-apply false" sets apply to
	// true and leaves "false" as a positional argument. Reject any positional
	// arguments so that mistake cannot silently write changes.
	if flag.NArg() > 0 {
		errs = append(errs, fmt.Errorf("unexpected arguments: %q (use -flag=value for boolean flags)", flag.Args()))
	}
	for _, r := range required {
		if r.file == nil {
			errs = append(errs, fmt.Errorf("-%s is required", r.name))
		}
	}
	if appFile != nil && *fAppGCS != "" {
		errs = append(errs, errors.New("-app and -app-gcs are mutually exclusive"))
	} else if appFile == nil && *fAppGCS == "" {
		errs = append(errs, errors.New("-app or -app-gcs is required"))
	} else if *fAppGCS != "" {
		if err := store.ValidateGCSURI(*fAppGCS); err != nil {
			errs = append(errs, fmt.Errorf("-app-gcs: %w", err))
		}
	}

	switch {
	case hrFile != nil && set["hr-url"]:
		errs = append(errs, errors.New("-hr and -hr-url are mutually exclusive"))
	case hrFile == nil && !set["hr-url"]:
		errs = append(errs, errors.New("-hr or -hr-url is required"))
	case set["hr-url"]:
		errs = append(errs, validateRemoteArgs()...)
	default:
		// -token-file and -interval only apply to -hr-url; reject them
		// rather than ignore them, so a typo cannot hide a missing token.
		for _, name := range []string{"token-file", "interval", "gcp"} {
			if set[name] {
				errs = append(errs, fmt.Errorf("-%s requires -hr-url", name))
			}
		}
	}

	if *fPlanGCSPrefix != "" {
		if err := store.ValidateGCSPlanPrefix(*fPlanGCSPrefix); err != nil {
			errs = append(errs, fmt.Errorf("-plan-gcs-prefix: %w", err))
		}
		if *fApply {
			errs = append(errs, errors.New("-plan-gcs-prefix and -apply cannot be combined; execute the stored plan with -exec"))
		}
	}
	if set["exec"] && *fExecPlan == "" {
		errs = append(errs, errors.New("-exec requires a plan ID"))
	}
	if *fExecPlan != "" {
		if *fPlanGCSPrefix == "" {
			errs = append(errs, errors.New("-exec requires -plan-gcs-prefix"))
		} else if err := store.ValidatePlanID(*fExecPlan); err != nil {
			errs = append(errs, fmt.Errorf("-exec: %w", err))
		}
		if *fApply {
			errs = append(errs, errors.New("-exec and -apply cannot be combined"))
		}
		if set["hr-url"] && *fInterval != 0 {
			errs = append(errs, errors.New("-exec with -hr-url requires -interval=0s"))
		}
	}

	return errors.Join(errs...)
}

func validateRemoteArgs() []error {
	var errs []error

	u, err := url.Parse(*fHRURL)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("-hr-url: %w", err))
	case u.Scheme != "http" && u.Scheme != "https":
		errs = append(errs, fmt.Errorf("-hr-url: scheme must be http or https, got %q", u.Scheme))
	case u.Host == "":
		errs = append(errs, errors.New("-hr-url: missing host"))
	}

	if *fInterval < 0 {
		errs = append(errs, fmt.Errorf("-interval must not be negative, got %s", *fInterval))
	}
	if *fGCP && *fTokenFile != "" {
		errs = append(errs, errors.New("-gcp and -token-file are mutually exclusive"))
	}

	// The token is read before every request, but check the path now so a
	// typo fails at startup instead of on every run.
	if *fTokenFile != "" {
		if _, err := os.Stat(*fTokenFile); err != nil {
			errs = append(errs, fmt.Errorf("-token-file: %w", err))
		}
	}

	return errs
}

// fileFlag returns a flag.Func handler that opens the given path for reading
// and stores the file in dst. It rejects empty paths, repeated flags, and
// anything that is not a regular file.
func fileFlag(dst **os.File) func(string) error {
	return func(path string) error {
		if path == "" {
			return errors.New("path must not be empty")
		}
		if *dst != nil {
			return errors.New("flag specified more than once")
		}

		f, err := openRegular(path)
		if err != nil {
			return err
		}

		*dst = f
		return nil
	}
}

// openRegular opens path for reading and rejects anything that is not a
// regular file.
func openRegular(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	// Stat the opened file rather than the path, so the check applies to
	// the file we will actually read.
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}

	return f, nil
}

func usage() {
	name := filepath.Base(os.Args[0])
	out := flag.CommandLine.Output()

	fmt.Fprintf(out, `Reconcile application access with the HR snapshot and department policy.

Prints a read-only plan by default. Changes are only written to application
state when -apply is given. Use -app for a local JSON file or -app-gcs for a
persistent GCS object. Use -plan-gcs-prefix to save immutable plans in GCS,
then -exec PLAN_ID to apply one after its input hashes are checked.

With -hr-url, the HR snapshot is fetched from a server instead of a file.
The reconciler runs every -interval; use -interval=0s to run once. Use -gcp
for an ID token from the GCP metadata server, or -token-file for a bearer token
file (these authentication options are mutually exclusive).

Usage:
  %[1]s -hr FILE (-app FILE | -app-gcs gs://BUCKET/OBJECT) -policy FILE [-apply]
  %[1]s -hr-url URL [-token-file FILE | -gcp] [-interval DURATION]
      (-app FILE | -app-gcs gs://BUCKET/OBJECT) -policy FILE [-apply]
      ... -plan-gcs-prefix gs://BUCKET/PREFIX
      ... -plan-gcs-prefix gs://BUCKET/PREFIX -exec PLAN_ID

Examples:
  %[1]s -hr hr.json -app app.json -policy policy.json          # show plan
  %[1]s -hr hr.json -app app.json -policy policy.json -apply   # apply plan
  %[1]s -hr hr.json -app app.json -policy policy.json -apply -fail-on=E004
                                     # apply, failing the first write for E004
  %[1]s -hr-url http://hr-server/snapshot -token-file /var/run/secrets/tokens/hr-server \
      -interval 30s -app app.json -policy policy.json
                                     # plan every 30s against the HR server
  %[1]s -hr-url https://hr-server-...run.app/snapshot -gcp -interval=0s \
      -app-gcs gs://bucket/reconciler/app.json -policy policy.json
                                     # one GCP-authenticated plan run with persistent state
  %[1]s -hr-url https://hr-server-...run.app/snapshot -gcp -interval=0s \
      -app-gcs gs://bucket/state/app.json -plan-gcs-prefix gs://bucket/plans
                                     # save an immutable plan and print its ID
  %[1]s -hr-url https://hr-server-...run.app/snapshot -gcp -interval=0s \
      -app-gcs gs://bucket/state/app.json -plan-gcs-prefix gs://bucket/plans \
      -exec 0123456789abcdef0123456789abcdef
                                     # verify current input hashes, then execute that plan

Flags:
`, name)
	flag.PrintDefaults()
}
