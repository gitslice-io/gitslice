package service

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/clusterbus"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type fakeCheckLogStream struct {
	ctx  context.Context
	logs chan *corev1.CheckRunLog
}

func (f *fakeCheckLogStream) Context() context.Context { return f.ctx }
func (f *fakeCheckLogStream) Send(log *corev1.CheckRunLog) error {
	f.logs <- log
	return nil
}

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
	engineA := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree: TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
	})
	dispatcherA := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Checks:     mem.Checks,
		Auth:       mem.Auth,
	}, events.Options{
		Automations: engineA,
	})
	storesA := Stores{
		Auth:        mem.Auth,
		Blobs:       mem.Blobs,
		Changesets:  events.WrapChangesets(mem.Changesets, dispatcherA),
		Repository:  mem.Repository,
		Slices:      mem.Slices,
		Agents:      mem.Agents,
		Checks:      events.WrapChecks(mem.Checks, dispatcherA),
		Automations: mem.Automations,
	}
	storesB := Stores{
		Auth:        mem.Auth,
		Blobs:       mem.Blobs,
		Changesets:  mem.Changesets,
		Repository:  mem.Repository,
		Slices:      mem.Slices,
		Agents:      mem.Agents,
		Checks:      mem.Checks,
		Automations: mem.Automations,
	}
	net := clusterbus.NewMemoryNetwork()
	busA := &notifyingBus{Bus: net.Node("pod-a"), subscribed: make(chan struct{})}
	busB := &notifyingBus{Bus: net.Node("pod-b"), subscribed: make(chan struct{})}
	podA := New(storesA, mem.Objects, nil, Options{ClusterBus: busA, AutomationEngine: engineA})
	podB := New(storesB, mem.Objects, nil, Options{ClusterBus: busB})

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		podA.Agent.runClusterBus(ctx)
	}()
	go func() {
		defer wg.Done()
		podB.Agent.runClusterBus(ctx)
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
	// Seed automations.yaml in the repository so rebuildRunChecksMessage succeeds.
	baseCommit := "commit_base_ha"
	seedPathInMemoryRepo(t, mem, baseCommit, "/acme/payment/.gitslice/automations.yaml", "version: 1\nautomations:\n  unit:\n    on: [changeset.created, changeset.updated]\n    action:\n      bash:\n        image: alpine\n        run: \"echo ok\"\n")

	// Register daemon and connect it ONLY to podB.
	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "ci-runner",
		Runtime:   "ci",
	})
	if err != nil {
		t.Fatalf("register daemon: %v", err)
	}
	if _, err := podA.Slice.SetAccountCIDaemon(ctx, &corev1.SetAccountCIDaemonRequest{
		Account:  "acme",
		DaemonId: daemon.Id,
	}); err != nil {
		t.Fatalf("attach account ci daemon: %v", err)
	}

	connB := podB.Agent.hub.RegisterDaemon(daemon.Id, storage.InstanceKey(daemon.Id, "inst-b"), 4)
	defer podB.Agent.hub.UnregisterDaemon(connB)

	// 1. Create a changeset + patchset on podA -> triggers handOut on podA,
	//    which wakes podB via ClusterBus to dispatch RunChecks to connB.
	cs, ps := createStandaloneChangesetWithPatchset(t, ctx, podA, baseCommit, "HA check test", "/acme/payment/app.go", "package payment\n")
	var dispatched *corev1.RunChecks
	select {
	case msg := <-connB.Send:
		dispatched = msg.GetRunChecks()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for podB to dispatch queued check from podA")
	}
	if dispatched == nil || len(dispatched.Checks) != 1 || dispatched.Checks[0].Name != "payment/unit" {
		t.Fatalf("unexpected RunChecks message on podB: %+v", dispatched)
	}
	runID := dispatched.Checks[0].RunId

	// 2. User streams live check logs from podA while daemon sends logs & pass
	//    status to podB.
	streamCtx, cancelStream := context.WithTimeout(ctx, 3*time.Second)
	defer cancelStream()
	logStream := &fakeCheckLogStream{ctx: streamCtx, logs: make(chan *corev1.CheckRunLog, 8)}
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- podA.Check.streamCheckRun(&corev1.StreamCheckRunRequest{RunId: runID}, logStream)
	}()
	time.Sleep(20 * time.Millisecond)

	podB.Agent.handleCheckRunUpdate(ctx, daemon.Id, connB, &corev1.CheckRunUpdate{
		RunId:     runID,
		ClientSeq: 1,
		Stream:    "stdout",
		LogChunk:  "running unit tests...\n",
		Status:    "running",
	})
	select {
	case chunk := <-logStream.logs:
		if chunk.GetChunk() != "running unit tests...\n" {
			t.Fatalf("unexpected log chunk: %q", chunk.GetChunk())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cross-replica check log chunk on podA")
	}

	// 3. Cancel from podA -> podB receives CancelCheckRun on connB.
	podA.Check.dispatcher.cancelCheckRun(&corev1.CheckRun{Id: runID, DaemonId: daemon.Id})
	var canceled *corev1.CancelCheckRun
	for i := 0; i < 4 && canceled == nil; i++ {
		select {
		case msg := <-connB.Send:
			canceled = msg.GetCancelCheck()
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for cross-replica CancelCheckRun on podB")
		}
	}
	if canceled == nil || canceled.RunId != runID {
		t.Fatalf("unexpected cancel payload: %+v", canceled)
	}

	// Complete the run on podB -> podA's StreamCheckRun exits cleanly.
	podB.Agent.handleCheckRunUpdate(ctx, daemon.Id, connB, &corev1.CheckRunUpdate{
		RunId:     runID,
		ClientSeq: 2,
		Status:    "passed",
		ExitCode:  0,
		Final:     true,
	})
	select {
	case err := <-streamDone:
		if err != nil {
			t.Fatalf("StreamCheckRun returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("StreamCheckRun on podA did not terminate after podB completed run %s (cs %s, ps %s)", runID, cs.Id, ps.Id)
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
		Agents:     mem.Agents,
		Checks:     mem.Checks,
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
		podB.Agent.runClusterBus(runCtx)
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
