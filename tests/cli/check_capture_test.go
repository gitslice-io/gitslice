package cli_test

import (
	"strings"
	"testing"
)

func TestChangesetCaptureBundlesChecksForSubmitGate(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	// Land a folder-level required check in acme/payment/.gitslice/config.yaml.
	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/config.yaml", strings.TrimSpace(`
version: 2
checks:
  check:
    required: true
    runs_on:
      self_hosted: [local-ci]
      host_exec: true
    run: "true"
`)+"\n")
	runCLI(t, home, workspace, "create", "--all", "--message", "add required check", "--submit")
	runCLI(t, home, workspace, "sync")

	// Local capture runs host check and prints summary; in v2, host-only local
	// attestations do NOT bypass server submit gates (invariant C8), so submit
	// remains blocked until a runner completes or an account admin overrides.
	writeWorkspaceFile(t, workspace, "acme/payment/capture_check_pass.go", "package payment\nconst CaptureCheckPass = true\n")
	capture := runCLI(t, home, workspace, "cs", "capture", "--title", "capture check pass")
	if !strings.Contains(capture, "check payment/check: passed") {
		t.Fatalf("capture output missing passing check summary:\n%s", capture)
	}
	_, stderr := runCLIFails(t, home, workspace, "cs", "submit", "--watch-timeout", "1s")
	if !strings.Contains(stderr, `required check "payment/check"`) {
		t.Fatalf("submit stderr should still enforce required check under v2 C8:\n%s", stderr)
	}
	// Account admin can explicitly override the required check on submit.
	runCLI(t, home, workspace, "cs", "submit", "--override-check", "payment/check", "--override-reason", "verified locally")
}
