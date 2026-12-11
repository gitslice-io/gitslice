package auto

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
	"gitslice.io/gitslice/cli/internal/workspace"
	"gitslice.io/gitslice/contracts/checks"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type ciTestApp struct {
	localCIStubAppWithIO
	wsCfg      workspace.Config
	jsonOutput any
}

func (a *ciTestApp) ReadWorkspaceConfig() (workspace.Config, error) {
	return a.wsCfg, nil
}

func (a *ciTestApp) WriteJSONOutput(_ clibase.Options, v any) error {
	a.jsonOutput = v
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = a.Stdout().Write(raw)
	return err
}

func TestRunCILogsSelectionTailAndJSON(t *testing.T) {
	wsRoot := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wsRoot, ".gs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".gs", "slice.json"), []byte(`{"account":"acme","slice":"web","included_paths":["/acme/web"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	app := &ciTestApp{
		localCIStubAppWithIO: localCIStubAppWithIO{
			localCIStubApp: localCIStubApp{home: wsRoot},
			cwd:            wsRoot,
			stdout:         &stdout,
			stderr:         &stderr,
		},
		wsCfg: workspace.Config{Account: "acme", Slice: "web", IncludedPaths: []string{"/acme/web"}},
	}

	// Missing cache returns structured error.
	if err := RunCILogs(app, clibase.Options{Format: "text"}, "", false, 0); !clibase.IsUserErrorCode(err, "local_ci_logs_not_found") {
		t.Fatalf("expected local_ci_logs_not_found, got %v", err)
	}

	if err := SaveLocalCICache(wsRoot, "sha256:fp1", []WorkspaceCheckResult{
		{Name: "web/lint", Status: "passed", ExitCode: 0, Log: "lint ok\n", Runtime: "container"},
		{Name: "web/build", Status: "failed", ExitCode: 1, Log: "line1\nline2\nline3\nERR boom\n", Runtime: "container"},
	}); err != nil {
		t.Fatalf("SaveLocalCICache: %v", err)
	}

	// Default shows only failed check logs when a check failed.
	stdout.Reset()
	if err := RunCILogs(app, clibase.Options{Format: "text"}, "", false, 0); err != nil {
		t.Fatalf("RunCILogs(default): %v", err)
	}
	if strings.Contains(stdout.String(), "lint ok") || !strings.Contains(stdout.String(), "ERR boom") {
		t.Fatalf("default output = %q, want only failed web/build log", stdout.String())
	}

	// --all includes passed checks with headers.
	stdout.Reset()
	if err := RunCILogs(app, clibase.Options{Format: "text"}, "", true, 0); err != nil {
		t.Fatalf("RunCILogs(--all): %v", err)
	}
	if !strings.Contains(stdout.String(), "=== web/lint (passed) ===") || !strings.Contains(stdout.String(), "=== web/build (failed) ===") {
		t.Fatalf("--all output = %q, want headers for both checks", stdout.String())
	}

	// Short name + --tail 2 returns last 2 lines.
	stdout.Reset()
	if err := RunCILogs(app, clibase.Options{Format: "text"}, "build", false, 2); err != nil {
		t.Fatalf("RunCILogs(build --tail 2): %v", err)
	}
	if strings.TrimSpace(stdout.String()) != "line3\nERR boom" {
		t.Fatalf("tail output = %q, want %q", stdout.String(), "line3\nERR boom")
	}

	// --json emits CILogsOutput.
	stdout.Reset()
	if err := RunCILogs(app, clibase.Options{Format: "json"}, "web/build", false, 0); err != nil {
		t.Fatalf("RunCILogs(--json): %v", err)
	}
	out, ok := app.jsonOutput.(CILogsOutput)
	if !ok || len(out.Runs) != 1 || out.Runs[0].Name != "web/build" || out.Runs[0].ExitCode != 1 {
		t.Fatalf("unexpected json output: %+v", app.jsonOutput)
	}
}

func TestPrintCIFailureLogTailAndVerbose(t *testing.T) {
	var lines []string
	for i := 1; i <= 80; i++ {
		lines = append(lines, fmt.Sprintf("log-line-%02d", i))
	}
	result := WorkspaceCheckResult{
		Name:   "web/build",
		Status: "failed",
		Log:    strings.Join(lines, "\n") + "\n",
	}

	var stdout bytes.Buffer
	app := &localCIStubAppWithIO{stdout: &stdout}

	// Default truncates to last 60 lines with gs ci logs hint.
	printCIFailureLog(app, clibase.Options{Format: "text"}, result)
	got := stdout.String()
	if !strings.Contains(got, `run "gs ci logs web/build" for full log`) {
		t.Fatalf("expected gs ci logs hint, got:\n%s", got)
	}
	if strings.Contains(got, "log-line-01") || !strings.Contains(got, "log-line-21") || !strings.Contains(got, "log-line-80") {
		t.Fatalf("unexpected tail window:\n%s", got)
	}

	// --verbose prints full log.
	stdout.Reset()
	printCIFailureLog(app, clibase.Options{Format: "text", Verbose: true}, result)
	if !strings.Contains(stdout.String(), "log-line-01") || !strings.Contains(stdout.String(), "log-line-80") {
		t.Fatalf("expected full log under --verbose")
	}
}

func TestApplyLocalCheckResourcesPrecedence(t *testing.T) {
	origNumCPU := hostNumCPU
	t.Cleanup(func() { hostNumCPU = origNumCPU })

	// 16-core host caps default local CPUs at 8.
	hostNumCPU = func() int { return 16 }
	spec := checks.CheckSpec{Name: "web/build", Image: "node:22", Run: "pnpm build"}
	applyLocalCheckResources(&spec, workspace.UserConfig{}, CIOptions{})
	if spec.CPUs != "8" {
		t.Fatalf("16-core default CPUs = %q, want 8", spec.CPUs)
	}

	// 4-core host defaults to 4.
	hostNumCPU = func() int { return 4 }
	spec = checks.CheckSpec{Name: "web/build", Image: "node:22", Run: "pnpm build"}
	applyLocalCheckResources(&spec, workspace.UserConfig{}, CIOptions{})
	if spec.CPUs != "4" {
		t.Fatalf("4-core default CPUs = %q, want 4", spec.CPUs)
	}

	// Spec CPUs preserved when no config/flag override.
	spec = checks.CheckSpec{Name: "web/build", Image: "node:22", Run: "pnpm build", CPUs: "3"}
	applyLocalCheckResources(&spec, workspace.UserConfig{}, CIOptions{})
	if spec.CPUs != "3" {
		t.Fatalf("spec CPUs = %q, want 3", spec.CPUs)
	}

	// User config overrides spec, CLI flag overrides user config.
	cfg := workspace.UserConfig{LocalCICPUs: "6", LocalCIMemory: "8g"}
	applyLocalCheckResources(&spec, cfg, CIOptions{})
	if spec.CPUs != "6" || spec.Memory != "8g" {
		t.Fatalf("config override = (%q, %q), want (6, 8g)", spec.CPUs, spec.Memory)
	}
	applyLocalCheckResources(&spec, cfg, CIOptions{CPUs: "2", Memory: "2g"})
	if spec.CPUs != "2" || spec.Memory != "2g" {
		t.Fatalf("flag override = (%q, %q), want (2, 2g)", spec.CPUs, spec.Memory)
	}

	// Invalid CLI flags fail validation.
	if err := (CIOptions{CPUs: "not-a-number"}).Validate(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for bad --cpus, got %v", err)
	}
	if err := (CIOptions{Memory: "bogus"}).Validate(); !clibase.IsUserErrorCode(err, "invalid_args") {
		t.Fatalf("expected invalid_args for bad --memory, got %v", err)
	}
}

func TestRunCIPrintsFailureTailAndLiveProgress(t *testing.T) {
	t.Setenv("GITSLICE_CHECKS_REQUIRE_CONTAINER", "")
	wsRoot := t.TempDir()
	mustWrite := func(rel, body string) {
		t.Helper()
		full := filepath.Join(wsRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(".gs/slice.json", `{"account":"acme","slice":"app","included_paths":["/acme/app"],"base_commit_id":"sha256:base1"}`)
	mustWrite("acme/app/.gitslice/automations.yaml", `version: 1
automations:
  fail-check:
    on: [changeset.created]
    action:
      bash:
        run: |
          echo "compiling module"
          echo "ERROR: broken symbol" >&2
          exit 1
`)
	mustWrite("acme/app/main.txt", "hello\n")

	var stdout, stderr bytes.Buffer
	app := &ciTestApp{
		localCIStubAppWithIO: localCIStubAppWithIO{
			localCIStubApp: localCIStubApp{home: wsRoot},
			cwd:            wsRoot,
			stdout:         &stdout,
			stderr:         &stderr,
		},
		wsCfg: workspace.Config{Account: "acme", Slice: "app", IncludedPaths: []string{"/acme/app"}, BaseCommitID: "sha256:base1"},
	}
	deps := Deps{
		WorkspaceSnapshotEdits: func(context.Context, workspace.Config) ([]*corev1.FileEdit, error) {
			return []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/main.txt", ContentHash: "sha256:111"}}, nil
		},
	}

	err := RunCIWithOptions(app, deps, context.Background(), clibase.Options{Format: "text"}, CIOptions{})
	if !clibase.IsUserErrorCode(err, "ci_failed") {
		t.Fatalf("expected ci_failed, got %v", err)
	}
	if !strings.Contains(stderr.String(), "running app/fail-check...") {
		t.Fatalf("stderr = %q, want live progress line", stderr.String())
	}
	if !strings.Contains(stdout.String(), "ERROR: broken symbol") {
		t.Fatalf("stdout = %q, want failure log tail", stdout.String())
	}

	// Saved log should be retrievable via RunCILogs even for host-mode check.
	stdout.Reset()
	if err := RunCILogs(app, clibase.Options{Format: "text"}, "", false, 0); err != nil {
		t.Fatalf("RunCILogs after host failure: %v", err)
	}
	if !strings.Contains(stdout.String(), "compiling module") || !strings.Contains(stdout.String(), "ERROR: broken symbol") {
		t.Fatalf("RunCILogs output = %q, want full saved output", stdout.String())
	}
}
