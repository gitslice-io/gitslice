package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/clusterbus"
	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
	stores := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Agents:     mem.Agents,
		Checks:     mem.Checks,
	}
	net := clusterbus.NewMemoryNetwork()
	busA := &notifyingBus{Bus: net.Node("pod-a"), subscribed: make(chan struct{})}
	busB := &notifyingBus{Bus: net.Node("pod-b"), subscribed: make(chan struct{})}
	podA := New(stores, mem.Objects, nil, Options{ClusterBus: busA})
	podB := New(stores, mem.Objects, nil, Options{ClusterBus: busB})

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
	// Seed checks.yaml in the repository so rebuildRunChecksMessage succeeds.
	baseCommit := "commit_base_ha"
	seedPathInMemoryRepo(t, mem, baseCommit, "/acme/payment/.gitslice/checks.yaml", "version: 1\nchecks:\n  unit:\n    run: \"echo ok\"\n")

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
