package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/doorbell"
	"gitslice.io/gitslice/server/storage"
)

// A detached workflow runner is told where the doorbell is, counts as online while it
// waits there, and the server rings when a workflow run is queued for it.
func TestStandbyPollUsesTheDoorbellAndQueuedChecksRingIt(t *testing.T) {
	rung := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			RunnerID string `json:"runner_id"`
			DaemonID string `json:"daemon_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		id := msg.RunnerID
		if id == "" {
			id = msg.DaemonID
		}
		rung <- id
		_, _ = w.Write([]byte(`{"listening":1}`))
	}))
	defer srv.Close()

	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	bell, err := doorbell.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	handlers.setDoorbell(bell)

	first, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{Name: "ci", Runtime: workflowRunnerRuntime})
	if err != nil || first.DoorbellUrl != "ws"+strings.TrimPrefix(srv.URL, "http")+"/wait" || !strings.HasPrefix(first.DoorbellToken, "gsdb1."+first.RunnerId+".") || first.SafetyPollAfterMs != 0 {
		t.Fatalf("first poll (DoorbellOpen=false) = %v, %v; want SafetyPollAfterMs=0 until DoorbellOpen=true", first, err)
	}
	second, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{Name: "ci", Runtime: workflowRunnerRuntime, DoorbellOpen: true})
	if err != nil || second.SafetyPollAfterMs != doorbellSafetyPoll.Milliseconds() {
		t.Fatalf("second poll (DoorbellOpen=true) = %v, %v; want SafetyPollAfterMs=%d", second, err, doorbellSafetyPoll.Milliseconds())
	}
	if err := mem.Runners.SetRunnerStatus(ctx, first.RunnerId, "online"); err != nil {
		t.Fatal(err)
	}
	gotRunner, err := mem.Runners.GetRunner(ctx, first.RunnerId)
	if err != nil || gotRunner.GetStatus() != "online" {
		t.Fatalf("runner with DoorbellOpen=true should be online: %+v, %v", gotRunner, err)
	}

	putChecksForPoolTest(t, mem, "c1")
	ref, _ := poolSlice(t, ctx, mem, "bell", []string{first.RunnerId})
	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	createDispatchTestPatchsetV2(t, ctx, handlers, ref, base.CommitId, "/acme/payment/bell/a.go", "package bell\n", "bell")
	select {
	case runnerID := <-rung:
		if runnerID != first.RunnerId {
			t.Fatalf("rang for %s, want %s", runnerID, first.RunnerId)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the doorbell was not rung")
	}
}

type countingDoorbellLease struct {
	storage.LeaseCoordinator
	probed atomic.Int32
}

func (c *countingDoorbellLease) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	c.probed.Add(1)
	return c.LeaseCoordinator.TryAcquireLease(ctx, name, owner, ttl)
}

func TestDoorbellPreservesStandbyWhenConnectedOnPeerReplica(t *testing.T) {
	rung := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			RunnerID string `json:"runner_id"`
			DaemonID string `json:"daemon_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		id := msg.RunnerID
		if id == "" {
			id = msg.DaemonID
		}
		rung <- id
		// Zero doorbell listeners (runner is connected via Connect stream to pod-b, not doorbell).
		_, _ = w.Write([]byte(`{"listening":0}`))
	}))
	defer srv.Close()

	mem, handlers := newMemoryHandlers()
	leaseProbeCounter := &countingDoorbellLease{LeaseCoordinator: mem.Coordinator}
	handlers.Runner.leases = leaseProbeCounter
	handlers.Runner.nodeID = "pod-a"
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	bell, err := doorbell.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	handlers.setDoorbell(bell)

	d, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "remote-ci",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an idle peer replica ("pod-b") holding a live Connect stream and
	// setting an hourly standby_until + daemon_conn lease.
	if err := mem.Runners.SetRunnerStandby(ctx, d.Id, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")
	base, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchset(t, ctx, handlers, base.CommitId, "doorbell peer test", "/acme/payment/bell_peer.go", "package payment\n")
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_doorbell_peer",
		AccountID:      "acme",
		WorkflowID:     "payment/unit",
		RevisionDigest: "sha256:rev_doorbell_peer",
		EventID:        "wev_doorbell_peer",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_doorbell_peer",
		InvocationID:    "winv_doorbell_peer",
		AccountID:       "acme",
		WorkflowID:      "payment/unit",
		Folder:          "/acme/payment",
		Action:          "bash",
		ExecutionTarget: "runner",
		TrustClass:      "pool",
		ChangesetID:     cs.Id,
		PatchsetID:      ps.Id,
		Phase:           "queued",
	}); err != nil {
		t.Fatal(err)
	}
	ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.DaemonConnLeaseName(d.Id), "pod-b:conn", time.Hour)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(pod-b) = (%v, %v)", ok, err)
	}

	// 1. Recently active online runner: read-only check returns true with 0 worker_leases probe writes.
	if !handlers.Runner.runnerConnectedElsewhere(ctx, d.Id) {
		t.Fatal("expected runnerConnectedElsewhere=true for recently active remote runner")
	}
	if got := leaseProbeCounter.probed.Load(); got != 0 {
		t.Fatalf("worker_leases probed %d times for recently active runner, want 0", got)
	}

	handlers.Runner.ringDaemon(ctx, d.Id, 1)
	select {
	case <-rung:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for doorbell ring")
	}
	time.Sleep(30 * time.Millisecond)

	got, err := mem.Runners.GetRunner(ctx, d.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetStatus() != "online" {
		t.Fatalf("runner status after peer-connected doorbell ring = %q, want online", got.GetStatus())
	}

	// 2. Even if status/last_seen isn't fresh, an active pod-b daemon_conn lease still protects it.
	if err := mem.Runners.SetRunnerStatus(ctx, d.Id, "offline"); err != nil {
		t.Fatal(err)
	}
	if !handlers.Runner.runnerConnectedElsewhere(ctx, d.Id) {
		t.Fatal("expected runnerConnectedElsewhere=true while pod-b holds daemon_conn lease")
	}
	if leaseProbeCounter.probed.Load() == 0 {
		t.Fatal("expected daemon_conn lease probe to run when read-only signals were not fresh")
	}

	// 3. Releasing pod-b's lease confirms runnerConnectedElsewhere flips to false so dead standby runners are cleared.
	_ = mem.Coordinator.ReleaseLease(ctx, storage.DaemonConnLeaseName(d.Id), "pod-b:conn")
	if handlers.Runner.runnerConnectedElsewhere(ctx, d.Id) {
		t.Fatal("expected runnerConnectedElsewhere=false once lease released and runner not recently active")
	}
}

func TestQueuedWorkflowRunRingsDoorbellAndStandbyPollDetectsIt(t *testing.T) {
	rung := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			RunnerID string `json:"runner_id"`
			DaemonID string `json:"daemon_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		id := msg.RunnerID
		if id == "" {
			id = msg.DaemonID
		}
		rung <- id
		_, _ = w.Write([]byte(`{"listening":1}`))
	}))
	defer srv.Close()

	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	bell, err := doorbell.New(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	handlers.setDoorbell(bell)

	// Register a standby runner for alice's account with label "ci" (detached, not connected on hub).
	poll1, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name:         "standby-auto",
		Runtime:      workflowRunnerRuntime,
		DoorbellOpen: true,
		Metadata:     &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"ci"}},
	})
	if err != nil {
		t.Fatalf("StandbyPoll(initial): %v", err)
	}
	if poll1.GetPending() {
		t.Fatal("expected Pending=false before any workflow run is queued")
	}
	runner, err := mem.Runners.GetRunner(ctx, poll1.GetRunnerId())
	if err != nil {
		t.Fatalf("GetRunner: %v", err)
	}
	account := runner.GetAccount()

	// Seed a compiled workflow revision requiring pool label ["ci"] and a queued run.
	wf := workflowspec.CompiledWorkflow{
		ID:           "ci-job",
		LocalName:    "ci-job",
		Account:      account,
		Folder:       "/" + account,
		Enabled:      true,
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn: &workflowspec.RunsOn{
			TrustClass: workflowspec.TrustClassPool,
			Labels:     []string{"ci"},
		},
		Bash: &workflowspec.BashSpec{Run: "echo ok"},
	}
	revDigest := workflowspec.ComputeRevisionDigest(&wf)
	wf.RevisionDigest = revDigest
	specBytes, _ := json.Marshal(wf)
	if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        account,
		WorkflowID:       "ci-job",
		CompiledSpecJSON: string(specBytes),
		CreatedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_standby_wake_1",
		AccountID:      account,
		WorkflowID:     "ci-job",
		RevisionDigest: revDigest,
		EventID:        "wev_standby_wake_1",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation: %v", err)
	}
	queuedRun := storage.WorkflowRunRecord{
		ID:              "wrun_standby_wake_1",
		InvocationID:    "winv_standby_wake_1",
		EventID:         "wev_standby_wake_1",
		AccountID:       account,
		WorkflowID:      "ci-job",
		Folder:          "/" + account,
		EventKind:       "manual",
		Action:          "bash",
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
		Phase:           "queued",
	}
	if err := mem.Workflows.CreateRootRun(ctx, queuedRun); err != nil {
		t.Fatalf("CreateRootRun: %v", err)
	}

	// Register a second detached runner on the same account with a non-matching
	// label ("deploy"); neither wakeWorkflowRunners nor StandbyPoll should wake it.
	nonMatchingPoll, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name:         "standby-deploy-only",
		Runtime:      workflowRunnerRuntime,
		DoorbellOpen: true,
		Metadata:     &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"deploy"}},
	})
	if err != nil {
		t.Fatalf("StandbyPoll(non-matching): %v", err)
	}
	if nonMatchingPoll.GetPending() {
		t.Fatal("expected StandbyPoll Pending=false for runner with non-matching label [deploy] when only [ci] run is queued")
	}

	// wakeWorkflowRunners must ring the matching detached standby runner's doorbell
	// and skip the non-matching [deploy] runner.
	handlers.Runner.wakeWorkflowRunners(ctx, queuedRun)
	select {
	case gotID := <-rung:
		if gotID != poll1.GetRunnerId() {
			t.Fatalf("doorbell rang for %q, want %q", gotID, poll1.GetRunnerId())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected wakeWorkflowRunners to ring the detached standby runner's doorbell")
	}
	select {
	case extraID := <-rung:
		if extraID == nonMatchingPoll.GetRunnerId() {
			t.Fatalf("wakeWorkflowRunners unexpectedly rang non-matching [deploy] runner %s", extraID)
		}
	case <-time.After(150 * time.Millisecond):
	}

	// Subsequent StandbyPoll must report Pending=true so the matching runner reconnects immediately.
	poll2, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name:         "standby-auto",
		Runtime:      workflowRunnerRuntime,
		DoorbellOpen: true,
		Metadata:     &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"ci"}},
	})
	if err != nil {
		t.Fatalf("StandbyPoll(after queue): %v", err)
	}
	if !poll2.GetPending() || poll2.GetEligibleQueued() < 1 {
		t.Fatalf("expected StandbyPoll Pending=true EligibleQueued>=1, got pending=%v eligible=%d", poll2.GetPending(), poll2.GetEligibleQueued())
	}

	// Also verify a detached runner from another account exposed to this
	// account's home slice gets its doorbell rung when a pool run queues.
	if _, err := mem.Slices.Create(ctx, "user_alice", &corev1.SliceRef{Account: account, Slice: "home"}, []string{"/" + account}, "private", 0); err != nil {
		_ = err
	}
	if homeSlice, err := mem.Slices.Resolve(ctx, &corev1.SliceRef{Account: account, Slice: "home"}); err == nil && homeSlice != nil {
		bobCtx := asUser(t, handlers, "user_bob_bell", "bobbell")
		bobPoll, err := handlers.Runner.StandbyPoll(bobCtx, &corev1.StandbyPollRequest{
			Name:         "bob-shared-runner",
			Runtime:      workflowRunnerRuntime,
			DoorbellOpen: true,
			Metadata:     &corev1.RunnerMetadata{Os: "linux", Arch: "amd64", Labels: []string{"ci"}},
		})
		if err != nil {
			t.Fatalf("StandbyPoll(bob): %v", err)
		}
		if err := mem.Runners.ExposeRunner(ctx, bobPoll.GetRunnerId(), homeSlice.GetId(), optionalSubject(bobCtx)); err != nil {
			t.Fatalf("ExposeRunner(bob -> home): %v", err)
		}
		handlers.Runner.wakeWorkflowRunners(ctx, queuedRun)
		gotBob := false
		deadline := time.After(3 * time.Second)
		for !gotBob {
			select {
			case gotID := <-rung:
				if gotID == bobPoll.GetRunnerId() {
					gotBob = true
				}
			case <-deadline:
				t.Fatalf("expected wakeWorkflowRunners to ring exposed cross-account runner %s", bobPoll.GetRunnerId())
			}
		}
	}
}
