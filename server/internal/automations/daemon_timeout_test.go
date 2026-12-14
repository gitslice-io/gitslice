package automations

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type stubCheckLauncher struct {
	launch func(ctx context.Context, run storage.AutomationRun, spec RunSpec) (int, error)
}

func (s stubCheckLauncher) LaunchAutomationBash(ctx context.Context, run storage.AutomationRun, spec RunSpec) (int, error) {
	return s.launch(ctx, run, spec)
}

func newTimeoutTestSetup(t *testing.T) (*memory.Stores, *corev1.Changeset, *corev1.Patchset) {
	t.Helper()
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	sl := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	mem.PutCommitWithFiles("sha256:base", []storage.FileEntry{
		{Path: "/acme/app/main.go", ContentHash: "sha256:h1", Mode: 0o100644, Size: 10},
	}, []string{"/acme/app/main.go"})
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: sl.Ref,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "sha256:base",
		Title:          "title",
	})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		BaseCommitId: "sha256:base",
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatal(err)
	}
	return mem, cs, ps
}

func TestDaemonBashUsesQueueDeadlineUntilExecutionStarts(t *testing.T) {
	ctx := context.Background()
	mem, cs, ps := newTimeoutTestSetup(t)

	execTimeout := 15 * time.Minute
	specBytes, err := json.Marshal(RunSpec{
		Name: "app/test",
		Automation: Automation{
			Timeout: execTimeout,
			Action: Action{
				Kind: ActionBash,
				Bash: &BashAction{Image: "golang:1.25", Run: "go test ./..."},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var checkID string
	engine := NewEngine(Stores{Automations: mem.Automations, Checks: mem.Checks}, Options{})
	engine.SetCheckLauncher(stubCheckLauncher{
		launch: func(ctx context.Context, run storage.AutomationRun, spec RunSpec) (int, error) {
			cr, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
				ChangesetID:     cs.Id,
				PatchsetID:      ps.Id,
				CheckName:       "app/test",
				Provenance:      "ci",
				Status:          "queued",
				AutomationRunID: run.ID,
			})
			if err != nil {
				return 0, err
			}
			checkID = cr.GetId()
			return 1, nil
		},
	})

	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			Account:      "acme",
			AutomationID: "app/test",
			Folder:       "/acme",
			Action:       ActionBash,
			EventID:      "evt_q1",
			EventKind:    storage.EventChangesetUpdated,
			ChangesetID:  cs.Id,
			PatchsetID:   ps.Id,
			Status:       storage.AutomationRunQueued,
			Spec:         specBytes,
		},
	})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}
	runID := created[0].ID

	beforeLaunch := time.Now()
	engine.launchDaemonBash(ctx, created[0])

	run, err := mem.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != storage.AutomationRunWaiting {
		t.Fatalf("status = %s, want waiting", run.Status)
	}
	queueRemaining := run.Deadline.Sub(beforeLaunch)
	if queueRemaining < DefaultDaemonCheckQueueTimeout-time.Minute || queueRemaining > DefaultDaemonCheckQueueTimeout+time.Minute {
		t.Fatalf("queue deadline = %v from now, want ~%v (not exec timeout %v)", queueRemaining, DefaultDaemonCheckQueueTimeout, execTimeout)
	}

	// Once the daemon transitions the check to running, StartCheckExecution switches
	// the deadline to execTimeout + DaemonCheckExecGrace.
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, checkID, "running", 0, ""); err != nil {
		t.Fatal(err)
	}
	beforeExec := time.Now()
	engine.StartCheckExecution(ctx, runID)

	run, err = mem.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	wantExec := execTimeout + DaemonCheckExecGrace
	execRemaining := run.Deadline.Sub(beforeExec)
	if execRemaining < wantExec-time.Minute || execRemaining > wantExec+time.Minute {
		t.Fatalf("exec deadline = %v from now, want ~%v", execRemaining, wantExec)
	}

	// If the run is retried while still waiting (e.g. lost runner recovery),
	// ReopenForCheckRerun restores the queue deadline.
	beforeRetry := time.Now()
	engine.ReopenForCheckRerun(ctx, runID)
	run, err = mem.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	retryRemaining := run.Deadline.Sub(beforeRetry)
	if retryRemaining < DefaultDaemonCheckQueueTimeout-time.Minute {
		t.Fatalf("reopened queue deadline = %v from now, want ~%v", retryRemaining, DefaultDaemonCheckQueueTimeout)
	}
}

func TestStartCheckExecutionPreservesQueueDeadlineWhenSiblingStillQueued(t *testing.T) {
	ctx := context.Background()
	mem, cs, ps := newTimeoutTestSetup(t)

	specBytes, _ := json.Marshal(RunSpec{
		Name: "app/multi",
		Automation: Automation{
			Timeout: 10 * time.Minute,
			Action: Action{
				Kind: ActionBash,
				Bash: &BashAction{Image: "golang:1.25", Run: "go test ./..."},
			},
		},
	})
	queueDeadline := time.Now().Add(DefaultDaemonCheckQueueTimeout)
	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			Account:      "acme",
			AutomationID: "app/multi",
			Folder:       "/acme",
			Action:       ActionBash,
			EventID:      "evt_multi",
			EventKind:    storage.EventChangesetUpdated,
			ChangesetID:  cs.Id,
			PatchsetID:   ps.Id,
			Status:       storage.AutomationRunWaiting,
			Spec:         specBytes,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	runID := created[0].ID
	if _, err := mem.Automations.UpdateAutomationRun(ctx, runID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{
		Status:   storage.AutomationRunWaiting,
		Deadline: queueDeadline,
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "app/a", Provenance: "ci", Status: "running", AutomationRunID: runID,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "app/b", Provenance: "ci", Status: "queued", AutomationRunID: runID,
	}); err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(Stores{Automations: mem.Automations, Checks: mem.Checks}, Options{})
	engine.StartCheckExecution(ctx, runID)

	run, err := mem.Automations.GetAutomationRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if run.Deadline.Before(queueDeadline.Add(-time.Second)) {
		t.Fatalf("deadline shortened to %v while sibling check still queued (was %v)", run.Deadline, queueDeadline)
	}
}

func TestSettleExpiredTimeoutReasonsAndStatusPreservation(t *testing.T) {
	ctx := context.Background()
	mem, cs, ps := newTimeoutTestSetup(t)

	daemonSpec, _ := json.Marshal(RunSpec{
		Name: "app/vet",
		Automation: Automation{
			Timeout: 20 * time.Minute,
			Action: Action{
				Kind: ActionBash,
				Bash: &BashAction{Image: "golang:1.25", Run: "go vet ./..."},
			},
		},
	})
	past := time.Now().Add(-time.Minute)

	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			Account:      "acme",
			AutomationID: "app/vet",
			Folder:       "/acme",
			Action:       ActionBash,
			EventID:      "evt_queued_timeout",
			EventKind:    storage.EventChangesetUpdated,
			ChangesetID:  cs.Id,
			PatchsetID:   ps.Id,
			Status:       storage.AutomationRunWaiting,
			Spec:         daemonSpec,
		},
		{
			Account:      "acme",
			AutomationID: "app/test",
			Folder:       "/acme",
			Action:       ActionBash,
			EventID:      "evt_running_timeout",
			EventKind:    storage.EventChangesetUpdated,
			ChangesetID:  cs.Id,
			PatchsetID:   ps.Id,
			Status:       storage.AutomationRunWaiting,
			Spec:         daemonSpec,
		},
		{
			Account:      "acme",
			AutomationID: "app/pipeline",
			Folder:       "/acme",
			Action:       ActionSteps,
			EventID:      "evt_pipeline_timeout",
			EventKind:    EventPush,
			Status:       storage.AutomationRunWaiting,
		},
		{
			Account:      "acme",
			AutomationID: "app/webhook",
			Folder:       "/acme",
			Action:       ActionHTTP,
			EventID:      "evt_http_timeout",
			EventKind:    EventPush,
			Status:       storage.AutomationRunWaiting,
		},
	})
	if err != nil || len(created) != 4 {
		t.Fatalf("CreateAutomationRuns: %v (%d)", err, len(created))
	}
	idByName := make(map[string]string, len(created))
	for _, r := range created {
		idByName[r.AutomationID] = r.ID
		if _, err := mem.Automations.UpdateAutomationRun(ctx, r.ID, []string{storage.AutomationRunWaiting}, storage.AutomationRunUpdate{
			Status:   storage.AutomationRunWaiting,
			Deadline: past,
		}); err != nil {
			t.Fatal(err)
		}
	}

	queuedCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "app/vet", Provenance: "ci", Status: "queued", AutomationRunID: idByName["app/vet"],
	})
	if err != nil {
		t.Fatal(err)
	}
	runningCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "app/test", Provenance: "ci", Status: "running", AutomationRunID: idByName["app/test"],
	})
	if err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(Stores{Automations: mem.Automations, Checks: mem.Checks}, Options{})
	engine.settleExpired(ctx)

	// Simulate EventCheckRunCompleted triggering FinishIfDone after CloseChecks:
	// timed_out status must be preserved (not overwritten to failed).
	engine.FinishIfDone(ctx, idByName["app/vet"])
	engine.FinishIfDone(ctx, idByName["app/test"])

	want := []struct {
		id     string
		status string
		errMsg string
	}{
		{idByName["app/vet"], storage.AutomationRunTimedOut, "timed out waiting in runner queue"},
		{idByName["app/test"], storage.AutomationRunTimedOut, "timed out waiting for CI check to finish"},
		{idByName["app/pipeline"], storage.AutomationRunTimedOut, "timed out waiting for pipeline steps to finish"},
		{idByName["app/webhook"], storage.AutomationRunTimedOut, "timed out waiting for callbacks"},
	}
	for _, tc := range want {
		got, err := mem.Automations.GetAutomationRun(ctx, tc.id)
		if err != nil {
			t.Fatalf("GetAutomationRun(%s): %v", tc.id, err)
		}
		if got.Status != tc.status || got.Error != tc.errMsg {
			t.Fatalf("run %s = (%s, %q), want (%s, %q)", tc.id, got.Status, got.Error, tc.status, tc.errMsg)
		}
	}

	// Verify child checks got clean timeout summaries (not "the trigger run timed out waiting for callbacks").
	gotQueued, err := mem.Checks.GetCheckRun(ctx, queuedCheck.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if gotQueued.GetStatus() != "errored" || gotQueued.GetSummary() != "timed out waiting in runner queue" {
		t.Fatalf("queued check = (%s, %q), want (errored, timed out waiting in runner queue)", gotQueued.GetStatus(), gotQueued.GetSummary())
	}
	gotRunning, err := mem.Checks.GetCheckRun(ctx, runningCheck.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if gotRunning.GetStatus() != "errored" || gotRunning.GetSummary() != "timed out waiting for CI check to finish" {
		t.Fatalf("running check = (%s, %q), want (errored, timed out waiting for CI check to finish)", gotRunning.GetStatus(), gotRunning.GetSummary())
	}

	// A subsequent passing check attempt still recovers the timed_out automation to succeeded.
	retryCheck, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id, PatchsetID: ps.Id, CheckName: "app/vet", Provenance: "ci", Status: "passed", AutomationRunID: idByName["app/vet"],
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = retryCheck
	engine.FinishIfDone(ctx, idByName["app/vet"])
	gotRecovered, err := mem.Automations.GetAutomationRun(ctx, idByName["app/vet"])
	if err != nil {
		t.Fatal(err)
	}
	if gotRecovered.Status != storage.AutomationRunSucceeded || gotRecovered.Error != "" {
		t.Fatalf("recovered run = (%s, %q), want (succeeded, \"\")", gotRecovered.Status, gotRecovered.Error)
	}
}
