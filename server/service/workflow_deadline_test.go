package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/workflows"
	"gitslice.io/gitslice/server/storage"
)

func TestRunnerClaimResetsExecutionDeadlineFromStartedAt(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	mem, handlers, engine, aliceCtx := setupWorkflowV2TestEnv(t, dispatchSrv.URL, "deadline-runner-secret")
	mem.AddAccountRole("user_alice", "acme", "owner")

	baseCommit := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/.gitslice/config.yaml": `version: 2
defaults:
  runs_on: pool
  container:
    image: golang:1.24
checks:
  fast-unit:
    timeout: 2m
    paths: ["**/*.go"]
    run: "go test ./..."
`,
		"/acme/payment/app.go": "package payment\nconst V = 1\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, baseCommit)

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	sliceObj, err := handlers.Slice.ResolveSlice(aliceCtx, &corev1.ResolveSliceRequest{Ref: sliceRef})
	if err != nil {
		t.Fatalf("ResolveSlice: %v", err)
	}
	cs, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "queue wait deadline test",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	blobResp, err := handlers.Blob.UploadBlob(aliceCtx, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	cs, _ = handlers.Changeset.GetChangeset(aliceCtx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})

	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_dl_runner_1",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceObj.GetId(),
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, storage.EventEntities{Changeset: cs, Slice: sliceObj}, nil); err != nil {
		t.Fatalf("FanOut: %v", err)
	}

	runs, _, err := mem.Workflows.ListRuns(aliceCtx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		Limit:       10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%+v, %v), want 1 run", runs, err)
	}
	queued := runs[0]
	if queued.Deadline == nil {
		t.Fatalf("expected non-nil queued deadline")
	}
	// Queued run must get the queue wait TTL (~2h), NOT the 2m execution timeout.
	if rem := queued.Deadline.Sub(queued.CreatedAt); rem < defaultQueueWaitTTL-time.Minute || rem > defaultQueueWaitTTL+time.Minute {
		t.Fatalf("queued deadline offset = %s, want ~%s", rem, defaultQueueWaitTTL)
	}

	// Simulate waiting 10 minutes in the queue (5x the 2m execution timeout):
	// scheduler tick must NOT mark the queued run timed_out.
	if overdue, err := mem.Workflows.ListExpiredRunDeadlines(aliceCtx, queued.CreatedAt.Add(10*time.Minute), 10); err != nil || len(overdue) != 0 {
		t.Fatalf("ListExpiredRunDeadlines(+10m queued) = (%+v, %v), want empty", overdue, err)
	}

	// Connect an online pool runner and dispatch the queued run.
	runner, err := mem.Runners.RegisterRunner(aliceCtx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "pool-runner-dl",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if err := mem.Runners.ExposeRunner(aliceCtx, runner.GetId(), sliceObj.GetId(), "user_alice"); err != nil {
		t.Fatalf("ExposeRunner: %v", err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(aliceCtx, sliceObj.GetId(), []string{runner.GetId()}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}
	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), "inst-dl", 1)
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	handlers.Runner.dispatchQueuedForRunner(aliceCtx, runner.GetId(), conn)

	claimed, err := mem.Workflows.GetRun(aliceCtx, queued.ID)
	if err != nil {
		t.Fatalf("GetRun(claimed): %v", err)
	}
	if claimed.Phase != "running" || claimed.StartedAt == nil || claimed.Deadline == nil {
		t.Fatalf("claimed run = %+v, want phase=running with started_at and deadline", claimed)
	}
	// Execution deadline MUST now be started_at + 2m (the workflow execution timeout).
	execBudget := claimed.Deadline.Sub(*claimed.StartedAt)
	if execBudget < 2*time.Minute-5*time.Second || execBudget > 2*time.Minute+5*time.Second {
		t.Fatalf("running execution budget (deadline - started_at) = %s, want ~2m", execBudget)
	}
	// Scheduler tick right after claim must NOT expire the running run.
	if _, err := engine.HandleSchedulerTick(aliceCtx, workflows.TickRequest{}); err != nil {
		t.Fatalf("HandleSchedulerTick: %v", err)
	}
	stillRunning, err := mem.Workflows.GetRun(aliceCtx, queued.ID)
	if err != nil || stillRunning.Phase != "running" {
		t.Fatalf("run after immediate tick = (%s, %v), want running", stillRunning.Phase, err)
	}
	// Once past started_at + 2m, ListExpiredRunDeadlines MUST catch the running run.
	overdue, err := mem.Workflows.ListExpiredRunDeadlines(aliceCtx, claimed.StartedAt.Add(2*time.Minute+time.Second), 10)
	if err != nil || len(overdue) != 1 || overdue[0].ID != queued.ID {
		t.Fatalf("ListExpiredRunDeadlines(started_at+2m1s) = (%+v, %v), want [%s]", overdue, err, queued.ID)
	}
}

func TestHostedStartRunResetsExecutionDeadlineFromStartedAt(t *testing.T) {
	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	mem, handlers, engine, aliceCtx := setupWorkflowV2TestEnv(t, dispatchSrv.URL, "deadline-hosted-secret")
	mem.AddAccountRole("user_alice", "acme", "owner")

	baseCommit := commitFilesToMain(t, aliceCtx, handlers, map[string]string{
		"/acme/payment/.gitslice/workflows/hosted-check.yaml": `version: 2
on:
  changeset:
    paths: ["**/*.go"]
timeout: 3m
checks:
  hosted-check:
    required: true
    from: explicit
runs_on: hosted
worker:
  entry: .gitslice/check.js
`,
		"/acme/payment/.gitslice/check.js": "export default { async onEvent() {} };\n",
		"/acme/payment/app.go":             "package payment\nconst V = 1\n",
	})
	projectWorkflowsAtHead(t, aliceCtx, mem, engine, baseCommit)

	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	sliceObj, err := handlers.Slice.ResolveSlice(aliceCtx, &corev1.ResolveSliceRequest{Ref: sliceRef})
	if err != nil {
		t.Fatalf("ResolveSlice: %v", err)
	}
	cs, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "hosted deadline test",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	blobResp, err := handlers.Blob.UploadBlob(aliceCtx, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(aliceCtx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/app.go",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	cs, _ = handlers.Changeset.GetChangeset(aliceCtx, &corev1.GetChangesetRequest{ChangesetId: cs.GetId()})

	if err := engine.FanOut(aliceCtx, storage.Event{
		ID:             "evt_dl_hosted_1",
		Kind:           storage.EventChangesetUpdated,
		AccountID:      "acme",
		ActorSubjectID: "user_alice",
		SliceID:        sliceObj.GetId(),
		ChangesetID:    cs.GetId(),
		PatchsetID:     ps.GetId(),
		CommitID:       baseCommit,
		TargetRef:      storage.DefaultTargetRef,
	}, storage.EventEntities{Changeset: cs, Slice: sliceObj}, nil); err != nil {
		t.Fatalf("FanOut: %v", err)
	}

	runs, _, err := mem.Workflows.ListRuns(aliceCtx, storage.WorkflowRunFilter{
		ChangesetID: cs.GetId(),
		PatchsetID:  ps.GetId(),
		Limit:       10,
	})
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns = (%+v, %v), want 1 run", runs, err)
	}
	queued := runs[0]
	if queued.Deadline == nil || queued.Deadline.Sub(queued.CreatedAt) < defaultQueueWaitTTL-time.Minute {
		t.Fatalf("queued hosted run deadline = %v (created %v), want ~+%s", queued.Deadline, queued.CreatedAt, defaultQueueWaitTTL)
	}

	startedResp, err := handlers.WorkflowRun.StartRun(context.Background(), &corev1.StartWorkflowRunRequest{
		RunId:         queued.ID,
		DispatcherKey: "deadline-hosted-secret",
	})
	if err != nil {
		t.Fatalf("StartRun: %v", err)
	}
	started, err := mem.Workflows.GetRun(aliceCtx, queued.ID)
	if err != nil {
		t.Fatalf("GetRun(started): %v", err)
	}
	if started.StartedAt == nil || started.Deadline == nil {
		t.Fatalf("started hosted run missing started_at or deadline: %+v", started)
	}
	execBudget := started.Deadline.Sub(*started.StartedAt)
	if execBudget < 3*time.Minute-5*time.Second || execBudget > 3*time.Minute+5*time.Second {
		t.Fatalf("hosted execution budget = %s, want ~3m", execBudget)
	}
	if gotMs, wantMs := startedResp.GetDeadlineUnixMs(), started.Deadline.UTC().UnixMilli(); gotMs != wantMs {
		t.Fatalf("StartRun DeadlineUnixMs = %d, want %d", gotMs, wantMs)
	}
}
