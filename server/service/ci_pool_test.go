package service

import (
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

// Pools of workflow runners and epoch-fenced claims on runs.

func putChecksForPoolTest(t *testing.T, mem *memory.Stores, names ...string) {
	t.Helper()
	content := "version: 2\nchecks:\n"
	for _, name := range names {
		content += "  " + name + ":\n    required: true\n    runs_on: pool\n    container:\n      image: alpine\n    run: \"echo " + name + "\"\n"
	}
	data := []byte(content)
	hash := objectid.RawContentHash(data)
	mem.PutObject(objectstore.BlobKey(hash), data)
	mem.PutCommitWithFiles("commit_with_pool_checks", []storage.FileEntry{{
		Path:        "/acme/.gitslice/config.yaml",
		BlobID:      objectid.BlobID(data),
		ContentHash: hash,
		Mode:        0o100644,
		Size:        int64(len(data)),
	}}, []string{"/acme/.gitslice/config.yaml"})
}

// registerPoolRunners registers workflow runners under acme and returns their IDs.
func registerPoolRunners(t *testing.T, ctx context.Context, mem *memory.Stores, names ...string) []string {
	t.Helper()
	ids := make([]string, 0, len(names))
	for _, name := range names {
		r, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
			SubjectID: "user_alice",
			Account:   "acme",
			Name:      name,
			Runtime:   workflowRunnerRuntime,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.GetId())
	}
	return ids
}

// poolSlice makes a slice whose runner pool is runnerIDs, each exposed to it.
func poolSlice(t *testing.T, ctx context.Context, mem *memory.Stores, name string, runnerIDs []string) (*corev1.SliceRef, *corev1.Slice) {
	t.Helper()
	ref := &corev1.SliceRef{Account: "acme", Slice: name}
	slice := mem.PutSliceWithSubmitSettings(ref, []string{"/acme/payment/" + name}, "private", 0)
	if _, _, err := mem.Runners.SetSliceRunnerPool(ctx, slice.Id, runnerIDs); err != nil {
		t.Fatal(err)
	}
	for _, runnerID := range runnerIDs {
		if err := mem.Runners.ExposeRunner(ctx, runnerID, slice.Id, "user_alice"); err != nil {
			t.Fatal(err)
		}
	}
	return ref, slice
}

func noMessage(t *testing.T, conn *runnerhub.DaemonConn) {
	t.Helper()
	select {
	case msg := <-conn.Send:
		t.Fatalf("unexpected message: %v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestProcessesOfADaemonShareItsRunsByTheirSlots(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putChecksForPoolTest(t, mem, "c1", "c2", "c3")
	runnerID := registerPoolRunners(t, ctx, mem, "runner-1")[0]
	ref, _ := poolSlice(t, ctx, mem, "slots", []string{runnerID})
	hub := handlers.Runner.hub
	p1 := hub.RegisterDaemon(runnerID, storage.InstanceKey(runnerID, "p1"), 1)
	p2 := hub.RegisterDaemon(runnerID, storage.InstanceKey(runnerID, "p2"), 1)
	defer hub.UnregisterDaemon(p1)
	defer hub.UnregisterDaemon(p2)

	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/slots/a.go", "package slots\n", "slots")

	first := waitForPoolAssignRuns(t, p1)
	second := waitForPoolAssignRuns(t, p2)
	if len(first.Runs) != 1 || len(second.Runs) != 1 || first.Runs[0].RunId == second.Runs[0].RunId {
		t.Fatalf("each process should get one run: p1 %v, p2 %v", first.Runs, second.Runs)
	}
	noMessage(t, p1)
	noMessage(t, p2)

	// p1 finishes: freeing its slot allows it to claim the third run.
	if handlers.Runner.handleWorkflowRunUpdate(ctx, runnerID, p1, &corev1.WorkflowRunUpdate{
		RunId:          first.Runs[0].RunId,
		ExecutionEpoch: first.Runs[0].ExecutionEpoch,
		ClientSeq:      1,
		Final:          true,
		Conclusion:     "success",
		ExitCode:       0,
	}) {
		handlers.Runner.dispatchQueuedForRunner(ctx, runnerID, p1)
	}
	third := waitForPoolAssignRuns(t, p1)
	if len(third.Runs) != 1 || third.Runs[0].RunId == first.Runs[0].RunId || third.Runs[0].RunId == second.Runs[0].RunId {
		t.Fatalf("p1's next run = %v", third.Runs)
	}
	noMessage(t, p2)
}

func TestRunsGoToTheFirstReachableDaemonOfThePool(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putChecksForPoolTest(t, mem, "c1")
	ids := registerPoolRunners(t, ctx, mem, "runner-a", "runner-b")
	ref, _ := poolSlice(t, ctx, mem, "failover", ids)
	b := handlers.Runner.hub.RegisterDaemon(ids[1], storage.InstanceKey(ids[1], ""), 0)
	defer handlers.Runner.hub.UnregisterDaemon(b)

	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, patchset := createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/failover/a.go", "package failover\n", "failover")
	sent := waitForPoolAssignRuns(t, b)
	runs, err := handlers.Workflow.ListRuns(ctx, &corev1.ListRunsRequest{Account: "acme", ChangesetId: cs.Id, PatchsetId: patchset.Id})
	if err != nil || len(runs.Runs) != 1 || runs.Runs[0].AssignedRunnerId != ids[1] || sent.Runs[0].RunId != runs.Runs[0].Id {
		t.Fatalf("runs = %v, %v; want one run on runner-b (%s)", runs, err, ids[1])
	}
}

func TestARunWhoseProcessStopsRespondingExpiresLeaseAndCanBeRerun(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putChecksForPoolTest(t, mem, "c1")
	runnerID := registerPoolRunners(t, ctx, mem, "runner-1")[0]
	ref, _ := poolSlice(t, ctx, mem, "lapse", []string{runnerID})
	conn := handlers.Runner.hub.RegisterDaemon(runnerID, storage.InstanceKey(runnerID, "p1"), 0)
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, patchset := createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/lapse/a.go", "package lapse\n", "lapse")
	assigned := waitForPoolAssignRuns(t, conn).Runs[0]
	runID := assigned.RunId
	epoch := int(assigned.ExecutionEpoch)

	// Acknowledge dispatch, then let the lease lapse.
	handlers.Runner.handleWorkflowRunUpdate(ctx, runnerID, conn, &corev1.WorkflowRunUpdate{
		RunId:          runID,
		ExecutionEpoch: assigned.ExecutionEpoch,
		ClientSeq:      1,
		LogChunk:       "starting...\n",
	})
	if err := mem.Workflows.RenewLease(ctx, runID, epoch, time.Nanosecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)

	if _, err := handlers.Workflow.Engine.HandleSchedulerTick(ctx, workflows.TickRequest{}); err != nil {
		t.Fatalf("HandleSchedulerTick: %v", err)
	}

	expired, err := mem.Workflows.GetRun(ctx, runID)
	if err != nil {
		t.Fatal(err)
	}
	if expired.Phase != "completed" || expired.Conclusion != "infra_error" || expired.Reason != "lease_expired" {
		t.Fatalf("after lease lapse: phase=%q conclusion=%q reason=%q, want completed/infra_error/lease_expired",
			expired.Phase, expired.Conclusion, expired.Reason)
	}

	// Late log append with stale epoch from unresponsive process must fail.
	if _, _, err := mem.Workflows.AppendRunLog(ctx, runID, epoch, 2, "stdout", "late output\n"); err == nil {
		t.Fatalf("expected stale epoch AppendRunLog to fail after lease expiration")
	}

	// Rerunning creates attempt 2 and dispatches cleanly to the online runner.
	rerunResp, err := handlers.Workflow.RerunRun(ctx, &corev1.RerunRunRequest{RunId: runID})
	if err != nil {
		t.Fatalf("RerunRun: %v", err)
	}
	next := waitForPoolAssignRuns(t, conn)
	if len(next.Runs) != 1 || next.Runs[0].RunId != rerunResp.GetRun().GetId() {
		t.Fatalf("sent %v, want rerun %s (cs=%s ps=%s)", next.Runs, rerunResp.GetRun().GetId(), cs.Id, patchset.Id)
	}
}

func TestAQueuedRunIsPickedUpWhenARunnerConnects(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putChecksForPoolTest(t, mem, "c1")
	ids := registerPoolRunners(t, ctx, mem, "runner-a", "runner-b")
	ref, _ := poolSlice(t, ctx, mem, "stranded", ids)

	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	// Nobody is online yet: the run stays queued unassigned.
	cs, patchset := createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/stranded/a.go", "package stranded\n", "stranded")
	runs, err := handlers.Workflow.ListRuns(ctx, &corev1.ListRunsRequest{Account: "acme", ChangesetId: cs.Id, PatchsetId: patchset.Id})
	if err != nil || len(runs.Runs) != 1 || runs.Runs[0].Phase != "queued" || runs.Runs[0].AssignedRunnerId != "" {
		t.Fatalf("runs = %v, %v; want one queued unassigned run", runs, err)
	}

	// runner-b comes online and drains queued runs.
	b := handlers.Runner.hub.RegisterDaemon(ids[1], storage.InstanceKey(ids[1], ""), 0)
	defer handlers.Runner.hub.UnregisterDaemon(b)
	handlers.Runner.dispatchQueuedForRunner(ctx, ids[1], b)

	sent := waitForPoolAssignRuns(t, b)
	if sent.Runs[0].RunId != runs.Runs[0].Id {
		t.Fatalf("runner-b got %v, want %s", sent.Runs, runs.Runs[0].Id)
	}
	moved, err := mem.Workflows.GetRun(ctx, runs.Runs[0].Id)
	if err != nil || moved.AssignedRunnerID != ids[1] {
		t.Fatalf("run = %+v, %v; want AssignedRunnerID=%s", moved, err, ids[1])
	}
}

func TestSetSliceCIDaemonAddsAndRemovesPoolMembers(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "pool"}
	slice := mem.PutSlice(sliceRef, []string{"/acme/pool"}, "private")
	var ids []string
	for _, name := range []string{"ci-1", "ci-2", "ci-3"} {
		runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
			SubjectID: "user_alice", Account: "acme", Name: name, Runtime: workflowRunnerRuntime,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, runner.Id)
	}
	set := func(req *corev1.SetSliceRunnerPoolRequest) []string {
		t.Helper()
		req.Slice = sliceRef
		resp, err := handlers.Runner.SetSliceRunnerPool(alice, req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.RunnerIds
	}
	equal := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	if got := set(&corev1.SetSliceRunnerPoolRequest{RunnerId: ids[0]}); !equal(got, ids[:1]) {
		t.Fatalf("set = %v", got)
	}
	if got := set(&corev1.SetSliceRunnerPoolRequest{RunnerId: ids[1], Add: true}); !equal(got, ids[:2]) {
		t.Fatalf("add = %v", got)
	}
	if got := set(&corev1.SetSliceRunnerPoolRequest{RunnerId: ids[2], Add: true}); !equal(got, ids) {
		t.Fatalf("add = %v", got)
	}
	if got := set(&corev1.SetSliceRunnerPoolRequest{RunnerId: ids[0], Remove: true}); !equal(got, ids[1:]) {
		t.Fatalf("remove = %v", got)
	}
	poolIDs, poolNames, err := mem.Runners.GetSliceRunnerPool(alice, slice.Id)
	if err != nil || len(poolIDs) != 2 || poolIDs[0] != ids[1] || len(poolNames) != 2 || poolNames[0] != "ci-2" {
		t.Fatalf("pool = (%v, %v, %v); want ci-2 first", poolIDs, poolNames, err)
	}
	if got := set(&corev1.SetSliceRunnerPoolRequest{}); len(got) != 0 {
		t.Fatalf("clear = %v", got)
	}
}

func TestServerAutoPicksDaemonWithFreeCapacityAndSpreadsBatch(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putChecksForPoolTest(t, mem, "c1", "c2", "c3", "c4")
	ids := registerPoolRunners(t, ctx, mem, "runner-a", "runner-b")
	ref, _ := poolSlice(t, ctx, mem, "cap-spread", ids)

	// Both runners report a concurrency limit of 2 slots.
	a := handlers.Runner.hub.RegisterDaemon(ids[0], storage.InstanceKey(ids[0], "p1"), 2)
	b := handlers.Runner.hub.RegisterDaemon(ids[1], storage.InstanceKey(ids[1], "p1"), 2)
	defer handlers.Runner.hub.UnregisterDaemon(a)
	defer handlers.Runner.hub.UnregisterDaemon(b)

	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/cap-spread/a.go", "package spread\n", "cap-spread")

	collectRuns := func(conn *runnerhub.DaemonConn, want int) int {
		t.Helper()
		got := 0
		deadline := time.After(2 * time.Second)
		for got < want {
			select {
			case msg := <-conn.Send:
				if ar := msg.GetAssignRuns(); ar != nil {
					got += len(ar.Runs)
				}
			case <-deadline:
				return got
			}
		}
		return got
	}
	gotA := collectRuns(a, 2)
	gotB := collectRuns(b, 2)
	if gotA != 2 || gotB != 2 {
		t.Fatalf("expected 2 runs on runner-a and 2 on runner-b, got a=%d b=%d", gotA, gotB)
	}
	noMessage(t, a)
	noMessage(t, b)

	runs, err := handlers.Workflow.ListRuns(ctx, &corev1.ListRunsRequest{Account: "acme", ChangesetId: cs.Id, PatchsetId: ps.Id})
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, r := range runs.Runs {
		counts[r.AssignedRunnerId]++
	}
	if counts[ids[0]] != 2 || counts[ids[1]] != 2 {
		t.Fatalf("assigned runs by runner = %v, want 2 each", counts)
	}
}

func TestServerOverflowsToDaemonWithCapacityWhenPrimaryIsFull(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	putChecksForPoolTest(t, mem, "c1")
	ids := registerPoolRunners(t, ctx, mem, "runner-a", "runner-b")
	ref, _ := poolSlice(t, ctx, mem, "cap-overflow", ids)

	// runner-a has 1 slot and is already running 1 run; runner-b has 2 free slots.
	a := handlers.Runner.hub.RegisterDaemon(ids[0], storage.InstanceKey(ids[0], "p1"), 1)
	b := handlers.Runner.hub.RegisterDaemon(ids[1], storage.InstanceKey(ids[1], "p1"), 2)
	defer handlers.Runner.hub.UnregisterDaemon(a)
	defer handlers.Runner.hub.UnregisterDaemon(b)

	a.TrackRun("busy_run_1")
	defer a.UntrackRun("busy_run_1")

	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/cap-overflow/a.go", "package overflow\n", "overflow")

	sent := waitForPoolAssignRuns(t, b)
	if len(sent.Runs) != 1 {
		t.Fatalf("expected runner-b to receive overflow run, got %+v", sent.Runs)
	}
	noMessage(t, a)
}

func TestServerTracksStandbyMetadataConcurrencyOnRunner(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	rA, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "standby-a",
		Runtime:   workflowRunnerRuntime,
		Metadata:  &corev1.RunnerMetadata{Concurrency: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	rB, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "standby-b",
		Runtime:   workflowRunnerRuntime,
		Metadata:  &corev1.RunnerMetadata{Concurrency: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Runners.SetRunnerStandby(ctx, rA.Id, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := mem.Runners.SetRunnerStandby(ctx, rB.Id, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	listed, err := handlers.Runner.ListRunners(ctx, &corev1.ListRunnersRequest{ForAccount: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	gotConc := map[string]int32{}
	for _, r := range listed.GetRunners() {
		gotConc[r.GetId()] = r.GetMetadata().GetConcurrency()
	}
	if gotConc[rA.Id] != 1 || gotConc[rB.Id] != 4 {
		t.Fatalf("standby runner concurrencies = %v, want rA=1 rB=4", gotConc)
	}
}
