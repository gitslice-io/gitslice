package cli_test

import (
	"strings"
	"testing"
)

func TestChangesetCaptureBundlesChecksForSubmitGate(t *testing.T) {
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	// Land a folder-level required check in acme/payment/.gitslice/checks.yaml.
	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/checks.yaml", strings.TrimSpace(`
version: 1
checks:
  check:
    required: true
    run: "true"
`)+"\n")
	runCLI(t, home, workspace, "create", "--all", "--message", "add required check", "--submit")
	runCLI(t, home, workspace, "sync")

	writeWorkspaceFile(t, workspace, "acme/payment/capture_check_pass.go", "package payment\nconst CaptureCheckPass = true\n")
	capture := runCLI(t, home, workspace, "cs", "capture", "--title", "capture check pass")
	if !strings.Contains(capture, "check acme/payment/check: passed") {
		t.Fatalf("capture output missing passing check summary:\n%s", capture)
	}
	runCLI(t, home, workspace, "cs", "submit")

	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/checks.yaml", strings.TrimSpace(`
version: 1
checks:
  check:
    required: true
    run: "false"
`)+"\n")
	writeWorkspaceFile(t, workspace, "acme/payment/capture_check_fail.go", "package payment\nconst CaptureCheckFail = true\n")
	capture = runCLI(t, home, workspace, "cs", "capture", "--title", "capture check fail")
	if !strings.Contains(capture, "check acme/payment/check: failed") {
		t.Fatalf("capture output missing failing check summary:\n%s", capture)
	}
	_, stderr := runCLIFails(t, home, workspace, "cs", "submit")
	if !strings.Contains(stderr, `required check "payment/check" is failing`) {
		t.Fatalf("submit stderr missing failing required check:\n%s", stderr)
	}
}
