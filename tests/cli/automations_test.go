package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestTriggerCommands lists workflows and runs through `gs workflow` / `gs wf`.
func TestTriggerCommands(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	payment := t.TempDir()
	loginTestCLI(t, ts, home, payment)
	runCLI(t, home, payment, "workspace", "init", "acme/payment")

	if out := runCLI(t, home, payment, "workflow", "ls", "/acme/payment"); !strings.Contains(out, "no workflows apply at /acme/payment") {
		t.Fatalf("workflow ls with none = %q", out)
	}
	wfDir := workspaceDiskPath(payment, "acme/payment/.gitslice/workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "hello.yaml"), []byte(`version: 2
on: [manual, push]
paths: ["**/*.go"]
inputs:
  reason:
    type: string
    required: false
http:
  url: https://hooks.example.com/hello
`), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, home, payment, "create", "--all", "--message", "workflows")
	runCLI(t, home, payment, "submit")

	// Wait for workflow projector to publish payment/hello into the catalog.
	var lsOut string
	waitUntil(t, "workflow catalog to project payment/hello", 15*time.Second, func() bool {
		lsOut = runCLI(t, home, payment, "workflow", "ls", "/acme/payment")
		return strings.Contains(lsOut, "payment/hello")
	})
	if !strings.Contains(lsOut, "http") {
		t.Fatalf("workflow ls = %q", lsOut)
	}
	// From inside the workspace (both root and folder), the workspace folder is the default.
	if out := runCLI(t, home, payment, "wf", "ls"); !strings.Contains(out, "payment/hello") {
		t.Fatalf("wf ls at workspace root = %q", out)
	}
	if out := runCLI(t, home, workspaceDiskPath(payment, "acme/payment"), "wf", "ls"); !strings.Contains(out, "payment/hello") {
		t.Fatalf("wf ls in the workspace = %q", out)
	}
	// Inside the workspace, gs workflow run resolves the workspace's account and unqualified workflow name.
	out := runCLI(t, home, payment, "workflow", "run", "hello", "--input", "reason=test")
	if !strings.Contains(out, "wrun_") {
		t.Fatalf("workflow run unqualified = %q", out)
	}
	var runID string
	for _, field := range strings.Fields(out) {
		if strings.HasPrefix(field, "wrun_") {
			runID = field
			break
		}
	}
	if runID == "" {
		t.Fatalf("could not parse wrun_ ID from %q", out)
	}
	if out := runCLI(t, home, payment, "workflow", "runs"); !strings.Contains(out, runID) || !strings.Contains(out, "payment/hello") {
		t.Fatalf("workflow runs without --account = %q", out)
	}
	if out := runCLI(t, home, payment, "workflow", "runs", "--workflow", "hello"); !strings.Contains(out, runID) || !strings.Contains(out, "payment/hello") {
		t.Fatalf("workflow runs --workflow unqualified = %q", out)
	}
	if out := runCLI(t, home, payment, "workflow", "show", runID); !strings.Contains(out, "event:") || !strings.Contains(out, "manual") {
		t.Fatalf("workflow show = %q", out)
	}
	_, stderr := runCLIFails(t, home, payment, "workflow", "run", "payment/missing", "--account", "acme")
	if !strings.Contains(strings.ToLower(stderr), "not found") && !strings.Contains(strings.ToLower(stderr), "missing") {
		t.Fatalf("workflow run of a missing workflow: %s", stderr)
	}
}

func TestReusableTemplatesAndPipelinesCLI(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	wfDir := workspaceDiskPath(ws, "acme/payment/.gitslice/workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmplDir := workspaceDiskPath(ws, "acme/payment/templates")
	if err := os.MkdirAll(tmplDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmplDir, "notify-template.yaml"), []byte(`version: 2
kind: template
description: Reusable webhook notifier
inputs:
  channel: { type: string, required: true }
  env: { type: choice, options: [staging, prod], default: staging }
http:
  url: https://hooks.example.com/notify/${{ inputs.channel }}?env=${{ inputs.env }}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "notify-ops.yaml"), []byte(`version: 2
on: [manual]
uses: //acme/payment/templates/notify-template
with:
  channel: ops
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "release-pipe.yaml"), []byte(`version: 2
on: [manual]
steps:
  - id: first
    uses: //acme/payment/templates/notify-template
    with:
      channel: build
  - id: second
    if: always
    http:
      url: https://hooks.example.com/done
`), 0o644); err != nil {
		t.Fatal(err)
	}
	runCLI(t, home, ws, "create", "--all", "--message", "reusable and pipeline")
	runCLI(t, home, ws, "submit")

	// gs workflow ls shows both workflows once projected.
	var lsOut string
	waitUntil(t, "workflow catalog to project notify-ops and release-pipe", 15*time.Second, func() bool {
		lsOut = runCLI(t, home, ws, "workflow", "ls", "/acme/payment")
		return strings.Contains(lsOut, "payment/notify-ops") && strings.Contains(lsOut, "payment/release-pipe")
	})

	// gs workflow inspect resolves the standalone v2 template YAML and displays its inputs.
	inspectOut := runCLI(t, home, ws, "workflow", "inspect", "//acme/payment/templates/notify-template")
	for _, want := range []string{
		"template:",
		"channel (string)",
		"env (choice)",
	} {
		if !strings.Contains(inspectOut, want) {
			t.Fatalf("workflow inspect missing %q:\n%s", want, inspectOut)
		}
	}

	// gs workflow run on uses caller accepts inherited unbound input (env=prod).
	runOut := runCLI(t, home, ws, "workflow", "run", "notify-ops", "-i", "env=prod")
	if !strings.Contains(runOut, "wrun_") {
		t.Fatalf("workflow run notify-ops = %q", runOut)
	}

	// gs workflow run on pipeline starts parent run; gs workflow show prints pipeline details.
	pipeOut := runCLI(t, home, ws, "workflow", "run", "release-pipe")
	var pipeRunID string
	for _, field := range strings.Fields(pipeOut) {
		if strings.HasPrefix(field, "wrun_") {
			pipeRunID = field
			break
		}
	}
	if pipeRunID == "" {
		t.Fatalf("workflow run release-pipe = %q", pipeOut)
	}
	showPipe := runCLI(t, home, ws, "workflow", "show", pipeRunID)
	if !strings.Contains(showPipe, "payment/release-pipe") || !strings.Contains(showPipe, "steps") {
		t.Fatalf("workflow show pipeline run = %q", showPipe)
	}
}
