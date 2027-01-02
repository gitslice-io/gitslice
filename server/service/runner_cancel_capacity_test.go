package service

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func waitForCancelRuns(t *testing.T, stream *testRunnerConnectStream, wantRunIDs ...string) map[string]*corev1.CancelAssignedRun {
	t.Helper()
	want := make(map[string]struct{}, len(wantRunIDs))
	for _, id := range wantRunIDs {
		want[id] = struct{}{}
	}
	got := make(map[string]*corev1.CancelAssignedRun, len(wantRunIDs))
	deadline := time.After(3 * time.Second)
	for len(got) < len(want) {
		select {
		case msg := <-stream.out:
			if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
				t.Fatalf("unexpected AssignRuns dispatched before canceled runs drained: %+v", ar.GetRuns())
			}
			if c := msg.GetCancelRun(); c != nil {
				if _, ok := want[c.GetRunId()]; ok {
					got[c.GetRunId()] = c
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for CancelAssignedRun for %v; got %v", wantRunIDs, got)
		}
	}
	return got
}

func ackAssignedRunRunning(t *testing.T, stream *testRunnerConnectStream, a *corev1.WorkflowRunAssignment) {
	t.Helper()
	stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_RunUpdate{
			RunUpdate: &corev1.WorkflowRunUpdate{
				RunId:          a.GetRunId(),
				ExecutionEpoch: a.GetExecutionEpoch(),
				LeaseId:        a.GetLeaseId(),
				ClientSeq:      1,
				Stream:         "stdout",
				LogChunk:       "running...\n",
			},
		},
	}
	waitForRunAck(t, stream, a.GetRunId(), 1)
}

func sendTerminalCanceledRunUpdate(t *testing.T, stream *testRunnerConnectStream, a *corev1.WorkflowRunAssignment, seq int64) {
	t.Helper()
	stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_RunUpdate{
			RunUpdate: &corev1.WorkflowRunUpdate{
				RunId:          a.GetRunId(),
				ExecutionEpoch: a.GetExecutionEpoch(),
				LeaseId:        a.GetLeaseId(),
				ClientSeq:      seq,
				Final:          true,
				Conclusion:     "canceled",
				Reason:         "canceled",
				ExitCode:       -1,
			},
		},
	}
}

func waitForChangesetPatchsetRuns(t *testing.T, ctx context.Context, wf storage.WorkflowV2Store, changesetID, patchsetID string, want int) []storage.WorkflowRunRecord {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		runs, _, err := wf.ListRuns(ctx, storage.WorkflowRunFilter{
			ChangesetID: changesetID,
			PatchsetID:  patchsetID,
			Limit:       20,
		})
		if err == nil && len(runs) >= want {
			return runs
		}
		time.Sleep(15 * time.Millisecond)
	}
	runs, _, _ := wf.ListRuns(ctx, storage.WorkflowRunFilter{
		ChangesetID: changesetID,
		PatchsetID:  patchsetID,
		Limit:       20,
	})
	t.Fatalf("timed out waiting for %d runs for %s/%s, got %d", want, changesetID, patchsetID, len(runs))
	return nil
}

func connectPoolTwoSlotRunner(t *testing.T, ctx context.Context, h *Handlers, account, name, instanceID string) *reconnectTestStream {
	t.Helper()
	conn := openReconnectRunnerStream(t, ctx, h, &corev1.RegisterRunner{
		Name:               name,
		Runtime:            workflowRunnerRuntime,
		Version:            "0.6.0",
		InstanceId:         instanceID,
		Concurrency:        2,
		ActiveRunsReported: true,
	})
	if _, err := h.Runner.SetRunnerLabels(ctx, &corev1.SetRunnerLabelsRequest{
		RunnerId: conn.runnerID,
		Labels:   []string{"ci"},
	}); err != nil {
		conn.close(t)
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	if _, err := h.Runner.SetAccountRunnerPool(ctx, &corev1.SetAccountRunnerPoolRequest{
		Account:  account,
		RunnerId: conn.runnerID,
		Add:      true,
	}); err != nil {
		conn.close(t)
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}
	return conn
}

func TestRapidPatchsetReplacementCancelsAndHoldsTwoSlotRunnerCapacity(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	baseCommit := commitSliceFile(t, ctx, h, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  build:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo build"
  test:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo test"
`)

	// Connect an upgraded two-slot runner enrolled in acme's CI pool.
	runnerConn := connectPoolTwoSlotRunner(t, ctx, h, "acme", "t420-two-slot", "inst-two-slot-1")
	defer runnerConn.close(t)

	liveConn, ok := h.Runner.hub.Daemon(runnerConn.runnerID)
	if !ok {
		t.Fatal("expected connected runner in hub")
	}

	// Patchset 1 fills both execution slots on the runner.
	cs, ps1 := createStandaloneChangesetWithPatchsetForSlice(t, ctx, h, sliceRef, baseCommit, "rapid replace", "/acme/payment/app.go", "package payment\nconst V = 1\n")
	waitForChangesetPatchsetRuns(t, ctx, mem.Workflows, cs.GetId(), ps1.GetId(), 2)
	ps1Assigned := waitForAssignedRuns(t, runnerConn.stream, 2)
	for _, a := range ps1Assigned {
		ackAssignedRunRunning(t, runnerConn.stream, a)
	}
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 0 {
		t.Fatalf("after ps1 dispatch: RunCount=%d DrainingCount=%d, want 2, 0", liveConn.RunCount(), liveConn.DrainingCount())
	}

	// Subscribe to watch notifications for one of the ps1 runs to verify WatchHub wakeup on supersede.
	runWatchCh, unsubWatch := h.watch.Subscribe("wrun:" + ps1Assigned[0].GetRunId())
	defer unsubWatch()

	// Push patchset 2 while both ps1 checks are actively executing.
	blob2, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("package payment\nconst V = 2\n"), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob(v2): %v", err)
	}
	ps2, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      blob2.GetBlobId(),
			ContentHash: blob2.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(ps2): %v", err)
	}

	// 1. Both superseded ps1 runs MUST receive CancelAssignedRun immediately,
	//    and NO ps2 run may be dispatched while both ps1 runs are still draining.
	cancels := waitForCancelRuns(t, runnerConn.stream, ps1Assigned[0].GetRunId(), ps1Assigned[1].GetRunId())
	for _, a := range ps1Assigned {
		if cancels[a.GetRunId()].GetReason() != "superseded" {
			t.Fatalf("cancel reason for %s = %q, want superseded", a.GetRunId(), cancels[a.GetRunId()].GetReason())
		}
	}
	select {
	case sig := <-runWatchCh:
		if sig.Kind != "run.updated" || sig.RunID != ps1Assigned[0].GetRunId() {
			t.Fatalf("unexpected watch signal on supersede: %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected WatchHub run.updated signal when ps1 run was superseded")
	}

	// Wait for ps2 runs to be created and queued, then verify none are dispatched prematurely.
	ps2Runs := waitForChangesetPatchsetRuns(t, ctx, mem.Workflows, cs.GetId(), ps2.GetId(), 2)
	ps2RunIDs := map[string]struct{}{ps2Runs[0].ID: {}, ps2Runs[1].ID: {}}
	assertNoAssignedRuns(t, runnerConn.stream, 150*time.Millisecond)
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 2 {
		t.Fatalf("while both ps1 runs draining: RunCount=%d DrainingCount=%d, want 2, 2", liveConn.RunCount(), liveConn.DrainingCount())
	}

	// 2. A stale non-final log flush from a draining ps1 run must NOT free its slot early.
	runnerConn.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_RunUpdate{
			RunUpdate: &corev1.WorkflowRunUpdate{
				RunId:          ps1Assigned[0].GetRunId(),
				ExecutionEpoch: ps1Assigned[0].GetExecutionEpoch(),
				LeaseId:        ps1Assigned[0].GetLeaseId(),
				ClientSeq:      2,
				Stream:         "stdout",
				LogChunk:       "shutting down container...\n",
			},
		},
	}
	waitForRunAck(t, runnerConn.stream, ps1Assigned[0].GetRunId(), 2)
	assertNoAssignedRuns(t, runnerConn.stream, 100*time.Millisecond)
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 2 {
		t.Fatalf("after non-final stale log: RunCount=%d DrainingCount=%d, want 2, 2", liveConn.RunCount(), liveConn.DrainingCount())
	}

	// 3. Authoritative heartbeat still reporting both ps1 runs must keep both draining
	//    and re-send CancelAssignedRun without dispatching ps2.
	runnerConn.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{
			Heartbeat: &corev1.Heartbeat{
				ActiveRunsReported: true,
				ActiveRuns: []*corev1.ActiveRunnerRun{
					{RunId: ps1Assigned[0].GetRunId(), ExecutionEpoch: ps1Assigned[0].GetExecutionEpoch(), LeaseId: ps1Assigned[0].GetLeaseId()},
					{RunId: ps1Assigned[1].GetRunId(), ExecutionEpoch: ps1Assigned[1].GetExecutionEpoch(), LeaseId: ps1Assigned[1].GetLeaseId()},
				},
			},
		},
	}
	waitForCancelRuns(t, runnerConn.stream, ps1Assigned[0].GetRunId(), ps1Assigned[1].GetRunId())
	assertNoAssignedRuns(t, runnerConn.stream, 120*time.Millisecond)
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 2 {
		t.Fatalf("after heartbeat with draining ps1 runs: RunCount=%d DrainingCount=%d, want 2, 2", liveConn.RunCount(), liveConn.DrainingCount())
	}

	// 4. Confirm termination of ps1Assigned[0] via terminal RunUpdate -> exactly 1 ps2 run dispatches immediately.
	sendTerminalCanceledRunUpdate(t, runnerConn.stream, ps1Assigned[0], 3)
	ps2First := waitForAssignedRuns(t, runnerConn.stream, 1)
	if _, ok := ps2RunIDs[ps2First[0].GetRunId()]; !ok {
		t.Fatalf("dispatched run %s not in ps2 runs %v", ps2First[0].GetRunId(), ps2RunIDs)
	}
	assertNoAssignedRuns(t, runnerConn.stream, 120*time.Millisecond)
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 1 {
		t.Fatalf("after first ps1 drain confirmed: RunCount=%d DrainingCount=%d, want 2, 1", liveConn.RunCount(), liveConn.DrainingCount())
	}
	ackAssignedRunRunning(t, runnerConn.stream, ps2First[0])

	// 5. Confirm termination of ps1Assigned[1] via authoritative heartbeat omitting it -> second ps2 run dispatches immediately.
	runnerConn.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{
			Heartbeat: &corev1.Heartbeat{
				ActiveRunsReported: true,
				ActiveRuns: []*corev1.ActiveRunnerRun{
					{RunId: ps2First[0].GetRunId(), ExecutionEpoch: ps2First[0].GetExecutionEpoch(), LeaseId: ps2First[0].GetLeaseId()},
				},
			},
		},
	}
	ps2Second := waitForAssignedRuns(t, runnerConn.stream, 1)
	if _, ok := ps2RunIDs[ps2Second[0].GetRunId()]; !ok || ps2Second[0].GetRunId() == ps2First[0].GetRunId() {
		t.Fatalf("second dispatched run %s unexpected (first=%s, ps2=%v)", ps2Second[0].GetRunId(), ps2First[0].GetRunId(), ps2RunIDs)
	}
	assertNoAssignedRuns(t, runnerConn.stream, 120*time.Millisecond)
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 0 {
		t.Fatalf("after second ps1 drain confirmed: RunCount=%d DrainingCount=%d, want 2, 0", liveConn.RunCount(), liveConn.DrainingCount())
	}
	ackAssignedRunRunning(t, runnerConn.stream, ps2Second[0])

	// 6. Push patchset 3 immediately to verify back-to-back replacement cycles behave identically.
	blob3, err := h.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("package payment\nconst V = 3\n"), Slice: sliceRef})
	if err != nil {
		t.Fatalf("UploadBlob(v3): %v", err)
	}
	ps3, err := h.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      blob3.GetBlobId(),
			ContentHash: blob3.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset(ps3): %v", err)
	}
	waitForCancelRuns(t, runnerConn.stream, ps2First[0].GetRunId(), ps2Second[0].GetRunId())
	ps3Runs := waitForChangesetPatchsetRuns(t, ctx, mem.Workflows, cs.GetId(), ps3.GetId(), 2)
	ps3RunIDs := map[string]struct{}{ps3Runs[0].ID: {}, ps3Runs[1].ID: {}}
	assertNoAssignedRuns(t, runnerConn.stream, 120*time.Millisecond)

	// Confirm both ps2 runs terminated; both ps3 runs must dispatch cleanly.
	sendTerminalCanceledRunUpdate(t, runnerConn.stream, ps2First[0], 2)
	sendTerminalCanceledRunUpdate(t, runnerConn.stream, ps2Second[0], 2)
	ps3Assigned := waitForAssignedRuns(t, runnerConn.stream, 2)
	for _, a := range ps3Assigned {
		if _, ok := ps3RunIDs[a.GetRunId()]; !ok {
			t.Fatalf("dispatched run %s not in ps3 runs %v", a.GetRunId(), ps3RunIDs)
		}
	}
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 0 {
		t.Fatalf("after ps3 dispatch: RunCount=%d DrainingCount=%d, want 2, 0", liveConn.RunCount(), liveConn.DrainingCount())
	}
}

func TestAbandonChangesetNotifiesConnectedRunnerAndHoldsDrainingCapacity(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	baseCommit := commitSliceFile(t, ctx, h, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  build:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo build"
  test:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo test"
`)

	runnerConn := connectPoolTwoSlotRunner(t, ctx, h, "acme", "t420-abandon", "inst-abandon-1")
	defer runnerConn.close(t)

	liveConn, ok := h.Runner.hub.Daemon(runnerConn.runnerID)
	if !ok {
		t.Fatal("expected connected runner in hub")
	}

	cs, ps1 := createStandaloneChangesetWithPatchsetForSlice(t, ctx, h, sliceRef, baseCommit, "abandon cancel", "/acme/payment/app.go", "package payment\nconst V = 1\n")
	waitForChangesetPatchsetRuns(t, ctx, mem.Workflows, cs.GetId(), ps1.GetId(), 2)
	assigned := waitForAssignedRuns(t, runnerConn.stream, 2)
	for _, a := range assigned {
		ackAssignedRunRunning(t, runnerConn.stream, a)
	}

	runWatchCh, unsubWatch := h.watch.Subscribe("wrun:" + assigned[0].GetRunId())
	defer unsubWatch()

	if _, err := h.Changeset.AbandonChangeset(ctx, &corev1.AbandonChangesetRequest{ChangesetId: cs.GetId()}); err != nil {
		t.Fatalf("AbandonChangeset: %v", err)
	}

	cancels := waitForCancelRuns(t, runnerConn.stream, assigned[0].GetRunId(), assigned[1].GetRunId())
	for _, a := range assigned {
		if cancels[a.GetRunId()].GetReason() != "abandoned" {
			t.Fatalf("cancel reason for %s = %q, want abandoned", a.GetRunId(), cancels[a.GetRunId()].GetReason())
		}
	}
	select {
	case sig := <-runWatchCh:
		if sig.Kind != "run.updated" || sig.RunID != assigned[0].GetRunId() {
			t.Fatalf("unexpected watch signal on abandon: %+v", sig)
		}
	case <-time.After(time.Second):
		t.Fatal("expected WatchHub run.updated signal when abandoned run was canceled")
	}

	// Capacity stays held while the abandoned runs are draining.
	if liveConn.RunCount() != 2 || liveConn.DrainingCount() != 2 {
		t.Fatalf("after abandon before termination: RunCount=%d DrainingCount=%d, want 2, 2", liveConn.RunCount(), liveConn.DrainingCount())
	}

	// Once both runs report terminal canceled updates, both slots are freed.
	for _, a := range assigned {
		sendTerminalCanceledRunUpdate(t, runnerConn.stream, a, 2)
		waitForRunAck(t, runnerConn.stream, a.GetRunId(), 2)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && liveConn.RunCount() != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if liveConn.RunCount() != 0 || liveConn.DrainingCount() != 0 {
		t.Fatalf("after abandon termination confirmed: RunCount=%d DrainingCount=%d, want 0, 0", liveConn.RunCount(), liveConn.DrainingCount())
	}
}
