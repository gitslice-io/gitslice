package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli/internal/checkexec"
	"gitslice.io/gitslice/contracts/checks"
	"gitslice.io/gitslice/contracts/secretmask"
)

func TestClaimRunnerJobDecodesStage4SliceFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/automation-runner/claim" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"run_id": "arun_bound_1",
			"run_token": "tok_1",
			"action": "agent",
			"account": "acme",
			"automation_id": "ops/deploy-checkout",
			"folder": "/acme/ops",
			"event_kind": "push",
			"commit_id": "sha256:evt111",
			"definition_commit_id": "sha256:evt111",
			"pinned_commit_id": "sha256:evt111",
			"target_ref": "refs/accounts/acme/main",
			"target_slice_id": "sl_checkout",
			"target_slice_handle": "acme/checkout",
			"target_slice_version": 4,
			"checkout_layout": "account_relative",
			"checkout_prefixes": ["/acme/services/checkout", "/acme/lib/payments"],
			"checkout_scope_hash": "sha256:scope999",
			"working_dir": "services/checkout",
			"agent": {
				"harness": "claude",
				"slice": "acme/checkout",
				"role": "contributor",
				"prompt": "deploy",
				"gs_token": "gs_ephem_1",
				"pinned_commit_id": "sha256:evt111"
			}
		}`))
	}))
	defer srv.Close()

	job, _, err := claimRunnerJob(context.Background(), srv.Client(), srv.URL, "1.0.0", "tok", []string{"acme"}, "", []string{"prod"}, []string{"claude"}, "host")
	if err != nil {
		t.Fatalf("claimRunnerJob: %v", err)
	}
	if job == nil {
		t.Fatal("expected non-nil job")
	}
	if job.CheckoutLayout != "account_relative" {
		t.Fatalf("CheckoutLayout = %q, want account_relative", job.CheckoutLayout)
	}
	if job.PinnedCommitID != "sha256:evt111" {
		t.Fatalf("PinnedCommitID = %q, want sha256:evt111", job.PinnedCommitID)
	}
	if job.TargetSliceID != "sl_checkout" || job.TargetSliceHandle != "acme/checkout" || job.TargetSliceVersion != 4 {
		t.Fatalf("target slice mismatch: id=%q handle=%q ver=%d", job.TargetSliceID, job.TargetSliceHandle, job.TargetSliceVersion)
	}
	if job.CheckoutScopeHash != "sha256:scope999" || len(job.CheckoutPrefixes) != 2 {
		t.Fatalf("checkout scope mismatch: hash=%q prefixes=%v", job.CheckoutScopeHash, job.CheckoutPrefixes)
	}
	if job.Agent == nil || job.Agent.PinnedCommitID != "sha256:evt111" {
		t.Fatalf("agent.PinnedCommitID = %+v, want sha256:evt111", job.Agent)
	}
}

func TestResolveRunnerWorkDirAccountRelativeAndUnbound(t *testing.T) {
	workRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workRoot, "services", "checkout"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("account_relative default root ignores disjoint defining folder", func(t *testing.T) {
		got, err := resolveRunnerWorkDir(workRoot, &runnerClaimJob{
			Account:        "acme",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			WorkingDir:     "",
		})
		if err != nil {
			t.Fatalf("resolveRunnerWorkDir: %v", err)
		}
		if got != workRoot {
			t.Fatalf("got %q, want %q", got, workRoot)
		}
		if _, err := os.Stat(filepath.Join(workRoot, "ops")); !os.IsNotExist(err) {
			t.Fatalf("disjoint defining folder ops/ must not exist, stat err=%v", err)
		}
	})

	t.Run("account_relative explicit working_dir relative or leading slash", func(t *testing.T) {
		for _, wd := range []string{"services/checkout", "/services/checkout", "./services/checkout"} {
			got, err := resolveRunnerWorkDir(workRoot, &runnerClaimJob{
				Account:        "acme",
				Folder:         "/acme/ops",
				CheckoutLayout: "account_relative",
				WorkingDir:     wd,
			})
			if err != nil {
				t.Fatalf("resolveRunnerWorkDir(%q): %v", wd, err)
			}
			want := filepath.Join(workRoot, "services", "checkout")
			if got != want {
				t.Fatalf("wd=%q: got %q, want %q", wd, got, want)
			}
		}
	})

	t.Run("account_relative rejects traversal attempts", func(t *testing.T) {
		badDirs := []string{
			"..",
			"../outside",
			"/../outside",
			"///../outside",
			"services/../../outside",
			"services/../checkout",
			`services\..\outside`,
			"services\x00checkout",
		}
		for _, wd := range badDirs {
			if got, err := resolveRunnerWorkDir(workRoot, &runnerClaimJob{
				Account:        "acme",
				Folder:         "/acme/ops",
				CheckoutLayout: "account_relative",
				WorkingDir:     wd,
			}); err == nil {
				t.Fatalf("expected error for traversal working_dir %q, got %q", wd, got)
			}
		}
	})

	t.Run("account_relative rejects symlink escaping workspace root", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires unix permissions")
		}
		outside := t.TempDir()
		linkPath := filepath.Join(workRoot, "escape-link")
		if err := os.Symlink(outside, linkPath); err != nil {
			t.Fatal(err)
		}
		if got, err := resolveRunnerWorkDir(workRoot, &runnerClaimJob{
			Account:        "acme",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			WorkingDir:     "escape-link/sub",
		}); err == nil {
			t.Fatalf("expected symlink escape error, got %q", got)
		}
	})

	t.Run("unbound layout preserves defining folder behavior", func(t *testing.T) {
		got, err := resolveRunnerWorkDir(workRoot, &runnerClaimJob{
			Account:        "acme",
			Folder:         "/acme/ops",
			CheckoutLayout: "",
			WorkingDir:     "scripts",
		})
		if err != nil {
			t.Fatalf("resolveRunnerWorkDir unbound: %v", err)
		}
		want := filepath.Join(workRoot, "ops", "scripts")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestExecuteRunnerJobAccountRelativeHostAndTraversal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script test")
	}

	t.Run("host execution uses workspace root and does not create disjoint defining folder", func(t *testing.T) {
		var mu sync.Mutex
		var logLines []string
		var finishOutcome string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			switch r.URL.Path {
			case "/gitslice.core.v1.AutomationRunService/AppendRunLog":
				mu.Lock()
				if raw, ok := payload["lines"].([]any); ok {
					for _, item := range raw {
						if m, ok := item.(map[string]any); ok {
							if txt, ok := m["text"].(string); ok {
								logLines = append(logLines, txt)
							}
						}
					}
				}
				mu.Unlock()
			case "/gitslice.core.v1.AutomationRunService/FinishRun":
				mu.Lock()
				finishOutcome, _ = payload["outcome"].(string)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		job := &runnerClaimJob{
			RunID:             "arun_host_bound_1",
			RunToken:          "tok_host_bound_1",
			Account:           "acme",
			AutomationID:      "ops/deploy-checkout",
			Folder:            "/acme/ops",
			EventKind:         "push",
			PinnedCommitID:    "sha256:pin123",
			TargetSliceHandle: "acme/checkout",
			Checkout:          "none",
			CheckoutLayout:    "account_relative",
			WorkingDir:        "",
			Script:            `echo "PWD_BASE=$(basename "$PWD")"; echo "OPS_EXISTS=$(test -e ops && echo yes || echo no)"; echo "COMMIT=$GITSLICE_COMMIT"; echo "PIN=$GITSLICE_PINNED_COMMIT"; echo "SLICE=$GITSLICE_TARGET_SLICE"`,
		}
		if err := executeRunnerJob(context.Background(), srv.Client(), srv.URL, job); err != nil {
			t.Fatalf("executeRunnerJob: %v", err)
		}

		mu.Lock()
		gotOutcome := finishOutcome
		joined := strings.Join(logLines, "\n")
		mu.Unlock()
		if gotOutcome != "succeeded" {
			t.Fatalf("outcome = %q, want succeeded (logs=%s)", gotOutcome, joined)
		}
		for _, want := range []string{
			"PWD_BASE=work",
			"OPS_EXISTS=no",
			"COMMIT=sha256:pin123",
			"PIN=sha256:pin123",
			"SLICE=acme/checkout",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected %q in logs:\n%s", want, joined)
			}
		}
	})

	t.Run("host execution rejects traversal working_dir and reports errored FinishRun", func(t *testing.T) {
		var mu sync.Mutex
		var finishOutcome, finishErr string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if r.URL.Path == "/gitslice.core.v1.AutomationRunService/FinishRun" {
				mu.Lock()
				finishOutcome, _ = payload["outcome"].(string)
				finishErr, _ = payload["error"].(string)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		defer srv.Close()

		job := &runnerClaimJob{
			RunID:          "arun_host_escape_1",
			RunToken:       "tok_host_escape_1",
			Account:        "acme",
			AutomationID:   "ops/deploy-checkout",
			Folder:         "/acme/ops",
			Checkout:       "none",
			CheckoutLayout: "account_relative",
			WorkingDir:     "../escape",
			Script:         "echo should-not-run",
		}
		err := executeRunnerJob(context.Background(), srv.Client(), srv.URL, job)
		if err == nil || !strings.Contains(err.Error(), "escapes workspace root") {
			t.Fatalf("expected traversal error, got %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if finishOutcome != "errored" || !strings.Contains(finishErr, "escapes workspace root") {
			t.Fatalf("FinishRun outcome=%q error=%q, want errored with escapes workspace root", finishOutcome, finishErr)
		}
	})
}

func TestExecuteContainerRunnerJobAccountRelativeAndUnbound(t *testing.T) {
	newFinishServer := func(t *testing.T) (*httptest.Server, *string, *string) {
		t.Helper()
		var mu sync.Mutex
		var outcome, errText string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if r.URL.Path == "/gitslice.core.v1.AutomationRunService/FinishRun" {
				mu.Lock()
				outcome, _ = payload["outcome"].(string)
				errText, _ = payload["error"].(string)
				mu.Unlock()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		}))
		t.Cleanup(srv.Close)
		return srv, &outcome, &errText
	}

	t.Run("account_relative uses account root instead of disjoint defining folder", func(t *testing.T) {
		srv, _, _ := newFinishServer(t)
		var captured checks.CheckSpec
		orig := checkexecRun
		t.Cleanup(func() { checkexecRun = orig })
		checkexecRun = func(_ context.Context, _ string, spec checks.CheckSpec) (checkexec.Result, error) {
			captured = spec
			return checkexec.Result{Status: "passed"}, nil
		}

		job := &runnerClaimJob{
			RunID:             "arun_ctr_bound_1",
			RunToken:          "tok_ctr_bound_1",
			Account:           "acme",
			AutomationID:      "ops/deploy-checkout",
			Folder:            "/acme/ops",
			PinnedCommitID:    "sha256:pin456",
			TargetSliceHandle: "acme/checkout",
			CheckoutLayout:    "account_relative",
			WorkingDir:        "services/checkout",
			Image:             "alpine:3.20",
			Build:             &checks.Build{Context: "services/checkout", Dockerfile: "Dockerfile"},
			Script:            "echo ok",
		}
		if err := executeContainerRunnerJob(context.Background(), srv.Client(), srv.URL, t.TempDir(), job, time.Minute, secretmask.New(nil)); err != nil {
			t.Fatalf("executeContainerRunnerJob: %v", err)
		}
		if captured.WorkingDir != "/services/checkout" {
			t.Fatalf("spec.WorkingDir = %q, want /services/checkout", captured.WorkingDir)
		}
		if captured.Build == nil || captured.Build.ContextDir != "/services/checkout" {
			t.Fatalf("spec.Build.ContextDir = %+v, want /services/checkout", captured.Build)
		}
		if captured.Env["GITSLICE_COMMIT"] != "sha256:pin456" || captured.Env["GITSLICE_TARGET_SLICE"] != "acme/checkout" {
			t.Fatalf("unexpected container env: %v", captured.Env)
		}
	})

	t.Run("account_relative with empty working_dir defaults to workspace root /", func(t *testing.T) {
		srv, _, _ := newFinishServer(t)
		var captured checks.CheckSpec
		orig := checkexecRun
		t.Cleanup(func() { checkexecRun = orig })
		checkexecRun = func(_ context.Context, _ string, spec checks.CheckSpec) (checkexec.Result, error) {
			captured = spec
			return checkexec.Result{Status: "passed"}, nil
		}

		job := &runnerClaimJob{
			RunID:          "arun_ctr_bound_root",
			RunToken:       "tok_ctr_bound_root",
			Account:        "acme",
			AutomationID:   "ops/deploy-checkout",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			WorkingDir:     "",
			Image:          "alpine:3.20",
			Script:         "echo ok",
		}
		if err := executeContainerRunnerJob(context.Background(), srv.Client(), srv.URL, t.TempDir(), job, time.Minute, secretmask.New(nil)); err != nil {
			t.Fatalf("executeContainerRunnerJob: %v", err)
		}
		if captured.WorkingDir != "/" {
			t.Fatalf("spec.WorkingDir = %q, want /", captured.WorkingDir)
		}
	})

	t.Run("account_relative rejects traversal working_dir and build.context in container jobs", func(t *testing.T) {
		srv, outcome, errText := newFinishServer(t)
		orig := checkexecRun
		t.Cleanup(func() { checkexecRun = orig })
		checkexecRun = func(_ context.Context, _ string, _ checks.CheckSpec) (checkexec.Result, error) {
			t.Fatal("checkexecRun must not be called on traversal")
			return checkexec.Result{}, nil
		}

		job := &runnerClaimJob{
			RunID:          "arun_ctr_escape",
			RunToken:       "tok_ctr_escape",
			Account:        "acme",
			AutomationID:   "ops/deploy-checkout",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			WorkingDir:     "../etc",
			Image:          "alpine:3.20",
			Script:         "echo nope",
		}
		if err := executeContainerRunnerJob(context.Background(), srv.Client(), srv.URL, t.TempDir(), job, time.Minute, secretmask.New(nil)); err == nil {
			t.Fatal("expected traversal error")
		}
		if *outcome != "errored" || !strings.Contains(*errText, "escapes workspace root") {
			t.Fatalf("FinishRun outcome=%q err=%q", *outcome, *errText)
		}

		job2 := &runnerClaimJob{
			RunID:          "arun_ctr_ctx_escape",
			RunToken:       "tok_ctr_ctx_escape",
			Account:        "acme",
			AutomationID:   "ops/deploy-checkout",
			Folder:         "/acme/ops",
			CheckoutLayout: "account_relative",
			Build:          &checks.Build{Context: "../outside", Dockerfile: "Dockerfile"},
			Script:         "echo nope",
		}
		if err := executeContainerRunnerJob(context.Background(), srv.Client(), srv.URL, t.TempDir(), job2, time.Minute, secretmask.New(nil)); err == nil {
			t.Fatal("expected build.context traversal error")
		}
	})

	t.Run("unbound container job keeps defining folder working directory", func(t *testing.T) {
		srv, _, _ := newFinishServer(t)
		var captured checks.CheckSpec
		orig := checkexecRun
		t.Cleanup(func() { checkexecRun = orig })
		checkexecRun = func(_ context.Context, _ string, spec checks.CheckSpec) (checkexec.Result, error) {
			captured = spec
			return checkexec.Result{Status: "passed"}, nil
		}

		job := &runnerClaimJob{
			RunID:          "arun_ctr_unbound",
			RunToken:       "tok_ctr_unbound",
			Account:        "acme",
			AutomationID:   "ops/check",
			Folder:         "/acme/ops",
			CheckoutLayout: "",
			Image:          "alpine:3.20",
			Script:         "echo ok",
		}
		if err := executeContainerRunnerJob(context.Background(), srv.Client(), srv.URL, t.TempDir(), job, time.Minute, secretmask.New(nil)); err != nil {
			t.Fatalf("executeContainerRunnerJob: %v", err)
		}
		if captured.WorkingDir != "/ops" {
			t.Fatalf("spec.WorkingDir = %q, want /ops", captured.WorkingDir)
		}
	})
}
