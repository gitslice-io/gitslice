package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitcompat"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/events"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

func TestPublicSliceProposalsAllowedWithComputeGates(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_outsider", "outsider")

	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "docs"}, []string{"/acme/docs"}, "public")

	dispatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer dispatchSrv.Close()

	engine := NewWorkflowEngine(WorkflowEngineStores{
		Auth:       mem.Auth,
		Workflows:  mem.Workflows,
		Changesets: mem.Changesets,
		Slices:     mem.Slices,
		Repository: mem.Repository,
		Runners:    mem.Runners,
		Projectors: mem.Projectors,
		Objects:    mem.Objects,
	}, WorkflowEngineOptions{
		DispatchURL:         dispatchSrv.URL,
		DispatchSecret:      "test-dispatch-secret",
		AllowPrivateTargets: true,
	})

	var pushedRefs []string
	mirrors := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC) },
	}
	mirrors.SetChangesetPusher(GitMirrorChangesetPusher(
		func(_ context.Context, _ string, _ string, _ gitcompat.MirrorTarget, spec gitcompat.ChangesetMirrorSpec) (*gitcompat.ChangesetMirrorResult, error) {
			pushedRefs = append(pushedRefs, spec.Ref)
			return &gitcompat.ChangesetMirrorResult{GitSHA: "deadbeef1234", Ref: spec.Ref, Subdir: "acme/docs"}, nil
		},
		func(_ context.Context, _ string, _ string, _ gitcompat.MirrorTarget, _ string) error {
			return nil
		},
	))

	dispatcher := events.NewDispatcher(events.Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Auth:       mem.Auth,
	}, events.Options{
		Workflows: engine,
		Mirrors:   mirrors,
	})

	stores := Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: events.WrapChangesets(mem.Changesets, dispatcher),
		Repository: mem.Repository,
		Slices:     events.WrapSlices(mem.Slices, dispatcher),
		Runners:    mem.Runners,
		Workflows:  events.WrapWorkflows(mem.Workflows, dispatcher),
		Projectors: mem.Projectors,
	}
	h := New(stores, mem.Objects, nil, Options{WorkflowEngine: engine})

	alice := subjectCtx("user_alice")
	outsider := subjectCtx("user_outsider")

	// Register and attach a CI runner to acme/docs.
	runner, err := mem.Runners.RegisterRunner(alice, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "acme-ci",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if _, err := h.Runner.SetSliceRunnerPool(alice, &corev1.SetSliceRunnerPoolRequest{
		Slice:    docsRef,
		RunnerId: runner.GetId(),
	}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}

	// Enable draft changeset Git mirroring on acme/docs.
	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://127.0.0.1/acme/docs.git",
		Branch:             "main",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "gitslice/cs-",
		CreatedBy:          "user_alice",
	}); err != nil {
		t.Fatalf("PutGitMirror: %v", err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: time.Now().UTC()})

	// Seed README.md, worker.js, a v2 check in config.yaml, and a v2 workflow before clearing seed mirror pushes.
	commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/README.md", "hello\n")
	commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/worker.js", "export default { async onEvent() {} };\n")
	commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/workflows/draft-hook.yaml", `version: 2
on: [changeset.created, changeset.updated, changeset.abandoned]
runs_on: hosted
worker:
  entry: ./worker.js
`)
	headCommit := commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/config.yaml", `version: 2
checks:
  docs-lint:
    required: true
    runs_on: pool
    container:
      image: alpine
    run: echo ok
`)
	projRunner := projector.NewRunner(projector.Config{
		Repo:        mem.Repository,
		Checkpoints: mem.Projectors,
	})
	projRunner.Register(engine.NewWorkflowProjector())
	if _, err := projRunner.RunOnce(ctx); err != nil {
		t.Fatalf("project workflows: %v", err)
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce seed: %v", err)
	}
	pushedRefs = nil

	// Signed-in outsider can upload blobs, validate workspace diffs, create, update, rename, and abandon their own draft on the public slice.
	blobResp, err := h.Blob.UploadBlob(outsider, &corev1.UploadBlobRequest{
		Slice: docsRef,
		Data:  []byte("external contribution\n"),
	})
	if err != nil {
		t.Fatalf("outsider UploadBlob on public slice: %v", err)
	}
	if _, err := h.Workspace.ValidateWorkspaceDiff(outsider, &corev1.ValidateWorkspaceDiffRequest{
		Workspace:    &corev1.WorkspaceRef{Id: "acme/docs"},
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/docs/guide.md",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("outsider ValidateWorkspaceDiff on public slice: %v", err)
	}

	outCS, err := h.Changeset.CreateChangeset(outsider, &corev1.CreateChangesetRequest{
		AuthoringSlice: docsRef,
		BaseCommitId:   headCommit,
		Title:          "docs: typo fix",
	})
	if err != nil {
		t.Fatalf("outsider CreateChangeset on public slice: %v", err)
	}
	outPS, err := h.Changeset.UpdateChangeset(outsider, &corev1.UpdateChangesetRequest{
		ChangesetId:  outCS.GetId(),
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/docs/guide.md",
			BlobId:      blobResp.GetBlobId(),
			ContentHash: blobResp.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("outsider UpdateChangeset on public slice: %v", err)
	}
	if _, err := h.Changeset.UpdateChangesetInfo(outsider, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: outCS.GetId(),
		Title:       proto.String("docs: typo fix (updated)"),
	}); err != nil {
		t.Fatalf("outsider UpdateChangesetInfo: %v", err)
	}

	// Gate 1, 2 & 3: Drain event queue -> NO check workflow runs, NO non-check workflow runs, and NO draft mirror pushes for external public proposer.
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider draft: %v", err)
	}
	outRuns, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:   "acme",
		ChangesetID: outCS.GetId(),
		PatchsetID:  outPS.GetId(),
	})
	if err != nil {
		t.Fatalf("ListRuns outsider: %v", err)
	}
	if len(outRuns) != 0 {
		t.Fatalf("expected 0 auto-dispatched workflow runs for external public proposer, got %d (%+v)", len(outRuns), outRuns)
	}
	if len(pushedRefs) != 0 {
		t.Fatalf("expected 0 mirrored draft refs pushed for external public proposer, got %v", pushedRefs)
	}

	// Outsider remains blocked from submit, review, check report/allow, and mutating alice's changeset.
	_, err = h.Changeset.SubmitChangeset(outsider, &corev1.SubmitChangesetRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider SubmitChangeset")
	_, err = h.Changeset.ApproveChangeset(outsider, &corev1.ApproveChangesetRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider ApproveChangeset")
	_, err = h.Check.ReportCheck(outsider, &corev1.ReportExternalCheckRequest{ChangesetId: outCS.GetId(), CheckKey: "docs/docs-lint", Status: "passed"})
	wantCode(t, err, codes.PermissionDenied, "outsider ReportCheck")
	_, err = h.Check.AllowPatchsetSecrets(outsider, &corev1.AllowPatchsetSecretsRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider AllowPatchsetSecrets")

	aliceCS, alicePS := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, docsRef, headCommit, "alice draft", "/acme/docs/alice.md", "alice\n")
	_, err = h.Changeset.UpdateChangesetInfo(outsider, &corev1.UpdateChangesetInfoRequest{ChangesetId: aliceCS.GetId(), Title: proto.String("hijack")})
	wantCode(t, err, codes.PermissionDenied, "outsider UpdateChangesetInfo on alice's changeset")
	_, err = h.Changeset.AbandonChangeset(outsider, &corev1.AbandonChangesetRequest{ChangesetId: aliceCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider AbandonChangeset on alice's changeset")

	// Outsider CAN abandon their own draft changeset (and still triggers 0 workflows).
	if _, err := h.Changeset.AbandonChangeset(outsider, &corev1.AbandonChangesetRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("outsider AbandonChangeset own draft: %v", err)
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider abandon: %v", err)
	}
	outAllRuns, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:   "acme",
		ChangesetID: outCS.GetId(),
	})
	if err != nil {
		t.Fatalf("ListRuns after abandon: %v", err)
	}
	if len(outAllRuns) != 0 {
		t.Fatalf("expected 0 workflow runs after outsider abandon, got %d", len(outAllRuns))
	}

	// Explicit slice owner (alice) DOES get automatic check workflow dispatch, non-check workflow runs, and draft mirroring.
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce alice draft: %v", err)
	}
	aliceCheckRuns, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:   "acme",
		WorkflowID:  "docs/docs-lint",
		ChangesetID: aliceCS.GetId(),
		PatchsetID:  alicePS.GetId(),
	})
	if err != nil {
		t.Fatalf("alice check ListRuns: %v", err)
	}
	if len(aliceCheckRuns) == 0 {
		t.Fatal("expected check workflow run dispatched for slice owner alice")
	}
	aliceHookRuns, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		AccountID:   "acme",
		WorkflowID:  "docs/draft-hook",
		ChangesetID: aliceCS.GetId(),
	})
	if err != nil {
		t.Fatalf("alice draft-hook ListRuns: %v", err)
	}
	if len(aliceHookRuns) == 0 {
		t.Fatal("expected draft-hook workflow run dispatched for slice owner alice")
	}
	if len(pushedRefs) == 0 {
		t.Fatal("expected draft git mirror push for slice owner alice")
	}
}
