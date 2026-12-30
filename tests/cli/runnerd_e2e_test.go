package cli_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/cli"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var (
	compiledGSBinOnce sync.Once
	compiledGSBinPath string
	compiledGSBinErr  error
)

// buildCompiledGSBinary builds the real cmd/gs binary once per test process so
// CLI smoke tests and BYOA agent harness scripts exercise the compiled binary.
func buildCompiledGSBinary(t *testing.T) string {
	t.Helper()
	compiledGSBinOnce.Do(func() {
		repoRoot, err := filepath.Abs("../..")
		if err != nil {
			compiledGSBinErr = err
			return
		}
		tmpDir, err := os.MkdirTemp("", "gitslice-cli-e2e-gs-*")
		if err != nil {
			compiledGSBinErr = err
			return
		}
		binPath := filepath.Join(tmpDir, "gs")
		cmd := exec.Command("go", "build", "-o", binPath, "./cmd/gs")
		cmd.Dir = repoRoot
		out, err := cmd.CombinedOutput()
		if err != nil {
			compiledGSBinErr = fmt.Errorf("go build ./cmd/gs failed: %v\n%s", err, string(out))
			return
		}
		compiledGSBinPath = binPath
	})
	if compiledGSBinErr != nil {
		t.Fatal(compiledGSBinErr)
	}
	return compiledGSBinPath
}

func startRunnerDaemonForTest(t *testing.T, home, dir string, args ...string) (*lockedBuffer, *lockedBuffer, func()) {
	t.Helper()
	stdout := &lockedBuffer{}
	stderr := &lockedBuffer{}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	fullArgs := append([]string{"runner", "start", "--no-auto-upgrade", "--detach-after", "0", "--events-socket", "none"}, args...)
	go func() {
		r := cli.Runner{Home: home, Dir: dir, Stdout: stdout, Stderr: stderr}
		done <- r.Run(ctx, fullArgs)
	}()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			stop()
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Errorf("runner daemon did not stop in time\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
			}
		})
	}
	t.Cleanup(cleanup)
	return stdout, stderr, cleanup
}

func waitForRunnerOnlineByName(t *testing.T, home, workspace, name string) string {
	t.Helper()
	var daemonID string
	waitUntil(t, "runner "+name+" to come online", 20*time.Second, func() bool {
		out, err := runCLIResult(home, workspace, "runner", "status", "--json")
		if err != nil {
			return false
		}
		var listed struct {
			Daemons []struct {
				ID     string `json:"id"`
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"daemons"`
		}
		if json.Unmarshal([]byte(out), &listed) != nil {
			return false
		}
		for _, d := range listed.Daemons {
			if d.Name == name && d.Status == "online" {
				daemonID = d.ID
				return true
			}
		}
		return false
	})
	return daemonID
}

func readWorkflowRunLogsText(t *testing.T, ctx context.Context, wfClient corev1.WorkflowServiceClient, runID string) string {
	t.Helper()
	resp, err := wfClient.ListRunLogs(ctx, &corev1.ListRunLogsRequest{
		RunId: runID,
		Limit: 500,
	})
	if err != nil {
		t.Fatalf("ListRunLogs(%s): %v", runID, err)
	}
	var b strings.Builder
	for _, entry := range resp.GetLogs() {
		b.WriteString(entry.GetChunk())
	}
	return b.String()
}

// TestRunnerdBYOAAgentWritePathsAndRevocationE2E verifies a real `gs runner start`
// executing a BYOA `agent` workflow against a real Postgres server using a local
// custom harness script that runs the real compiled `gs init` with the minted
// ephemeral token, verifies `write_paths` enforcement (PermissionDenied outside,
// success inside), and verifies ephemeral token revocation after run completion.
func TestRunnerdBYOAAgentWritePathsAndRevocationE2E(t *testing.T) {
	gsBin := buildCompiledGSBinary(t)
	t.Setenv("PATH", filepath.Dir(gsBin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GS_INSECURE", "1")
	t.Setenv("GS_NO_UPDATE_CHECK", "1")
	t.Setenv("GS_DISABLE_SELF_UPDATE", "1")

	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	// Seed files inside and outside write_paths, plus a BYOA agent workflow.
	writeWorkspaceFile(t, ws, "acme/payment/src/allowed.txt", "before-allowed\n")
	writeWorkspaceFile(t, ws, "acme/payment/secret/blocked.txt", "before-blocked\n")
	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/workflows/fix-agent.yaml", `version: 2
on: [manual]
slice: acme/payment
runs_on:
  self_hosted: [agent-e2e]
agent:
  harness: custom
  role: writer
  write_paths: ["/acme/payment/src/**"]
  max_changesets: 2
  prompt: "Verify ephemeral token write_paths enforcement"
`)
	runCLI(t, home, ws, "create", "--all", "--message", "seed agent workflow and files")
	runCLI(t, home, ws, "submit")

	waitUntil(t, "workflow catalog to project payment/fix-agent", 15*time.Second, func() bool {
		out, err := runCLIResult(home, ws, "workflow", "ls", "/acme/payment")
		return err == nil && strings.Contains(out, "payment/fix-agent")
	})

	evidenceDir := t.TempDir()
	tokenFile := filepath.Join(evidenceDir, "ephemeral_token.txt")
	outsideOutFile := filepath.Join(evidenceDir, "outside_out.log")
	outsideErrFile := filepath.Join(evidenceDir, "outside_err.txt")
	insideOutFile := filepath.Join(evidenceDir, "inside_out.txt")
	harnessScript := filepath.Join(evidenceDir, "fake_harness.sh")

	scriptBody := fmt.Sprintf(`#!/bin/sh
set -eu

if [ -z "${GS_TOKEN:-}" ]; then
  echo "missing GS_TOKEN" >&2
  exit 11
fi
printf '%%s' "${GS_TOKEN}" > %q

# 1. Run real gs init into a fresh subdir using the minted ephemeral token & isolated GS_CONFIG_DIR.
FRESH_WS="$(mktemp -d)"
trap 'rm -rf "${FRESH_WS}"' EXIT
%q --insecure init acme/payment "${FRESH_WS}"

# 2. Attempt an edit OUTSIDE write_paths ("src/**") -> must fail with PermissionDenied.
printf 'unauthorized edit\n' > "${FRESH_WS}/secret/blocked.txt"
if %q --insecure -C "${FRESH_WS}" create --all --message "outside write_paths" >%q 2>%q; then
  echo "ERROR: expected create outside write_paths to fail" >&2
  cat %q >&2
  exit 12
fi
# Restore blocked.txt to clean state before testing allowed path.
printf 'before-blocked\n' > "${FRESH_WS}/secret/blocked.txt"

# 3. Edit INSIDE write_paths ("src/**") -> must succeed and create a changeset.
printf 'agent-updated-allowed\n' > "${FRESH_WS}/src/allowed.txt"
%q --insecure -C "${FRESH_WS}" create --all --message "inside write_paths" --json >%q
echo "HARNESS_DONE_OK"
`, tokenFile, gsBin, gsBin, outsideOutFile, outsideErrFile, outsideOutFile, gsBin, insideOutFile)

	if err := os.WriteFile(harnessScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	daemonDir := t.TempDir()
	_, runnerStderr, _ := startRunnerDaemonForTest(
		t, home, daemonDir,
		"--account", "acme",
		"--label", "agent-e2e",
		"--name", "agent-e2e-runner",
		"--agent-harness", "custom",
		"--agent-cmd", "/bin/sh "+harnessScript,
	)
	waitForRunnerOnlineByName(t, home, ws, "agent-e2e-runner")

	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(readToken(t, home)), 90*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	wfClient := corev1.NewWorkflowServiceClient(conn)

	trig, err := wfClient.TriggerWorkflow(grpcCtx, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/fix-agent",
	})
	if err != nil || trig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(payment/fix-agent): (%+v, %v)", trig, err)
	}
	runID := trig.GetRun().GetId()

	var finalRun *corev1.WorkflowRun
	waitUntil(t, "agent workflow run to complete", 60*time.Second, func() bool {
		r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: runID})
		if gerr != nil {
			return false
		}
		if r.GetPhase() == "completed" {
			finalRun = r
			return true
		}
		return false
	})
	if finalRun.GetConclusion() != "success" {
		logs := readWorkflowRunLogsText(t, grpcCtx, wfClient, runID)
		t.Fatalf("agent run failed: phase=%s conclusion=%s reason=%q\nlogs:\n%s\nrunner stderr:\n%s",
			finalRun.GetPhase(), finalRun.GetConclusion(), finalRun.GetReason(), logs, runnerStderr.String())
	}

	// Verify outside write_paths failed with PermissionDenied.
	outsideErrBytes, err := os.ReadFile(outsideErrFile)
	if err != nil {
		t.Fatalf("read outside_err.txt: %v", err)
	}
	outsideErrStr := string(outsideErrBytes)
	if !strings.Contains(outsideErrStr, "PermissionDenied") && !strings.Contains(strings.ToLower(outsideErrStr), "write_paths") {
		t.Fatalf("expected PermissionDenied / write_paths error outside allowed glob, got:\n%s", outsideErrStr)
	}

	// Verify inside write_paths succeeded and produced a changeset touching src/allowed.txt.
	insideOutBytes, err := os.ReadFile(insideOutFile)
	if err != nil {
		t.Fatalf("read inside_out.txt: %v", err)
	}
	var created struct {
		ChangesetID string `json:"changeset_id"`
	}
	if err := json.Unmarshal(insideOutBytes, &created); err != nil || created.ChangesetID == "" {
		t.Fatalf("expected JSON with changeset_id from inside create, got err=%v body:\n%s", err, string(insideOutBytes))
	}
	csClient := corev1.NewChangesetServiceClient(conn)
	cs, err := csClient.GetChangeset(grpcCtx, &corev1.GetChangesetRequest{ChangesetId: created.ChangesetID})
	if err != nil {
		t.Fatalf("GetChangeset(%s): %v", created.ChangesetID, err)
	}
	foundAllowed := false
	for _, ps := range cs.GetPatchsets() {
		for _, p := range ps.GetChangedPaths() {
			if p == "/acme/payment/src/allowed.txt" {
				foundAllowed = true
			}
		}
	}
	if !foundAllowed {
		t.Fatalf("changeset %s did not contain /acme/payment/src/allowed.txt: %+v", created.ChangesetID, cs.GetPatchsets())
	}

	// Verify ephemeral token is revoked after run completion.
	ephemeralTokenBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("read ephemeral_token.txt: %v", err)
	}
	ephemeralToken := strings.TrimSpace(string(ephemeralTokenBytes))
	if ephemeralToken == "" {
		t.Fatal("captured ephemeral token is empty")
	}
	authClient := corev1.NewAuthServiceClient(conn)
	waitUntil(t, "ephemeral agent token to be revoked after completion", 15*time.Second, func() bool {
		tokCtx, tokCancel := context.WithTimeout(grpcAuthContext(ephemeralToken), 5*time.Second)
		defer tokCancel()
		_, werr := authClient.GetAuthStatus(tokCtx, &corev1.GetAuthStatusRequest{})
		return status.Code(werr) == codes.Unauthenticated
	})
}

// TestRunnerdArtifactAndCacheHTTPRoundTripE2E verifies a real `gs runner start`
// performing artifact upload/download via the runner bridge -> server
// `/v1/runs/artifacts/...`, user-facing `/v1/artifacts/{run_id}/{name}` download
// after promotion, and `/v1/runs/cache` miss -> save -> hit round-trip across runs.
func TestRunnerdArtifactAndCacheHTTPRoundTripE2E(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/workflows/artifact-cache.yaml", `version: 2
on: [manual]
runs_on:
  self_hosted: [art-cache-e2e]
  host_exec: true
bash:
  checkout: folder
  caches:
    - key: e2e-tool-cache-v1
      paths: [payment/.e2e-cache]
  run: |
    set -eu
    if [ -f .e2e-cache/seed.txt ]; then
      echo "CACHE_STATE=HIT:$(cat .e2e-cache/seed.txt)"
    else
      echo "CACHE_STATE=MISS"
      mkdir -p .e2e-cache
      printf 'cached-payload-99' > .e2e-cache/seed.txt
    fi
    PAYLOAD="artifact-for-${GITSLICE_RUN_ID}"
    curl -fsS -X PUT --data-binary "${PAYLOAD}" "${GITSLICE_BRIDGE_URL}/artifacts/build-report.txt" >/dev/null
    GOT="$(curl -fsS "${GITSLICE_BRIDGE_URL}/artifacts/build-report.txt")"
    test "${GOT}" = "${PAYLOAD}"
    echo "ARTIFACT_BRIDGE_ROUNDTRIP=${GOT}"
`)
	runCLI(t, home, ws, "create", "--all", "--message", "artifact and cache workflow")
	runCLI(t, home, ws, "submit")

	waitUntil(t, "workflow catalog to project payment/artifact-cache", 15*time.Second, func() bool {
		out, err := runCLIResult(home, ws, "workflow", "ls", "/acme/payment")
		return err == nil && strings.Contains(out, "payment/artifact-cache")
	})

	daemonDir := t.TempDir()
	_, runnerStderr, _ := startRunnerDaemonForTest(
		t, home, daemonDir,
		"--account", "acme",
		"--label", "art-cache-e2e",
		"--name", "art-cache-runner",
	)
	waitForRunnerOnlineByName(t, home, ws, "art-cache-runner")

	token := readToken(t, home)
	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(token), 90*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	wfClient := corev1.NewWorkflowServiceClient(conn)

	triggerAndWait := func(label string) (*corev1.WorkflowRun, string) {
		trig, err := wfClient.TriggerWorkflow(grpcCtx, &corev1.TriggerWorkflowRequest{
			Account:    "acme",
			WorkflowId: "payment/artifact-cache",
		})
		if err != nil || trig.GetRun() == nil {
			t.Fatalf("TriggerWorkflow(%s): (%+v, %v)", label, trig, err)
		}
		runID := trig.GetRun().GetId()
		var done *corev1.WorkflowRun
		waitUntil(t, label+" to complete", 45*time.Second, func() bool {
			r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: runID})
			if gerr != nil {
				return false
			}
			if r.GetPhase() == "completed" {
				done = r
				return true
			}
			return false
		})
		logs := readWorkflowRunLogsText(t, grpcCtx, wfClient, runID)
		if done.GetConclusion() != "success" {
			t.Fatalf("%s failed: conclusion=%s reason=%q\nlogs:\n%s\nrunner stderr:\n%s",
				label, done.GetConclusion(), done.GetReason(), logs, runnerStderr.String())
		}
		return done, logs
	}

	// Run 1: cache miss + artifact upload/download round-trip + cache writeback.
	run1, logs1 := triggerAndWait("run 1 (cache miss)")
	if !strings.Contains(logs1, "CACHE_STATE=MISS") {
		t.Fatalf("run 1 expected CACHE_STATE=MISS, got:\n%s", logs1)
	}
	wantArt1 := "artifact-for-" + run1.GetId()
	if !strings.Contains(logs1, "ARTIFACT_BRIDGE_ROUNDTRIP="+wantArt1) {
		t.Fatalf("run 1 missing artifact bridge roundtrip %q, got:\n%s", wantArt1, logs1)
	}

	// Verify artifact was promoted and is downloadable via user-facing HTTP /v1/artifacts/{run_id}/{name}.
	artsResp, err := wfClient.ListRunArtifacts(grpcCtx, &corev1.ListRunArtifactsRequest{RunId: run1.GetId()})
	if err != nil || len(artsResp.GetArtifacts()) != 1 || artsResp.GetArtifacts()[0].GetName() != "build-report.txt" {
		t.Fatalf("ListRunArtifacts(%s) = (%+v, %v)", run1.GetId(), artsResp, err)
	}
	req, err := http.NewRequestWithContext(grpcCtx, http.MethodGet, "http://"+ts.httpAddr+"/v1/artifacts/"+run1.GetId()+"/build-report.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/artifacts: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != wantArt1 {
		t.Fatalf("GET /v1/artifacts status=%d body=%q, want 200 %q", resp.StatusCode, string(body), wantArt1)
	}

	// Wait until async runnerd cache writeback persists the cache row in Postgres.
	db, err := sql.Open("pgx", ts.databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	waitUntil(t, "workflow cache e2e-tool-cache-v1 to be persisted", 15*time.Second, func() bool {
		var count int
		if qerr := db.QueryRow(`SELECT COUNT(*) FROM workflow_caches WHERE cache_key = 'e2e-tool-cache-v1'`).Scan(&count); qerr != nil {
			return false
		}
		return count >= 1
	})

	// Run 2: runnerd restores cache via GET /v1/runs/cache -> exact cache hit!
	_, logs2 := triggerAndWait("run 2 (cache hit)")
	if !strings.Contains(logs2, "workflow cache hit (exact, key=e2e-tool-cache-v1") {
		t.Fatalf("run 2 expected runnerd exact cache hit log, got:\n%s", logs2)
	}
	if !strings.Contains(logs2, "CACHE_STATE=HIT:cached-payload-99") {
		t.Fatalf("run 2 expected restored cache content, got:\n%s", logs2)
	}
}

// TestRunnerdMidRunCancelAndServerRestartRecoveryE2E verifies:
//  1. Mid-run cancellation kills the running process on runnerd and records canceled conclusion.
//  2. When the server restarts (ts.restart) mid-run, runnerd reconnects, flushes
//     buffered outbox logs/completion for the in-flight run, and continues accepting new runs.
func TestRunnerdMidRunCancelAndServerRestartRecoveryE2E(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")

	gateDir := t.TempDir()
	cancelStarted := filepath.Join(gateDir, "cancel.started")
	restartStarted := filepath.Join(gateDir, "restart.started")
	restartRelease := filepath.Join(gateDir, "restart.release")

	writeWorkspaceFile(t, ws, "acme/payment/.gitslice/workflows/gated-task.yaml", `version: 2
on: [manual]
inputs:
  mode:
    type: string
    required: true
runs_on:
  self_hosted: [recovery-e2e]
  host_exec: true
bash:
  checkout: folder
  run: |
    set -eu
    if [ "${INPUT_MODE}" = "cancel" ]; then
      touch `+cancelStarted+`
      echo "CANCEL_TASK_STARTED"
      sleep 60
      echo "SHOULD_NOT_REACH"
    elif [ "${INPUT_MODE}" = "restart" ]; then
      touch `+restartStarted+`
      echo "RESTART_TASK_STARTED"
      i=0
      while [ ! -f `+restartRelease+` ] && [ "$i" -lt 300 ]; do
        sleep 0.1
        i=$((i + 1))
      done
      test -f `+restartRelease+`
      echo "AFTER_RESTART_OK"
    else
      echo "POST_RESTART_QUICK_OK"
    fi
`)
	runCLI(t, home, ws, "create", "--all", "--message", "gated task workflow")
	runCLI(t, home, ws, "submit")

	waitUntil(t, "workflow catalog to project payment/gated-task", 15*time.Second, func() bool {
		out, err := runCLIResult(home, ws, "workflow", "ls", "/acme/payment")
		return err == nil && strings.Contains(out, "payment/gated-task")
	})

	daemonDir := t.TempDir()
	_, runnerStderr, _ := startRunnerDaemonForTest(
		t, home, daemonDir,
		"--account", "acme",
		"--label", "recovery-e2e",
		"--name", "recovery-e2e-runner",
	)
	waitForRunnerOnlineByName(t, home, ws, "recovery-e2e-runner")

	token := readToken(t, home)
	grpcCtx, cancel := context.WithTimeout(grpcAuthContext(token), 120*time.Second)
	defer cancel()
	conn := dialTestGRPC(t, ts.addr)
	defer conn.Close()
	wfClient := corev1.NewWorkflowServiceClient(conn)

	// 1. Mid-run cancel.
	cancelTrig, err := wfClient.TriggerWorkflow(grpcCtx, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/gated-task",
		Inputs:     map[string]string{"mode": "cancel"},
	})
	if err != nil || cancelTrig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(cancel): (%+v, %v)", cancelTrig, err)
	}
	cancelRunID := cancelTrig.GetRun().GetId()
	waitUntil(t, "cancel task to start executing on runnerd", 30*time.Second, func() bool {
		_, serr := os.Stat(cancelStarted)
		return serr == nil
	})
	cancelStart := time.Now()
	if _, err := wfClient.CancelRun(grpcCtx, &corev1.CancelRunRequest{
		RunId:  cancelRunID,
		Reason: "e2e_mid_run_cancel",
	}); err != nil {
		t.Fatalf("CancelRun(%s): %v", cancelRunID, err)
	}
	waitUntil(t, "canceled run to conclude", 20*time.Second, func() bool {
		r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: cancelRunID})
		return gerr == nil && r.GetPhase() == "completed" && r.GetConclusion() == "canceled"
	})
	if elapsed := time.Since(cancelStart); elapsed > 20*time.Second {
		t.Fatalf("mid-run cancel took too long: %s", elapsed)
	}

	// 2. Server restart while a run is actively in flight on runnerd.
	restartTrig, err := wfClient.TriggerWorkflow(grpcCtx, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/gated-task",
		Inputs:     map[string]string{"mode": "restart"},
	})
	if err != nil || restartTrig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(restart): (%+v, %v)", restartTrig, err)
	}
	restartRunID := restartTrig.GetRun().GetId()
	waitUntil(t, "restart task to enter running phase", 30*time.Second, func() bool {
		if _, serr := os.Stat(restartStarted); serr != nil {
			return false
		}
		r, gerr := wfClient.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: restartRunID})
		return gerr == nil && r.GetPhase() == "running"
	})

	// Restart the real Postgres-backed server while the job is running!
	ts.restart(t)

	// Re-dial gRPC after server restart.
	conn2 := dialTestGRPC(t, ts.addr)
	defer conn2.Close()
	wfClient2 := corev1.NewWorkflowServiceClient(conn2)

	// Release the in-flight job; runnerd reconnects and flushes buffered outbox updates.
	if err := os.WriteFile(restartRelease, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var restartFinal *corev1.WorkflowRun
	waitUntil(t, "in-flight run to complete after server restart", 45*time.Second, func() bool {
		r, gerr := wfClient2.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: restartRunID})
		if gerr != nil {
			return false
		}
		if r.GetPhase() == "completed" {
			restartFinal = r
			return true
		}
		return false
	})
	if restartFinal.GetConclusion() != "success" {
		logs := readWorkflowRunLogsText(t, grpcCtx, wfClient2, restartRunID)
		t.Fatalf("in-flight run after restart failed: conclusion=%s reason=%q\nlogs:\n%s\nrunner stderr:\n%s",
			restartFinal.GetConclusion(), restartFinal.GetReason(), logs, runnerStderr.String())
	}
	if logs := readWorkflowRunLogsText(t, grpcCtx, wfClient2, restartRunID); !strings.Contains(logs, "AFTER_RESTART_OK") {
		t.Fatalf("expected AFTER_RESTART_OK in logs after restart recovery, got:\n%s", logs)
	}

	// Verify the reconnected runner also claims and completes a fresh post-restart run.
	quickTrig, err := wfClient2.TriggerWorkflow(grpcCtx, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: "payment/gated-task",
		Inputs:     map[string]string{"mode": "quick"},
	})
	if err != nil || quickTrig.GetRun() == nil {
		t.Fatalf("TriggerWorkflow(quick post-restart): (%+v, %v)", quickTrig, err)
	}
	quickRunID := quickTrig.GetRun().GetId()
	waitUntil(t, "post-restart quick run to succeed", 30*time.Second, func() bool {
		r, gerr := wfClient2.GetRun(grpcCtx, &corev1.GetRunRequest{RunId: quickRunID})
		return gerr == nil && r.GetPhase() == "completed" && r.GetConclusion() == "success"
	})
}
