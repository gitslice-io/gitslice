package service

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type notifyingBus struct {
	clusterbus.Bus
	subscribed chan struct{}
	once       sync.Once
}

func (b *notifyingBus) Subscribe(fn func(clusterbus.Signal)) func() {
	unsub := b.Bus.Subscribe(fn)
	b.once.Do(func() { close(b.subscribed) })
	return unsub
}

func newTwoReplicaCluster(t *testing.T) (*memory.Stores, *clusterbus.MemoryNetwork, *Handlers, *Handlers, func()) {
	t.Helper()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	dispatcherA := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Auth:       mem.Auth,
	}, events.Options{})
	wfStoreA := events.WrapWorkflows(mem.Workflows, dispatcherA)
	engineA := NewWorkflowEngine(WorkflowEngineStores{
		Auth:          mem.Auth,
		Workflows:     wfStoreA,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Repository:    mem.Repository,
		Runners:       mem.Runners,
		Projectors:    mem.Projectors,
		Notifications: mem.Notifications,
		Objects:       mem.Objects,
	}, WorkflowEngineOptions{
		EmitEvent: func(ctx context.Context, ev storage.Event) error {
			_, err := mem.Events.AppendEvent(ctx, ev)
			if err == nil {
				dispatcherA.Nudge()
			}
			return err
		},
		NudgeDispatcher: dispatcherA.Nudge,
	})
	dispatcherA.SetConsumers(engineA, nil)

	engineB := NewWorkflowEngine(WorkflowEngineStores{
		Auth:          mem.Auth,
		Workflows:     mem.Workflows,
		Changesets:    mem.Changesets,
		Slices:        mem.Slices,
		Repository:    mem.Repository,
		Runners:       mem.Runners,
		Projectors:    mem.Projectors,
		Notifications: mem.Notifications,
		Objects:       mem.Objects,
	}, WorkflowEngineOptions{})

	storesA := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: events.WrapChangesets(mem.Changesets, dispatcherA),
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    mem.Runners,
		Workflows:  wfStoreA,
		Projectors: mem.Projectors,
	}
	storesB := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    mem.Runners,
		Workflows:  mem.Workflows,
		Projectors: mem.Projectors,
	}
	net := clusterbus.NewMemoryNetwork()
	busA := &notifyingBus{Bus: net.Node("pod-a"), subscribed: make(chan struct{})}
	busB := &notifyingBus{Bus: net.Node("pod-b"), subscribed: make(chan struct{})}
	podA := New(storesA, mem.Objects, nil, Options{ClusterBus: busA, WorkflowEngine: engineA})
	podB := New(storesB, mem.Objects, nil, Options{ClusterBus: busB, WorkflowEngine: engineB})

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		podA.Runner.runClusterBus(ctx)
	}()
	go func() {
		defer wg.Done()
		podB.Runner.runClusterBus(ctx)
	}()
	for name, ch := range map[string]chan struct{}{"pod-a": busA.subscribed, "pod-b": busB.subscribed} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			cancel()
			wg.Wait()
			t.Fatalf("timed out waiting for %s cluster bus subscription", name)
		}
	}
	stop := func() {
		cancel()
		wg.Wait()
	}
	return mem, net, podA, podB, stop
}

func TestClusterBusCrossReplicaCheckDispatchCancelAndLogs(t *testing.T) {
	mem, _, podA, podB, stop := newTwoReplicaCluster(t)
	defer stop()

	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	if _, err := podA.Slice.CreateSlice(ctx, &corev1.CreateSliceRequest{
		Ref:           &corev1.SliceRef{Account: "acme", Slice: "payment"},
		IncludedPaths: []string{"/acme/payment"},
	}); err != nil {
		t.Fatalf("create slice: %v", err)
	}
	baseCommit := "commit_base_ha"
	seedPathInMemoryRepo(t, mem, baseCommit, "/acme/payment/.gitslice/config.yaml",
		"version: 2\nchecks:\n  unit:\n    required: true\n    runs_on: pool\n    container:\n      image: alpine\n    run: \"echo ok\"\n")

	// Register workflow runner and connect it ONLY to podB.
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "ci-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("register runner: %v", err)
	}
	if _, err := podA.Runner.SetAccountRunnerPool(ctx, &corev1.SetAccountRunnerPoolRequest{
		Account:  "acme",
		RunnerId: runner.Id,
	}); err != nil {
		t.Fatalf("attach account runner: %v", err)
	}

	connB := podB.Runner.hub.RegisterDaemon(runner.Id, storage.InstanceKey(runner.Id, "inst-b"), 4)
	defer podB.Runner.hub.UnregisterDaemon(connB)

	// 1. Create a changeset + patchset on podA -> triggers WorkflowEngine on podA,
	//    which wakes podB via ClusterBus KindWorkflowRunQueued to dispatch AssignRuns to connB.
	cs, ps := createStandaloneChangesetWithPatchset(t, ctx, podA, baseCommit, "HA check test", "/acme/payment/app.go", "package payment\n")
	dispatched := waitForPoolAssignRuns(t, connB)
	if len(dispatched.Runs) != 1 || dispatched.Runs[0].WorkflowId != "payment/unit" {
		t.Fatalf("unexpected AssignRuns message on podB: %+v", dispatched)
	}
	runID := dispatched.Runs[0].RunId
	epoch := dispatched.Runs[0].ExecutionEpoch

	// 2. Watch live run logs and run status updates on podA while runner streams logs to podB.
	logCh, unsubLog := podA.watch.Subscribe("runlog:" + runID)
	defer unsubLog()
	runCh, unsubRun := podA.watch.Subscribe("wrun:" + runID)
	defer unsubRun()

	podB.Runner.handleWorkflowRunUpdate(ctx, runner.Id, connB, &corev1.WorkflowRunUpdate{
		RunId:          runID,
		ExecutionEpoch: epoch,
		ClientSeq:      1,
		Stream:         "stdout",
		LogChunk:       "running unit tests...\n",
	})
	select {
	case sig := <-logCh:
		if sig.Kind != "run.log" || sig.RunID != runID {
			t.Fatalf("unexpected cross-replica log signal: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cross-replica run log signal on podA")
	}
	logsResp, err := podA.Workflow.ListRunLogs(ctx, &corev1.ListRunLogsRequest{RunId: runID})
	if err != nil || len(logsResp.GetLogs()) != 1 || logsResp.GetLogs()[0].GetChunk() != "running unit tests...\n" {
		t.Fatalf("podA ListRunLogs = (%+v, %v), want running unit tests", logsResp, err)
	}

	// 3. Cancel from podA -> podB receives CancelAssignedRun on connB and podA observes run.updated.
	if _, err := podA.Workflow.CancelRun(ctx, &corev1.CancelRunRequest{RunId: runID, Reason: "test_cancel"}); err != nil {
		t.Fatalf("podA CancelRun: %v", err)
	}
	canceled := waitForPoolCancelRun(t, connB)
	if canceled.GetRunId() != runID {
		t.Fatalf("unexpected cancel payload: %+v", canceled)
	}
	select {
	case sig := <-runCh:
		if sig.Kind != "run.updated" || sig.RunID != runID {
			t.Fatalf("unexpected run.updated signal after cancel: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("podA watch did not receive run.updated for canceled run %s (cs %s, ps %s)", runID, cs.Id, ps.Id)
	}

	// 4. Verify cross-replica completion notification on a second run finalized on podB.
	cs2, ps2 := createStandaloneChangesetWithPatchset(t, ctx, podA, baseCommit, "HA complete test", "/acme/payment/app2.go", "package payment\n")
	dispatched2 := waitForPoolAssignRuns(t, connB)
	run2ID := dispatched2.Runs[0].RunId
	epoch2 := dispatched2.Runs[0].ExecutionEpoch
	run2Ch, unsubRun2 := podA.watch.Subscribe("wrun:" + run2ID)
	defer unsubRun2()

	podB.Runner.handleWorkflowRunUpdate(ctx, runner.Id, connB, &corev1.WorkflowRunUpdate{
		RunId:          run2ID,
		ExecutionEpoch: epoch2,
		ClientSeq:      1,
		Conclusion:     "success",
		ExitCode:       0,
		Final:          true,
	})
	select {
	case sig := <-run2Ch:
		if sig.Kind != "run.updated" || sig.RunID != run2ID {
			t.Fatalf("unexpected cross-replica completion signal: %+v", sig)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("podA did not receive cross-replica completion signal for run %s (cs %s, ps %s)", run2ID, cs2.Id, ps2.Id)
	}
}

func TestClusterBusCommitPublishedNudgesPeerCommitHydrator(t *testing.T) {
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private")

	net := clusterbus.NewMemoryNetwork()
	busA := net.Node("pod-a")
	busB := &notifyingBus{Bus: net.Node("pod-b"), subscribed: make(chan struct{})}

	dagB := commitgraph.New()
	commitRepoB := commitgraph.WrapRepository(mem.Repository, dagB)
	gateB := activity.NewAlwaysAwake()
	hydratorB := commitgraph.NewHydrator(commitRepoB, storage.DefaultTargetRef, gateB)

	storesA := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    mem.Runners,
		Workflows:  mem.Workflows,
	}
	storesB := storesA
	storesB.Repository = commitRepoB

	podA := New(storesA, mem.Objects, nil, Options{ClusterBus: busA, NodeID: "pod-a"})
	podB := New(storesB, mem.Objects, nil, Options{
		ClusterBus: busB,
		NodeID:     "pod-b",
		OnCommitPublished: func(string) {
			hydratorB.Nudge()
		},
	})

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		podB.Runner.runClusterBus(runCtx)
	}()
	go func() {
		defer wg.Done()
		hydratorB.Run(runCtx)
	}()
	defer func() {
		cancelRun()
		wg.Wait()
	}()

	select {
	case <-busB.subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for podB cluster bus subscription")
	}

	// Land a new commit on podA via mem.Changesets and broadcast KindCommitPublished on podA's bus.
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	refBefore, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchset(t, ctx, podA, refBefore.CommitId, "cluster dag sync", "/acme/payment/dag.go", "package payment\n")
	if _, err := podA.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset: %v", err)
	}
	if n, err := mem.Changesets.PublishPending(ctx, 10); err != nil || n != 1 {
		t.Fatalf("PublishPending = (%d, %v), want (1, nil)", n, err)
	}
	refAfter, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	if dagB.HasCommit(refAfter.CommitId) {
		t.Fatalf("expected podB IdDag to not yet have %s before KindCommitPublished", refAfter.CommitId)
	}

	if err := busA.Publish(ctx, clusterbus.Signal{
		Kind:   clusterbus.KindCommitPublished,
		Target: storage.DefaultTargetRef,
	}); err != nil {
		t.Fatalf("busA.Publish(KindCommitPublished): %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !dagB.HasCommit(refAfter.CommitId) {
		if time.Now().After(deadline) {
			t.Fatalf("podB IdDag did not hydrate commit %s after KindCommitPublished signal", refAfter.CommitId)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
