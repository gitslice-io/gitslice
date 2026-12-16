package cli_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/cli"
)

func TestPartialStackSubmitThenSyncAdvancesOpenChildrenWithoutDetach(t *testing.T) {
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	writeWorkspaceFile(t, workspace, "acme/payment/step1.go", "package payment\nconst Step1 = 1\n")
	runCLI(t, home, workspace, "create", "-m", "step 1", "--all")
	c1ID := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/step2.go", "package payment\nconst Step2 = 2\n")
	runCLI(t, home, workspace, "create", "-m", "step 2", "--all")
	c2ID := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/step3.go", "package payment\nconst Step3 = 3\n")
	runCLI(t, home, workspace, "create", "-m", "step 3", "--all")
	c3ID := workspaceState(t, workspace).CurrentChangesetID

	// Switch down to root c1 and submit only c1.
	runCLI(t, home, workspace, "bottom")
	if got := workspaceState(t, workspace).CurrentChangesetID; got != c1ID {
		t.Fatalf("bottom CurrentChangesetID = %q, want %q", got, c1ID)
	}
	runCLI(t, home, workspace, "submit")

	// Now run gs sync: c2 and c3 should automatically advance onto c1's landed
	// commit without requiring gs detach, and active changeset should advance to c2!
	runCLI(t, home, workspace, "sync")
	afterSync := workspaceState(t, workspace)
	if afterSync.CurrentChangesetID != c2ID {
		t.Fatalf("after gs sync CurrentChangesetID = %q, want %q", afterSync.CurrentChangesetID, c2ID)
	}
	assertWorkspaceFile(t, workspace, "acme/payment/step1.go", "package payment\nconst Step1 = 1\n")
	assertWorkspaceFile(t, workspace, "acme/payment/step2.go", "package payment\nconst Step2 = 2\n")

	// gs status and gs top should work cleanly with zero workspace_base_mismatch.
	runCLI(t, home, workspace, "status")
	runCLI(t, home, workspace, "top")
	if got := workspaceState(t, workspace).CurrentChangesetID; got != c3ID {
		t.Fatalf("top CurrentChangesetID = %q, want %q", got, c3ID)
	}
	assertWorkspaceFile(t, workspace, "acme/payment/step3.go", "package payment\nconst Step3 = 3\n")
}

func TestMultiChangesetSubmitLandsFullPathAndReusesPassingChecks(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "150ms")
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	counterFile := filepath.Join(t.TempDir(), "ci_invocations.log")
	autoYAML := "version: 1\nautomations:\n  unit:\n    on: [changeset.created, changeset.updated]\n    required: true\n    action:\n      bash:\n        run: \"echo run >> " + counterFile + "\"\n"
	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/automations.yaml", autoYAML)
	runCLI(t, home, workspace, "create", "-m", "add required check", "--all", "--submit")

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		r := cli.Runner{Home: home, Dir: t.TempDir(), Stdout: &lockedBuffer{}, Stderr: &lockedBuffer{}}
		done <- r.Run(ctx, []string{"runner", "start", "--name", "stack-reuse-ci"})
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("CI daemon did not stop")
		}
	}()

	var listed struct {
		Daemons []struct {
			ID string `json:"id"`
		} `json:"daemons"`
	}
	waitUntil(t, "CI daemon online", 20*time.Second, func() bool {
		return json.Unmarshal([]byte(runCLI(t, home, workspace, "runner", "status", "--json")), &listed) == nil && len(listed.Daemons) == 1
	})
	runCLI(t, home, workspace, "slice", "set-runner", "acme/payment", listed.Daemons[0].ID)

	// Build a 3-entry stack C1 -> C2 -> C3.
	writeWorkspaceFile(t, workspace, "acme/payment/p1.go", "package payment\nconst P1 = 1\n")
	runCLI(t, home, workspace, "create", "-m", "part 1", "--all")
	c1ID := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/p2.go", "package payment\nconst P2 = 2\n")
	runCLI(t, home, workspace, "create", "-m", "part 2", "--all")
	c2ID := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/p3.go", "package payment\nconst P3 = 3\n")
	runCLI(t, home, workspace, "create", "-m", "part 3", "--all")
	c3ID := workspaceState(t, workspace).CurrentChangesetID

	// Wait for all 3 initial patchsets to pass their CI check (3 invocations total).
	for _, csID := range []string{c1ID, c2ID, c3ID} {
		waitUntil(t, "initial check pass for "+csID, 20*time.Second, func() bool {
			out := runCLI(t, home, workspace, "auto", "runs", "--changeset", csID)
			return strings.Contains(out, "succeeded")
		})
	}
	beforeBytes, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(beforeBytes)), "\n")); got != 3 {
		t.Fatalf("CI invocations before stack submit = %d, want 3", got)
	}

	// Submit from C3: C1, C2, and C3 must all land in one gs submit without
	// mid-stack path base conflict, and C2/C3 must reuse their passing checks!
	submitOut := runCLI(t, home, workspace, "submit", "--json")
	var submitRes struct {
		Status  string `json:"status"`
		Results []struct {
			ChangesetID string `json:"changeset_id"`
			Status      string `json:"status"`
		} `json:"results"`
	}
	if err := json.Unmarshal([]byte(submitOut), &submitRes); err != nil {
		t.Fatalf("unmarshal submit output: %v\n%s", err, submitOut)
	}
	if submitRes.Status != "submitted" || len(submitRes.Results) != 3 {
		t.Fatalf("unexpected multi-changeset submit output: %+v", submitRes)
	}

	afterBytes, err := os.ReadFile(counterFile)
	if err != nil {
		t.Fatalf("read counter file after submit: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(string(afterBytes)), "\n")); got != 3 {
		t.Fatalf("CI invocations after stack submit = %d, want 3 (checks should be reused across tree-identical restacks)", got)
	}

	verify := t.TempDir()
	runCLI(t, home, verify, "workspace", "init", "acme/payment")
	assertWorkspaceFile(t, verify, "acme/payment/p1.go", "package payment\nconst P1 = 1\n")
	assertWorkspaceFile(t, verify, "acme/payment/p2.go", "package payment\nconst P2 = 2\n")
	assertWorkspaceFile(t, verify, "acme/payment/p3.go", "package payment\nconst P3 = 3\n")
}

func TestStackMoveSwapBeforeReorderAndFlagAliases(t *testing.T) {
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	writeWorkspaceFile(t, workspace, "acme/payment/a.go", "package payment\nconst A = 1\n")
	runCLI(t, home, workspace, "create", "-m", "entry A", "--all")
	csA := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/b.go", "package payment\nconst B = 2\n")
	runCLI(t, home, workspace, "create", "-m", "entry B", "--all")
	csB := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/c.go", "package payment\nconst C = 3\n")
	runCLI(t, home, workspace, "create", "-m", "entry C", "--all")
	csC := workspaceState(t, workspace).CurrentChangesetID

	stackIDs := func() []string {
		t.Helper()
		var out struct {
			Changesets []struct {
				ChangesetID string `json:"changeset_id"`
			} `json:"changesets"`
		}
		raw := runCLI(t, home, workspace, "deps", "--json")
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("deps --json: %v\n%s", err, raw)
		}
		ids := make([]string, 0, len(out.Changesets))
		for _, item := range out.Changesets {
			ids = append(ids, item.ChangesetID)
		}
		return ids
	}

	// Currently at C: A -> B -> C. Move C --down => A -> C -> B.
	runCLI(t, home, workspace, "move", "--down")
	if got := stackIDs(); strings.Join(got, ",") != strings.Join([]string{csA, csC, csB}, ",") {
		t.Fatalf("after move --down order = %v, want [%s %s %s]", got, csA, csC, csB)
	}
	// Move C --up => A -> B -> C again.
	runCLI(t, home, workspace, "move", "--up")
	if got := stackIDs(); strings.Join(got, ",") != strings.Join([]string{csA, csB, csC}, ",") {
		t.Fatalf("after move --up order = %v, want [%s %s %s]", got, csA, csB, csC)
	}
	// Move C --before A => C -> A -> B (root swap!).
	runCLI(t, home, workspace, "move", csC, "--before", csA)
	if got := stackIDs(); strings.Join(got, ",") != strings.Join([]string{csC, csA, csB}, ",") {
		t.Fatalf("after move --before root order = %v, want [%s %s %s]", got, csC, csA, csB)
	}
	// Reorder back to B -> C -> A via gs reorder!
	runCLI(t, home, workspace, "reorder", csB, csC, csA)
	if got := stackIDs(); strings.Join(got, ",") != strings.Join([]string{csB, csC, csA}, ",") {
		t.Fatalf("after gs reorder order = %v, want [%s %s %s]", got, csB, csC, csA)
	}

	// Test -m shorthand on gs insert and --title alias on gs detach!
	runCLI(t, home, workspace, "switch", csC)
	if err := os.Remove(workspaceDiskPath(workspace, "acme/payment/c.go")); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, workspace, "acme/payment/mid.go", "package payment\nconst Mid = 9\n")
	runCLI(t, home, workspace, "insert", "--base", csB, "-m", "inserted with -m")
	csMid := workspaceState(t, workspace).CurrentChangesetID
	if got := stackIDs(); strings.Join(got, ",") != strings.Join([]string{csB, csMid, csC, csA}, ",") {
		t.Fatalf("after gs insert -m order = %v, want [%s %s %s %s]", got, csB, csMid, csC, csA)
	}

	detachOut := runCLI(t, home, workspace, "detach", csA, "--title", "detached with --title", "--json")
	if !strings.Contains(detachOut, csA) {
		t.Fatalf("unexpected detach --title output:\n%s", detachOut)
	}
}

func TestGuidedRestackContinueBottomUpConflictResolution(t *testing.T) {
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	writeWorkspaceFile(t, workspace, "acme/payment/calc.go", "package payment\nconst Calc = 1\n")
	runCLI(t, home, workspace, "create", "-m", "base calc", "--all")
	cs1 := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/calc.go", "package payment\nconst Calc = 2\n")
	runCLI(t, home, workspace, "create", "-m", "middle calc", "--all")
	cs2 := workspaceState(t, workspace).CurrentChangesetID

	writeWorkspaceFile(t, workspace, "acme/payment/extra.go", "package payment\nconst Extra = 3\n")
	runCLI(t, home, workspace, "create", "-m", "top extra", "--all")
	cs3 := workspaceState(t, workspace).CurrentChangesetID

	// Modify cs1 with --no-update-dependents so cs2 conflicts when gs restack runs.
	runCLI(t, home, workspace, "switch", cs1)
	writeWorkspaceFile(t, workspace, "acme/payment/calc.go", "package payment\nconst Calc = 10\n")
	runCLI(t, home, workspace, "modify", "--all", "--no-update-dependents")

	restackOut := runCLI(t, home, workspace, "restack")
	if !strings.Contains(restackOut, "gs restack --continue") {
		t.Fatalf("expected gs restack --continue guidance, got:\n%s", restackOut)
	}
	if got := workspaceState(t, workspace).CurrentChangesetID; got != cs2 {
		t.Fatalf("restack did not switch to conflicted cs2: got %q, want %q", got, cs2)
	}

	// Running gs restack --continue before removing conflict markers must fail cleanly.
	_, errOut := runCLIFails(t, home, workspace, "restack", "--continue")
	if !strings.Contains(errOut, "conflict markers remain") {
		t.Fatalf("expected unresolved_conflicts error before editing markers, got:\n%s", errOut)
	}

	// Resolve conflict in calc.go and run gs restack --continue: uploads cs2 and restacks cs3!
	writeWorkspaceFile(t, workspace, "acme/payment/calc.go", "package payment\nconst Calc = 20\n")
	contOut := runCLI(t, home, workspace, "restack", "--continue")
	if !strings.Contains(contOut, "restack complete") || !strings.Contains(contOut, cs3) {
		t.Fatalf("expected restack --continue to restack cs3 and complete, got:\n%s", contOut)
	}

	runCLI(t, home, workspace, "switch", cs3)
	assertWorkspaceFile(t, workspace, "acme/payment/calc.go", "package payment\nconst Calc = 20\n")
	assertWorkspaceFile(t, workspace, "acme/payment/extra.go", "package payment\nconst Extra = 3\n")
}

func TestSubmitReportsAlreadyFailedCheckLogAndFastFailsOnFolderRequiredCheck(t *testing.T) {
	t.Setenv("GITSLICE_RUNNER_POLL_INTERVAL", "150ms")
	ts := startTestServer(t)
	home := t.TempDir()
	workspace := t.TempDir()
	loginTestCLI(t, ts, home, workspace)
	runCLI(t, home, workspace, "workspace", "init", "acme/payment")

	// Two folder-level required checks: fast-failer exits 1 immediately with a
	// distinctive log line; slow-check sleeps 8s so fast-fail proves we did not
	// wait for slow-check to finish.
	autoYAML := strings.Join([]string{
		"version: 1",
		"automations:",
		"  fast-failer:",
		"    on: [changeset.created, changeset.updated]",
		"    required: true",
		"    action:",
		"      bash:",
		"        run: \"echo inline-failure-diagnostic-line; exit 1\"",
		"  z-slow-check:",
		"    on: [changeset.created, changeset.updated]",
		"    required: true",
		"    action:",
		"      bash:",
		"        run: \"sleep 8\"",
		"",
	}, "\n")
	writeWorkspaceFile(t, workspace, "acme/payment/.gitslice/automations.yaml", autoYAML)
	runCLI(t, home, workspace, "create", "-m", "folder required checks", "--all", "--submit")

	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		r := cli.Runner{Home: home, Dir: t.TempDir(), Stdout: &lockedBuffer{}, Stderr: &lockedBuffer{}}
		done <- r.Run(ctx, []string{"runner", "start", "--name", "fast-fail-ci", "--concurrency", "2"})
	}()
	defer func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("CI daemon did not stop")
		}
	}()

	var listed struct {
		Daemons []struct {
			ID string `json:"id"`
		} `json:"daemons"`
	}
	waitUntil(t, "CI daemon online", 20*time.Second, func() bool {
		return json.Unmarshal([]byte(runCLI(t, home, workspace, "runner", "status", "--json")), &listed) == nil && len(listed.Daemons) == 1
	})
	runCLI(t, home, workspace, "slice", "set-runner", "acme/payment", listed.Daemons[0].ID)

	// 1. Fast-fail while z-slow-check is still running: create --submit should
	// abort as soon as fast-failer fails (< 6s, well under z-slow-check's 8s) and
	// print inline-failure-diagnostic-line on stderr even with --json!
	writeWorkspaceFile(t, workspace, "acme/payment/broken.go", "package payment\nconst Broken = true\n")
	start := time.Now()
	_, stderr := runCLIFails(t, home, workspace, "create", "-m", "broken change", "--all", "--submit", "--json", "--watch-timeout", "30s")
	if elapsed := time.Since(start); elapsed >= 7500*time.Millisecond {
		t.Fatalf("expected fast-fail before 8s slow check finished, took %s\nstderr:\n%s", elapsed, stderr)
	}
	if !strings.Contains(stderr, "inline-failure-diagnostic-line") {
		t.Fatalf("expected inline failing check log tail on stderr even with --json:\n%s", stderr)
	}

	// 2. Direct gs submit <cs> when the required check has ALREADY failed must
	// also print the inline failure log tail on stderr!
	csID := workspaceState(t, workspace).CurrentChangesetID
	_, directStderr := runCLIFails(t, home, workspace, "submit", csID)
	if !strings.Contains(directStderr, "inline-failure-diagnostic-line") {
		t.Fatalf("expected direct gs submit <cs> on already-failed check to inline log tail:\n%s", directStderr)
	}
}

func TestStackedModifySyncAfterAncestorLandsWithoutDeadlock(t *testing.T) {
	t.Parallel()
	ts := startTestServer(t)
	home := t.TempDir()
	ws := t.TempDir()
	other := t.TempDir()
	loginTestCLI(t, ts, home, ws)
	runCLI(t, home, ws, "workspace", "init", "acme/payment")
	runCLI(t, home, other, "workspace", "init", "acme/payment")

	// Case 1: 3-level stack c1 -> c2 -> c3; c1 lands while checked out on c3
	// with uncommitted local edits. gs sync hints gs modify --sync, and
	// gs modify --sync must capture local edits and restack without deadlocking
	// on workspace_base_mismatch.
	writeWorkspaceFile(t, ws, "acme/payment/s1.go", "package payment\nconst S1 = 1\n")
	runCLI(t, home, ws, "create", "-m", "stack layer 1", "--all")
	c1ID := workspaceState(t, ws).CurrentChangesetID

	writeWorkspaceFile(t, ws, "acme/payment/s2.go", "package payment\nconst S2 = 2\n")
	runCLI(t, home, ws, "create", "-m", "stack layer 2", "--all")
	c2ID := workspaceState(t, ws).CurrentChangesetID

	writeWorkspaceFile(t, ws, "acme/payment/s3.go", "package payment\nconst S3 = 3\n")
	runCLI(t, home, ws, "create", "-m", "stack layer 3", "--all")
	c3ID := workspaceState(t, ws).CurrentChangesetID

	// Land c1 while ws stays checked out on c3 at the old base commit.
	runCLI(t, home, other, "submit", c1ID)

	// Make an uncommitted local edit on c3.
	writeWorkspaceFile(t, ws, "acme/payment/s3.go", "package payment\nconst S3 = 33\n")

	// gs sync detects uncommitted local edits and guides the user to gs modify --sync.
	if _, stderr := runCLIFails(t, home, ws, "sync"); !strings.Contains(stderr, "gs modify --sync") {
		t.Fatalf("expected gs sync to guide user to gs modify --sync, got stderr:\n%s", stderr)
	}
	// gs status must also succeed without workspace_base_mismatch.
	runCLI(t, home, ws, "status")

	// gs modify --sync must succeed cleanly without workspace_base_mismatch!
	runCLI(t, home, ws, "modify", "--sync")
	if got := workspaceState(t, ws).CurrentChangesetID; got != c3ID {
		t.Fatalf("after modify --sync on c3 CurrentChangesetID = %q, want %q", got, c3ID)
	}
	assertWorkspaceFile(t, ws, "acme/payment/s1.go", "package payment\nconst S1 = 1\n")
	assertWorkspaceFile(t, ws, "acme/payment/s2.go", "package payment\nconst S2 = 2\n")
	assertWorkspaceFile(t, ws, "acme/payment/s3.go", "package payment\nconst S3 = 33\n")

	// Case 2: 2-level stack (promoted root) c2 -> c3; land c2 while checked out
	// on c3 (promoting c3 to root) AND advance main on c2's file s2.go from
	// another workspace. Local edits on c3 must sync cleanly via gs modify --sync
	// without false add/add conflicts on s2.go and without folding s2.go into c3.
	runCLI(t, home, other, "submit", c2ID)
	runCLI(t, home, other, "sync")
	submitWorkspaceFile(t, home, other, "acme/payment/s2.go", "package payment\nconst S2 = 200\n", "upstream update to s2")

	// Make a local edit on promoted root c3.
	writeWorkspaceFile(t, ws, "acme/payment/s3.go", "package payment\nconst S3 = 333\n")

	// Plain gs modify (without --sync) must refuse to fold landed c2 into c3
	// and point the user to gs modify --sync.
	if _, stderr := runCLIFails(t, home, ws, "modify"); !strings.Contains(stderr, "gs modify --sync") {
		t.Fatalf("expected plain gs modify on promoted root to direct user to gs modify --sync, got stderr:\n%s", stderr)
	}

	// gs modify --sync must cleanly fast-forward s2.go to upstream's 200 and
	// update c3 with only s3.go = 333.
	runCLI(t, home, ws, "modify", "--sync")
	assertWorkspaceFile(t, ws, "acme/payment/s2.go", "package payment\nconst S2 = 200\n")
	assertWorkspaceFile(t, ws, "acme/payment/s3.go", "package payment\nconst S3 = 333\n")

	// Submitting c3 now must land cleanly and preserve upstream's S2 = 200.
	runCLI(t, home, ws, "submit")
	verify := t.TempDir()
	runCLI(t, home, verify, "workspace", "init", "acme/payment")
	assertWorkspaceFile(t, verify, "acme/payment/s1.go", "package payment\nconst S1 = 1\n")
	assertWorkspaceFile(t, verify, "acme/payment/s2.go", "package payment\nconst S2 = 200\n")
	assertWorkspaceFile(t, verify, "acme/payment/s3.go", "package payment\nconst S3 = 333\n")
}
