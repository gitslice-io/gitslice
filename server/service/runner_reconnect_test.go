package service

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func newHandlersFromMemory(mem *memory.Stores) *Handlers {
	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Auth:       mem.Auth,
	}, events.Options{})
	wfStore := events.WrapWorkflows(mem.Workflows, dispatcher)
	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:          mem.Auth,
		Workflows:     wfStore,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Repository:    mem.Repository,
		Issues:        mem.Issues,
		Runners:       mem.Runners,
		Projectors:    mem.Projectors,
		Notifications: mem.Notifications,
		Objects:       mem.Objects,
	}, WorkflowEngineOptions{
		EmitEvent: func(ctx context.Context, ev storage.Event) error {
			_, err := mem.Events.AppendEvent(ctx, ev)
			if err == nil {
				dispatcher.Nudge()
			}
			return err
		},
		NudgeDispatcher: dispatcher.Nudge,
	})
	dispatcher.SetConsumers(engine, nil)
	return New(Stores{
		Auth:          mem.Auth,
		Blobs:         mem.Blobs,
		Changesets:    events.WrapChangesets(mem.Changesets, dispatcher),
		Repository:    mem.Repository,
		Slices:        mem.Slices,
		Runners:       mem.Runners,
		Workflows:     wfStore,
		Issues:        mem.Issues,
		Caches:        mem.Caches,
		Releases:      mem.Releases,
		CodeIntel:     mem.CodeIntel,
		Notifications: mem.Notifications,
		DomainEvents:  mem.DomainEvents,
		Blames:        mem.Blames,
		Projectors:    mem.Projectors,
	}, mem.Objects, nil, Options{
		WorkflowEngine: engine,
	})
}

type reconnectTestStream struct {
	stream   *testRunnerConnectStream
	runnerID string
	cancel   context.CancelFunc
	done     chan error
}

func (r *reconnectTestStream) close(t *testing.T) {
	t.Helper()
	r.cancel()
	close(r.stream.in)
	select {
	case <-r.done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunnerService.Connect to exit")
	}
}

func openReconnectRunnerStream(t *testing.T, ctx context.Context, h *Handlers, reg *corev1.RegisterRunner) *reconnectTestStream {
	t.Helper()
	sCtx, cancel := context.WithCancel(ctx)
	stream := &testRunnerConnectStream{
		ctx: sCtx,
		in:  make(chan *corev1.RunnerMessage, 32),
		out: make(chan *corev1.ServerMessage, 32),
	}
	stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Register{Register: reg},
	}
	done := make(chan error, 1)
	go func() {
		done <- h.Runner.Connect(stream)
	}()
	select {
	case msg := <-stream.out:
		registered := msg.GetRegistered()
		if registered == nil || registered.GetRunnerId() == "" {
			cancel()
			t.Fatalf("expected RunnerRegistered, got %+v", msg)
		}
		return &reconnectTestStream{
			stream:   stream,
			runnerID: registered.GetRunnerId(),
			cancel:   cancel,
			done:     done,
		}
	case err := <-done:
		cancel()
		t.Fatalf("Connect exited before RunnerRegistered: %v", err)
		return nil
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for RunnerRegistered")
		return nil
	}
}

func waitForAssignedRuns(t *testing.T, stream *testRunnerConnectStream, count int) []*corev1.WorkflowRunAssignment {
	t.Helper()
	var got []*corev1.WorkflowRunAssignment
	deadline := time.After(3 * time.Second)
	for len(got) < count {
		select {
		case msg := <-stream.out:
			if ar := msg.GetAssignRuns(); ar != nil {
				got = append(got, ar.GetRuns()...)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %d assignments, got %d (%+v)", count, len(got), got)
		}
	}
	return got
}

func waitForRunAck(t *testing.T, stream *testRunnerConnectStream, runID string, minSeq int64) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case msg := <-stream.out:
			if ack := msg.GetRunAck(); ack != nil && ack.GetRunId() == runID && ack.GetAckedClientSeq() >= minSeq {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for WorkflowRunAck(%s, >=%d)", runID, minSeq)
		}
	}
}

func assertNoAssignedRuns(t *testing.T, stream *testRunnerConnectStream, wait time.Duration) {
	t.Helper()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case msg := <-stream.out:
			if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
				t.Fatalf("unexpected extra AssignRuns dispatched while runner is at capacity: %+v", ar.GetRuns())
			}
		case <-timer.C:
			return
		}
	}
}

func setupReconnectWorkflowFixture(t *testing.T) (*memory.Stores, *Handlers, context.Context) {
	t.Helper()
	mem, h := newMemoryHandlers()
	alice := asUser(t, h, "user_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "ciorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	homeRef := &corev1.SliceRef{Account: "ciorg", Slice: "home"}
	commitSliceFile(t, alice, h, mem, homeRef, "/ciorg/.gitslice/workflows/ci-build.yaml", `version: 2
on: [manual]
runs_on:
  labels: [ci]
bash:
  container:
    image: alpine
  checkout: none
  run: "echo ok"
`)
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(h.Workflow.Engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(alice); err != nil {
		t.Fatalf("project workflows: %v", err)
	}
	return mem, h, alice
}

func triggerReconnectRun(t *testing.T, ctx context.Context, h *Handlers) string {
	t.Helper()
	resp, err := h.Workflow.TriggerWorkflow(ctx, &corev1.TriggerWorkflowRequest{
		Account:    "ciorg",
		WorkflowId: "ci-build",
	})
	if err != nil || resp.GetRun() == nil {
		t.Fatalf("TriggerWorkflow: (%+v, %v)", resp, err)
	}
	return resp.GetRun().GetId()
}

func TestRunnerReconnectLegacyPreservesCapacityAndLeaseRenewal(t *testing.T) {
	mem, h, alice := setupReconnectWorkflowFixture(t)

	// Register legacy v0.5.0 runner with concurrency=2 and label "ci".
	reg := &corev1.RegisterRunner{
		Name:        "t420",
		Runtime:     workflowRunnerRuntime,
		Version:     "0.5.0",
		InstanceId:  "inst-t420-legacy",
		Concurrency: 2,
	}
	conn1 := openReconnectRunnerStream(t, alice, h, reg)
	if _, err := h.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: conn1.runnerID,
		Labels:   []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	if _, err := h.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account:  "ciorg",
		RunnerId: conn1.runnerID,
		Add:      true,
	}); err != nil {
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}

	// Enqueue 4 runs; only 2 may be dispatched to the concurrency=2 runner.
	for i := 0; i < 4; i++ {
		triggerReconnectRun(t, alice, h)
	}
	// Nudge dispatch explicitly after pool enrollment.
	if c, ok := h.Runner.hub.Daemon(conn1.runnerID); ok {
		h.Runner.dispatchQueuedForRunner(alice, conn1.runnerID, c)
	}
	assigned := waitForAssignedRuns(t, conn1.stream, 2)
	assertNoAssignedRuns(t, conn1.stream, 120*time.Millisecond)

	// Runner acknowledges both assignments (Phase="running").
	for _, a := range assigned {
		conn1.stream.in <- &corev1.RunnerMessage{
			Payload: &corev1.RunnerMessage_RunUpdate{
				RunUpdate: &corev1.WorkflowRunUpdate{
					RunId:          a.GetRunId(),
					ExecutionEpoch: a.GetExecutionEpoch(),
					LeaseId:        a.GetLeaseId(),
					Phase:          "running",
					ClientSeq:      1,
				},
			},
		}
		waitForRunAck(t, conn1.stream, a.GetRunId(), 1)
	}

	// Disconnect stream 1 and reconnect stream 2 as a legacy v0.5.0 runner
	// (ActiveRunsReported=false) with the same instance_id.
	conn1.close(t)
	beforeLeases, err := mem.Workflows.ListActiveRunnerLeases(alice, conn1.runnerID, "")
	if err != nil || len(beforeLeases) != 2 {
		t.Fatalf("ListActiveRunnerLeases before reconnect = (%d, %v), want 2", len(beforeLeases), err)
	}
	beforeExpiry := map[string]time.Time{}
	for _, l := range beforeLeases {
		beforeExpiry[l.RunID] = l.LeaseExpiresAt
	}

	time.Sleep(15 * time.Millisecond)
	conn2 := openReconnectRunnerStream(t, alice, h, reg)
	defer conn2.close(t)

	// Reconnected conn must immediately track both in-flight runs and NOT dispatch #3/#4.
	liveConn, ok := h.Runner.hub.Daemon(conn2.runnerID)
	if !ok || liveConn.RunCount() != 2 {
		t.Fatalf("reconnected DaemonConn RunCount = %d (ok=%v), want 2", liveConn.RunCount(), ok)
	}
	assertNoAssignedRuns(t, conn2.stream, 150*time.Millisecond)

	// Heartbeat on stream 2 must continue renewing BOTH active leases.
	time.Sleep(15 * time.Millisecond)
	conn2.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{Heartbeat: &corev1.Heartbeat{}},
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		afterLeases, lerr := mem.Workflows.ListActiveRunnerLeases(alice, conn2.runnerID, "")
		if lerr == nil && len(afterLeases) == 2 {
			renewed := 0
			for _, l := range afterLeases {
				if l.LeaseExpiresAt.After(beforeExpiry[l.RunID]) {
					renewed++
				}
			}
			if renewed == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for heartbeat lease renewals on both restored runs")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Completing 1 run frees exactly 1 slot -> exactly 1 queued run is dispatched.
	conn2.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_RunUpdate{
			RunUpdate: &corev1.WorkflowRunUpdate{
				RunId:          assigned[0].GetRunId(),
				ExecutionEpoch: assigned[0].GetExecutionEpoch(),
				LeaseId:        assigned[0].GetLeaseId(),
				Phase:          "completed",
				Conclusion:     "success",
				Final:          true,
				ClientSeq:      2,
			},
		},
	}
	nextAssigned := waitForAssignedRuns(t, conn2.stream, 1)
	if nextAssigned[0].GetRunId() == assigned[0].GetRunId() || nextAssigned[0].GetRunId() == assigned[1].GetRunId() {
		t.Fatalf("expected a queued run to be dispatched, got duplicate %s", nextAssigned[0].GetRunId())
	}
	assertNoAssignedRuns(t, conn2.stream, 120*time.Millisecond)
	if liveConn.RunCount() != 2 {
		t.Fatalf("RunCount after 1 completion + 1 dispatch = %d, want 2", liveConn.RunCount())
	}
}

func TestRunnerReconnectAcrossServerRestartBothLegacyAndUpgraded(t *testing.T) {
	mem, h1, alice := setupReconnectWorkflowFixture(t)

	legacyReg := &corev1.RegisterRunner{
		Name:        "t420-restart",
		Runtime:     workflowRunnerRuntime,
		Version:     "0.5.0",
		InstanceId:  "inst-restart-1",
		Concurrency: 2,
	}
	conn1 := openReconnectRunnerStream(t, alice, h1, legacyReg)
	if _, err := h1.Runner.SetRunnerLabels(alice, &corev1.SetRunnerLabelsRequest{
		RunnerId: conn1.runnerID,
		Labels:   []string{"ci"},
	}); err != nil {
		t.Fatalf("SetRunnerLabels: %v", err)
	}
	if _, err := h1.Runner.SetAccountRunnerPool(alice, &corev1.SetAccountRunnerPoolRequest{
		Account:  "ciorg",
		RunnerId: conn1.runnerID,
		Add:      true,
	}); err != nil {
		t.Fatalf("SetAccountRunnerPool: %v", err)
	}

	for i := 0; i < 4; i++ {
		triggerReconnectRun(t, alice, h1)
	}
	if c, ok := h1.Runner.hub.Daemon(conn1.runnerID); ok {
		h1.Runner.dispatchQueuedForRunner(alice, conn1.runnerID, c)
	}
	assigned := waitForAssignedRuns(t, conn1.stream, 2)
	for _, a := range assigned {
		conn1.stream.in <- &corev1.RunnerMessage{
			Payload: &corev1.RunnerMessage_RunUpdate{
				RunUpdate: &corev1.WorkflowRunUpdate{
					RunId:          a.GetRunId(),
					ExecutionEpoch: a.GetExecutionEpoch(),
					LeaseId:        a.GetLeaseId(),
					Phase:          "running",
					ClientSeq:      1,
				},
			},
		}
		waitForRunAck(t, conn1.stream, a.GetRunId(), 1)
	}

	// Simulate server restart #1: close old stream and spin up fresh Handlers
	// with a brand-new empty runnerhub.Hub backed by the same persisted store.
	conn1.close(t)
	h2 := newHandlersFromMemory(mem)

	beforeLeases, err := mem.Workflows.ListActiveRunnerLeases(alice, conn1.runnerID, "")
	if err != nil || len(beforeLeases) != 2 {
		t.Fatalf("active leases across server restart = (%d, %v), want 2", len(beforeLeases), err)
	}
	beforeExpiry := map[string]time.Time{}
	for _, l := range beforeLeases {
		beforeExpiry[l.RunID] = l.LeaseExpiresAt
	}

	time.Sleep(15 * time.Millisecond)
	conn2 := openReconnectRunnerStream(t, alice, h2, legacyReg)
	liveConn2, ok := h2.Runner.hub.Daemon(conn2.runnerID)
	if !ok || liveConn2.RunCount() != 2 {
		t.Fatalf("after server restart legacy RunCount = %d (ok=%v), want 2", liveConn2.RunCount(), ok)
	}
	assertNoAssignedRuns(t, conn2.stream, 150*time.Millisecond)

	// Leases must already be renewed on reconnect and continue renewing on heartbeat.
	afterLeases, err := mem.Workflows.ListActiveRunnerLeases(alice, conn2.runnerID, "")
	if err != nil || len(afterLeases) != 2 {
		t.Fatalf("active leases after server restart reconnect = (%d, %v), want 2", len(afterLeases), err)
	}
	for _, l := range afterLeases {
		if !l.LeaseExpiresAt.After(beforeExpiry[l.RunID]) {
			t.Fatalf("expected run %s lease to renew on reconnect across server restart", l.RunID)
		}
	}
	conn2.close(t)

	// Simulate server restart #2 with an upgraded runner reporting active_runs:
	// expire assigned[1] before reconnect so the server must keep assigned[0],
	// send CancelAssignedRun for stale assigned[1], hold assigned[1]'s slot as
	// draining until the runner confirms termination, and then dispatch exactly
	// 1 queued replacement run.
	if expired, err := mem.Workflows.ExpireStaleLease(alice, assigned[1].GetRunId(), int(assigned[1].GetExecutionEpoch()), "lease_expired"); err != nil || !expired {
		t.Fatalf("ExpireStaleLease(assigned[1]) = (%v, %v), want (true, nil)", expired, err)
	}
	h3 := newHandlersFromMemory(mem)
	upgradedReg := &corev1.RegisterRunner{
		Name:               "t420-restart",
		Runtime:            workflowRunnerRuntime,
		Version:            "0.6.0",
		InstanceId:         "inst-restart-1",
		Concurrency:        2,
		ActiveRunsReported: true,
		ActiveRuns: []*corev1.ActiveRunnerRun{
			{RunId: assigned[0].GetRunId(), ExecutionEpoch: assigned[0].GetExecutionEpoch(), LeaseId: assigned[0].GetLeaseId()},
			{RunId: assigned[1].GetRunId(), ExecutionEpoch: assigned[1].GetExecutionEpoch(), LeaseId: assigned[1].GetLeaseId()},
		},
	}
	conn3 := openReconnectRunnerStream(t, alice, h3, upgradedReg)
	defer conn3.close(t)

	var sawCancel bool
	deadline := time.After(3 * time.Second)
	for !sawCancel {
		select {
		case msg := <-conn3.stream.out:
			if c := msg.GetCancelRun(); c != nil && c.GetRunId() == assigned[1].GetRunId() {
				sawCancel = true
			}
			if ar := msg.GetAssignRuns(); ar != nil && len(ar.GetRuns()) > 0 {
				t.Fatalf("dispatched replacement before stale assigned[1] terminated: %+v", ar.GetRuns())
			}
		case <-deadline:
			t.Fatalf("timed out waiting for stale cancel for %s", assigned[1].GetRunId())
		}
	}
	// While assigned[1] is still draining locally, no replacement should be dispatched.
	assertNoAssignedRuns(t, conn3.stream, 120*time.Millisecond)
	liveConn3, ok := h3.Runner.hub.Daemon(conn3.runnerID)
	if !ok || liveConn3.RunCount() != 2 || liveConn3.DrainingCount() != 1 {
		t.Fatalf("upgraded reconnect before drain confirmation: RunCount=%d DrainingCount=%d (ok=%v), want 2, 1", liveConn3.RunCount(), liveConn3.DrainingCount(), ok)
	}

	// Runner confirms assigned[1] stopped by omitting it from an authoritative heartbeat.
	conn3.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{
			Heartbeat: &corev1.Heartbeat{
				ActiveRunsReported: true,
				ActiveRuns: []*corev1.ActiveRunnerRun{
					{RunId: assigned[0].GetRunId(), ExecutionEpoch: assigned[0].GetExecutionEpoch(), LeaseId: assigned[0].GetLeaseId()},
				},
			},
		},
	}
	newDispatches := waitForAssignedRuns(t, conn3.stream, 1)
	if len(newDispatches) != 1 {
		t.Fatalf("replacement dispatches = %d, want 1", len(newDispatches))
	}
	assertNoAssignedRuns(t, conn3.stream, 120*time.Millisecond)
	if liveConn3.RunCount() != 2 || liveConn3.DrainingCount() != 0 {
		t.Fatalf("upgraded reconnect after drain confirmation: RunCount=%d DrainingCount=%d, want 2, 0", liveConn3.RunCount(), liveConn3.DrainingCount())
	}
}

func TestDisconnectedRunnerExpiresAndDispatchTimeoutFinalizes(t *testing.T) {
	mem, h, alice := setupReconnectWorkflowFixture(t)

	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: optionalSubject(alice), Account: "ciorg", Name: "t420-expiry", Runtime: workflowRunnerRuntime, Version: "0.5.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}

	// 1. Genuinely disconnected runner: acked lease expires via HandleSchedulerTick
	//    AND concurrent RenewLease prevents false expiration via ExpireLeaseIfStale.
	runLeaseID := triggerReconnectRun(t, alice, h)
	claimedLease, _, err := mem.Workflows.ClaimRunnerRun(alice, runLeaseID, runner.GetId(), "inst-gone", "lease-gone", 0, 5*time.Second, 30*time.Millisecond)
	if err != nil {
		t.Fatalf("ClaimRunnerRun(lease): %v", err)
	}
	if err := mem.Workflows.AckDispatch(alice, runLeaseID, claimedLease.ExecutionEpoch); err != nil {
		t.Fatalf("AckDispatch: %v", err)
	}
	// While fresh (or renewed), ExpireLeaseIfStale must NOT expire the lease.
	if err := mem.Workflows.RenewLease(alice, runLeaseID, claimedLease.ExecutionEpoch, 30*time.Millisecond); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if expired, err := mem.Workflows.ExpireLeaseIfStale(alice, runLeaseID, claimedLease.ExecutionEpoch, "lease_expired", time.Now().UTC()); err != nil || expired {
		t.Fatalf("ExpireLeaseIfStale(fresh lease) = (%v, %v), want (false, nil)", expired, err)
	}

	// Wait past the 30ms TTL without renewing -> HandleSchedulerTick must expire it and finalize invocation.
	time.Sleep(50 * time.Millisecond)
	if _, err := h.Workflow.Engine.HandleSchedulerTick(alice, workflows.TickRequest{}); err != nil {
		t.Fatalf("HandleSchedulerTick(lease_expired): %v", err)
	}
	expiredRun, err := mem.Workflows.GetRun(alice, runLeaseID)
	if err != nil {
		t.Fatalf("GetRun(lease): %v", err)
	}
	if expiredRun.Phase != "completed" || expiredRun.Conclusion != "infra_error" || expiredRun.Reason != "lease_expired" {
		t.Fatalf("expired lease run = %+v, want completed/infra_error/lease_expired", expiredRun)
	}
	invLease, err := mem.Workflows.GetInvocation(alice, expiredRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(lease): %v", err)
	}
	if invLease.Status != "infra_error" {
		t.Fatalf("invocation status after lease_expired = %q, want infra_error", invLease.Status)
	}

	// 2. Unacknowledged dispatch expires via HandleSchedulerTick and MUST route
	//    through OnRunFinalized (updating invocation status and freeing runner hub slot).
	conn := h.Runner.hub.RegisterDaemon(runner.GetId(), "inst-dispatch-timeout", 2)
	defer h.Runner.hub.UnregisterDaemon(conn)

	runDispatchID := triggerReconnectRun(t, alice, h)
	if !conn.TryReserveRun(runDispatchID) {
		t.Fatal("expected TryReserveRun to succeed")
	}
	if _, _, err := mem.Workflows.ClaimRunnerRun(alice, runDispatchID, runner.GetId(), "inst-dispatch-timeout", "lease-dispatch", 0, 25*time.Millisecond, 5*time.Minute); err != nil {
		t.Fatalf("ClaimRunnerRun(dispatch): %v", err)
	}
	time.Sleep(45 * time.Millisecond)
	if _, err := h.Workflow.Engine.HandleSchedulerTick(alice, workflows.TickRequest{}); err != nil {
		t.Fatalf("HandleSchedulerTick(dispatch_timeout): %v", err)
	}
	dispatchRun, err := mem.Workflows.GetRun(alice, runDispatchID)
	if err != nil {
		t.Fatalf("GetRun(dispatch): %v", err)
	}
	if dispatchRun.Phase != "completed" || dispatchRun.Conclusion != "infra_error" || dispatchRun.Reason != "dispatch_timeout" {
		t.Fatalf("dispatch_timeout run = %+v, want completed/infra_error/dispatch_timeout", dispatchRun)
	}
	invDispatch, err := mem.Workflows.GetInvocation(alice, dispatchRun.InvocationID)
	if err != nil {
		t.Fatalf("GetInvocation(dispatch): %v", err)
	}
	if invDispatch.Status != "infra_error" {
		t.Fatalf("invocation status after dispatch_timeout = %q, want infra_error (OnRunFinalized must run)", invDispatch.Status)
	}
	if conn.RunCount() != 0 {
		t.Fatalf("conn.RunCount() after dispatch_timeout OnRunFinalized = %d, want 0", conn.RunCount())
	}
}

func TestSupersededRootRunRemovedFromActiveQueue(t *testing.T) {
	mem, h, alice := setupReconnectWorkflowFixture(t)

	oldRunID := triggerReconnectRun(t, alice, h)
	oldRun, err := mem.Workflows.GetRun(alice, oldRunID)
	if err != nil {
		t.Fatalf("GetRun(old): %v", err)
	}
	if oldRun.Phase != "queued" {
		t.Fatalf("initial run phase = %q, want queued", oldRun.Phase)
	}

	// Replace the queued root run (simulating a rerun superseding a queued attempt).
	newRun := oldRun
	newRun.ID = oldRunID + "_rerun"
	newRun.Attempt = oldRun.Attempt + 1
	newRun.RerunOf = oldRunID
	newRun.Phase = "queued"
	newRun.Conclusion = "none"
	newRun.Reason = "none"
	if _, err := mem.Workflows.ReplaceRootRun(alice, oldRun.InvocationID, oldRunID, newRun, true); err != nil {
		t.Fatalf("ReplaceRootRun: %v", err)
	}

	updatedOld, err := mem.Workflows.GetRun(alice, oldRunID)
	if err != nil {
		t.Fatalf("GetRun(updatedOld): %v", err)
	}
	if updatedOld.Phase != "completed" || updatedOld.WaitingReason != "none" || updatedOld.Conclusion != "canceled" || updatedOld.Reason != "superseded" || updatedOld.SupersededByRunID != newRun.ID {
		t.Fatalf("superseded root run = %+v, want completed/none/canceled/superseded by %s", updatedOld, newRun.ID)
	}

	claimable, err := mem.Workflows.ListClaimableRunnerRuns(alice, 50)
	if err != nil {
		t.Fatalf("ListClaimableRunnerRuns: %v", err)
	}
	if len(claimable) != 1 || claimable[0].ID != newRun.ID {
		t.Fatalf("ListClaimableRunnerRuns = %+v, want only %s", claimable, newRun.ID)
	}
}

func TestRunnerHeartbeatRejectsForeignRunLeaseRenewal(t *testing.T) {
	mem, h, alice := setupReconnectWorkflowFixture(t)
	mallory := asUser(t, h, "user_mallory", "mallory")

	// Register alice's victim runner and claim a run with a short lease TTL.
	victimRunner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "alice",
		Name:      "alice-runner",
		Runtime:   workflowRunnerRuntime,
		Version:   "0.6.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner(victim): %v", err)
	}
	victimRunID := triggerReconnectRun(t, alice, h)
	claimedRun, origLease, err := mem.Workflows.ClaimRunnerRun(
		alice, victimRunID, victimRunner.GetId(), "inst-alice", "lease-alice-1",
		0, 5*time.Minute, 80*time.Millisecond,
	)
	if err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}
	if err := mem.Workflows.AckDispatch(alice, victimRunID, claimedRun.ExecutionEpoch); err != nil {
		t.Fatalf("AckDispatch: %v", err)
	}

	// Mallory connects a foreign runner and sends a Heartbeat claiming alice's active run.
	malloryConn := openReconnectRunnerStream(t, mallory, h, &corev1.RegisterRunner{
		Name:               "mallory-runner",
		Runtime:            workflowRunnerRuntime,
		Version:            "0.6.0",
		InstanceId:         "inst-mallory",
		Concurrency:        2,
		ActiveRunsReported: true,
	})
	defer malloryConn.close(t)

	malloryConn.stream.in <- &corev1.RunnerMessage{
		Payload: &corev1.RunnerMessage_Heartbeat{
			Heartbeat: &corev1.Heartbeat{
				ActiveRunsReported: true,
				ActiveRuns: []*corev1.ActiveRunnerRun{
					{
						RunId:          victimRunID,
						ExecutionEpoch: int32(claimedRun.ExecutionEpoch),
						LeaseId:        origLease.LeaseID,
					},
				},
			},
		},
	}

	// Wait past the original 80ms lease TTL; if mallory renewed the lease, it would be extended by defaultRunnerLeaseTTL (90s).
	time.Sleep(120 * time.Millisecond)

	leasesAfter, err := mem.Workflows.ListActiveRunnerLeases(alice, victimRunner.GetId(), "")
	if err != nil || len(leasesAfter) != 1 {
		t.Fatalf("ListActiveRunnerLeases = (%+v, %v), want 1 lease", leasesAfter, err)
	}
	if leasesAfter[0].LeaseExpiresAt.After(origLease.LeaseExpiresAt) {
		t.Fatalf("foreign runner heartbeat renewed victim lease: before=%v after=%v", origLease.LeaseExpiresAt, leasesAfter[0].LeaseExpiresAt)
	}

	// Confirm the foreign runner did not track the victim run in its DaemonConn.
	if hubConn, ok := h.Runner.hub.Daemon(malloryConn.runnerID); ok && hubConn.RunCount() != 0 {
		t.Fatalf("foreign runner tracked unowned run: RunCount=%d, want 0", hubConn.RunCount())
	}

	// Confirm ExpireLeaseIfStale still expires the unrenewed victim lease normally.
	if _, err := h.Workflow.Engine.HandleSchedulerTick(alice, workflows.TickRequest{}); err != nil {
		t.Fatalf("HandleSchedulerTick: %v", err)
	}
	expiredRun, err := mem.Workflows.GetRun(alice, victimRunID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if expiredRun.Phase != "completed" || expiredRun.Reason != "lease_expired" {
		t.Fatalf("victim run after stale lease tick = %+v, want completed/lease_expired", expiredRun)
	}
}
