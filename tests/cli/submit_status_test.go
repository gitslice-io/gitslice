package cli_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestSubmitStatusFollowsChecks: a submit blocked by a required check records
// why; overriding the check clears the block, and gs submit waits for a check
// that passes/overrides while it waits.
func TestSubmitStatusFollowsChecks(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home, workspace := t.TempDir(), t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")
	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/config.yaml", "version: 2\nchecks:\n  check:\n    required: true\n    runs_on: pool\n    container:\n      image: alpine\n    run: \"true\"\n")
	runCLI(t, home, workspace, "create", "--all", "--message", "add required check", "--submit")
	runCLI(t, home, workspace, "sync")

	type statusOutput struct {
		ChangesetID string `json:"changeset_id"`
		Status      string `json:"status"`
		Reason      string `json:"submit_blocked_reason"`
	}
	status := func(dir string) statusOutput {
		t.Helper()
		var out statusOutput
		if err := json.Unmarshal([]byte(runCLI(t, home, dir, "cs", "status", "--json")), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	writeWorkspaceFile(t, workspace, "acme/payment/gated.go", "package payment\nconst Gated = 1\n")
	runCLIFails(t, home, workspace, "create", "--all", "--message", "gated", "--submit", "--watch-timeout", "1s")
	first := status(workspace)
	if !strings.Contains(first.Reason, `required check "payment/check"`) {
		t.Fatalf("blocked reason = %q", first.Reason)
	}
	// Non-override external report against workflow-owned check is rejected (C2).
	if _, stderr := runCLIFails(t, home, workspace, "cs", "check", first.ChangesetID, "payment/check", "--status", "pass"); !strings.Contains(strings.ToLower(stderr), "owned") && !strings.Contains(strings.ToLower(stderr), "permission") {
		t.Fatalf("expected non-override report on workflow-owned check to fail, stderr = %q", stderr)
	}
	// Admin override satisfies the required check and allows submit.
	runCLI(t, home, workspace, "cs", "check", first.ChangesetID, "payment/check", "--override", "--reason", "verified")
	runCLI(t, home, workspace, "submit", first.ChangesetID)
	if got := status(workspace).Status; got != "submitted" {
		t.Fatalf("status = %q, want submitted", got)
	}

	// gs submit waits for a required check that has not reported yet.
	second := t.TempDir()
	runCLI(t, home, second, "workspace", "init", "acme/payment")
	writeWorkspaceFile(t, second, "acme/payment/later.go", "package payment\nconst Later = 1\n")
	runCLI(t, home, second, "create", "--all", "--message", "later")
	pending := status(second)
	reported := make(chan error, 1)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		_, err := runCLIResult(home, second, "cs", "check", pending.ChangesetID, "payment/check", "--override", "--reason", "verified")
		reported <- err
	}()
	stdout, stderr := runCLIStreams(t, home, second, "submit", pending.ChangesetID, "--watch-timeout", "60s")
	if err := <-reported; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stderr, `waiting for required check "payment/check" to pass...`) || !strings.Contains(stdout, "submitted") {
		t.Fatalf("submit:\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
}
