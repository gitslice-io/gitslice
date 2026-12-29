package rpc_test

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server"
)

// TestRPCTriggerDispatchE2E runs a v2 worker workflow through the real
// dispatcher (workers/workflow-dispatch, under wrangler dev) as a Dynamic Worker.
// It needs pnpm, the dispatcher's node_modules, and the internet (httpbin.org),
// so it runs only with GITSLICE_TRIGGER_E2E=1.
func TestRPCTriggerDispatchE2E(t *testing.T) {
	t.Parallel()
	if os.Getenv("GITSLICE_TRIGGER_E2E") != "1" {
		t.Skip("set GITSLICE_TRIGGER_E2E=1 to run the dispatcher end to end")
	}
	_, file, _, _ := runtime.Caller(0)
	dispatchDir := filepath.Join(filepath.Dir(file), "..", "..", "..", "workers", "workflow-dispatch")
	dispatchAddr := freeAddr(t)
	dispatchURL := "http://" + dispatchAddr
	const secret = "e2e-dispatch-secret"

	ts := startRPCServerWith(t, func(cfg *server.Config) {
		cfg.Integrations.WorkflowDispatchURL = dispatchURL
		cfg.Integrations.WorkflowDispatchSecret = secret
	})
	port := dispatchAddr[strings.LastIndex(dispatchAddr, ":")+1:]
	wrangler := exec.Command("pnpm", "exec", "wrangler", "dev", "--port", port, "--ip", "127.0.0.1",
		"--var", "DISPATCH_SECRET:"+secret, "--var", "GITSLICE_API:http://"+ts.addr)
	wrangler.Dir = dispatchDir
	wrangler.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	logFile, err := os.CreateTemp(t.TempDir(), "wrangler-*.log")
	if err != nil {
		t.Fatal(err)
	}
	wrangler.Stdout, wrangler.Stderr = logFile, logFile
	if err := wrangler.Start(); err != nil {
		t.Fatalf("start wrangler dev: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-wrangler.Process.Pid, syscall.SIGTERM)
		_ = wrangler.Wait()
		if t.Failed() {
			data, _ := os.ReadFile(logFile.Name())
			t.Logf("wrangler dev log:\n%s", data)
		}
	})
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := http.Get(dispatchURL + "/")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("wrangler dev did not start")
		}
		time.Sleep(500 * time.Millisecond)
	}

	token := ts.loginViaGRPC(t, "alice")
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	ctx := grpcAuthContext(token)
	clients := newTestCoreClients(conn)
	workflowClient := corev1.NewWorkflowServiceClient(conn)
	checkClient := corev1.NewCheckServiceClient(conn)
	if _, err := corev1.NewSecretServiceClient(conn).CreateSecret(ctx, &corev1.CreateSecretRequest{
		Account: "acme", Name: "CI_TOKEN", Value: "e2e-s3cret-value", Scope: &corev1.SecretScope{Paths: []string{"/acme/payment"}},
	}); err != nil {
		t.Fatal(err)
	}
	submitDirectFile(t, ctx, clients, "/acme/payment/.gitslice/scripts/ci.js", `
export default {
  async onEvent(event, gs) {
    console.log("event", event.event);
    await gs.checks.report("ci", { status: "passed", summary: "from worker" });
  },
};
`, "script")
	submitDirectFile(t, ctx, clients, "/acme/payment/.gitslice/workflows/ci.yaml", `
version: 2
on:
  changeset:
    paths: ["**/*.go"]
checks:
  ci:
    required: true
    from: explicit
secrets: [CI_TOKEN]
network: [httpbin.org]
runs_on: hosted
worker:
  entry: .gitslice/scripts/ci.js
`, "workflow")

	changesetID, patchsetID := createDirectPatchset(t, ctx, clients, "/acme/payment/e2e/main.go", "package e2e\n", "e2e change")
	var run *corev1.WorkflowRun
	deadline = time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := workflowClient.ListRuns(ctx, &corev1.ListRunsRequest{ChangesetId: changesetID, PatchsetId: patchsetID})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range runs.GetRuns() {
			if r.GetWorkflowId() == "payment/ci" {
				run = r
			}
		}
		if run != nil && run.GetPhase() == "completed" {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if run == nil || run.GetPhase() != "completed" || run.GetConclusion() != "success" {
		t.Fatalf("run = %v, want completed/success", run)
	}
	logs, err := workflowClient.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: run.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, l := range logs.GetLogs() {
		text.WriteString(l.GetChunk())
	}
	if strings.Contains(text.String(), "e2e-s3cret-value") {
		t.Fatal("the secret value is in the logs")
	}
	checks, err := checkClient.ListChecks(ctx, &corev1.ListChecksRequest{ChangesetId: changesetID, PatchsetId: patchsetID})
	if err != nil || len(checks.GetChecks()) != 1 || checks.GetChecks()[0].GetStatus() != "passed" {
		t.Fatalf("checks = %v, %v", checks, err)
	}
}
