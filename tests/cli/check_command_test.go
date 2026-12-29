package cli_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli"
)

// TestCheckCommandsAndFailingSubmitTail covers fb_d155: a submit blocked by a
// failing required check prints the end of its log, `gs workflow runs|logs|rerun`
// work by workflow/check name, and `gs rpc call` works against v2 WorkflowService.
func TestCheckCommandsAndFailingSubmitTail(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "200ms")
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")
	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/config.yaml",
		"version: 2\nchecks:\n  unit:\n    required: true\n    runs_on:\n      self_hosted: [check-cmd-ci]\n      host_exec: true\n    run: \"echo first-line; echo check-log-marker; exit 1\"\n")
	runCLI(t, home, workspace, "create", "--message", "checks", "--all", "--submit")

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		r := cli.Runner{Home: home, Dir: t.TempDir(), Stdout: &lockedBuffer{}, Stderr: &lockedBuffer{}}
		done <- r.Run(ctx, []string{"runner", "start", "--name", "check-cmd-ci"})
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the runner did not stop")
		}
	}()
	var listed struct {
		Daemons []struct {
			ID string `json:"id"`
		} `json:"daemons"`
	}
	waitUntil(t, "the runner to come online", 20*time.Second, func() bool {
		return json.Unmarshal([]byte(runCLI(t, home, workspace, "runner", "status", "--json")), &listed) == nil && len(listed.Daemons) == 1
	})
	runCLI(t, home, workspace, "slice", "set-runner", "acme/payment", listed.Daemons[0].ID)

	writeWorkspaceFile(t, workspace, "acme/payment/a.go", "package payment\n")
	_, stderr := runCLIFails(t, home, workspace, "create", "--all", "--message", "failing", "--submit", "--watch-timeout", "60s")
	if !strings.Contains(stderr, "last lines of payment/unit") || !strings.Contains(stderr, "check-log-marker") {
		t.Fatalf("a blocked submit should show the failing check's log:\n%s", stderr)
	}

	state := workspaceState(t, workspace)
	var runs string
	waitUntil(t, "the workflow run to settle as failed", 10*time.Second, func() bool {
		runs = runCLI(t, home, workspace, "workflow", "runs", "--changeset", state.CurrentChangesetID)
		return (strings.Contains(runs, "failure") || strings.Contains(runs, "failed")) && strings.Contains(runs, "payment/unit") && strings.Contains(runs, "wrun_")
	})
	if logs := runCLI(t, home, workspace, "workflow", "logs", "unit"); !strings.Contains(logs, "first-line") || !strings.Contains(logs, "check-log-marker") {
		t.Fatalf("gs workflow logs unit =\n%s", logs)
	}
	if tail := runCLI(t, home, workspace, "workflow", "logs", "payment/unit", "--tail", "1"); strings.Contains(tail, "first-line") {
		t.Fatalf("gs workflow logs --tail 1 =\n%s", tail)
	}
	listResp := runCLI(t, home, workspace, "rpc", "call", "gitslice.core.v1.WorkflowService/ListRuns", `{"changeset_id":"`+state.CurrentChangesetID+`"}`)
	var wfRuns struct {
		Runs []struct {
			ID string `json:"id"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(listResp), &wfRuns); err != nil || len(wfRuns.Runs) != 1 {
		t.Fatalf("WorkflowService/ListRuns: %+v %v\nraw:\n%s", wfRuns, err, listResp)
	}
	logResp := runCLI(t, home, workspace, "rpc", "call", "gitslice.core.v1.WorkflowService/ListRunLogs", `{"run_id":"`+wfRuns.Runs[0].ID+`"}`)
	if !strings.Contains(logResp, "check-log-marker") {
		t.Fatalf("gs rpc call WorkflowService/ListRunLogs =\n%s", logResp)
	}
	if rerun := runCLI(t, home, workspace, "workflow", "rerun", "unit"); !strings.Contains(rerun, "rerunning payment/unit") {
		t.Fatalf("gs workflow rerun =\n%s", rerun)
	}
}
