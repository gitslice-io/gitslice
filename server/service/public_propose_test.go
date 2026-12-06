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
	"gitslice.io/gitslice/server/internal/automations"
	"gitslice.io/gitslice/server/internal/events"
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

	engine := automations.NewEngine(automations.Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
	}, automations.Options{
		Tree:                TreeFiles{Repository: mem.Repository, Objects: mem.Objects},
		DispatchURL:         dispatchSrv.URL,
		DispatchSecret:      "test-dispatch-secret",
		AllowPrivateTargets: true,
		DispatchClient:      dispatchSrv.Client(),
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
		Checks:     mem.Checks,
		Auth:       mem.Auth,
	}, events.Options{
		Automations: engine,
		Mirrors:     mirrors,
	})

	stores := Stores{
		Auth:        mem.Auth,
		Blobs:       mem.Blobs,
		Changesets:  events.WrapChangesets(mem.Changesets, dispatcher),
		Repository:  mem.Repository,
		Slices:      events.WrapSlices(mem.Slices, dispatcher),
		Agents:      mem.Agents,
		Checks:      events.WrapChecks(mem.Checks, dispatcher),
		Automations: mem.Automations,
	}
	h := New(stores, mem.Objects, nil, Options{AutomationEngine: engine})

	alice := subjectCtx("user_alice")
	outsider := subjectCtx("user_outsider")

	// Register and attach a CI daemon to acme/docs.
	daemon, err := mem.Agents.RegisterDaemon(alice, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "acme-ci",
		Runtime:   "bash",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	if _, err := h.Slice.SetSliceCIDaemon(alice, &corev1.SetSliceCIDaemonRequest{
		Slice:    docsRef,
		DaemonId: daemon.Id,
	}); err != nil {
		t.Fatalf("SetSliceCIDaemon: %v", err)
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

	// Seed README.md, worker.js, and unified automations.yaml before clearing seed mirror pushes.
	commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/README.md", "hello\n")
	commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/worker.js", "export default { async onEvent() {} };\n")
	headCommit := commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/automations.yaml", `version: 1
automations:
  draft-hook:
    on: [changeset.created, changeset.updated, changeset.abandoned]
    action:
      worker: ./worker.js
  docs-lint:
    on: [changeset.created, changeset.updated]
    action:
      bash:
        image: alpine
        run: echo ok
`)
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

	// Gate 1: NO CI check runs are auto-enqueued for outsider's patchset.
	runs, err := mem.Checks.ListCheckRuns(ctx, outCS.GetId(), outPS.GetId())
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("expected 0 auto-dispatched check runs for external public proposer, got %d (%+v)", len(runs), runs)
	}

	// Gate 2 & 3: Drain event queue -> NO automation runs created and NO draft mirror pushes made.
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider draft: %v", err)
	}
	autoRuns, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account:     "acme",
		ChangesetID: outCS.GetId(),
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns: %v", err)
	}
	if len(autoRuns) != 0 {
		t.Fatalf("expected 0 automation runs for external public proposer, got %d (%+v)", len(autoRuns), autoRuns)
	}
	if len(pushedRefs) != 0 {
		t.Fatalf("expected 0 mirrored draft refs pushed for external public proposer, got %v", pushedRefs)
	}

	// Outsider remains blocked from submit, review, check report/allow, and mutating alice's changeset.
	_, err = h.Changeset.SubmitChangeset(outsider, &corev1.SubmitChangesetRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider SubmitChangeset")
	_, err = h.Changeset.ApproveChangeset(outsider, &corev1.ApproveChangesetRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider ApproveChangeset")
	_, err = h.Changeset.ReportCheckResult(outsider, &corev1.ReportCheckResultRequest{ChangesetId: outCS.GetId(), CheckName: "docs-lint", Status: "pass"})
	wantCode(t, err, codes.PermissionDenied, "outsider ReportCheckResult")
	_, err = h.Check.AllowPatchsetSecrets(outsider, &corev1.AllowPatchsetSecretsRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider AllowPatchsetSecrets")

	aliceCS, alicePS := createStandaloneChangesetWithPatchsetForSlice(t, alice, h, docsRef, headCommit, "alice draft", "/acme/docs/alice.md", "alice\n")
	_, err = h.Changeset.UpdateChangesetInfo(outsider, &corev1.UpdateChangesetInfoRequest{ChangesetId: aliceCS.GetId(), Title: proto.String("hijack")})
	wantCode(t, err, codes.PermissionDenied, "outsider UpdateChangesetInfo on alice's changeset")
	_, err = h.Changeset.AbandonChangeset(outsider, &corev1.AbandonChangesetRequest{ChangesetId: aliceCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider AbandonChangeset on alice's changeset")

	// Outsider CAN abandon their own draft changeset (and still triggers 0 automations).
	if _, err := h.Changeset.AbandonChangeset(outsider, &corev1.AbandonChangesetRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("outsider AbandonChangeset own draft: %v", err)
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider abandon: %v", err)
	}
	autoRuns, err = mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account:     "acme",
		ChangesetID: outCS.GetId(),
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns after abandon: %v", err)
	}
	if len(autoRuns) != 0 {
		t.Fatalf("expected 0 automation runs after outsider abandon, got %d", len(autoRuns))
	}

	// Explicit slice owner (alice) DOES get automatic CI check dispatch, automation runs, and draft mirroring.
	aliceRuns, err := mem.Checks.ListCheckRuns(ctx, aliceCS.GetId(), alicePS.GetId())
	if err != nil {
		t.Fatalf("alice ListCheckRuns: %v", err)
	}
	if len(aliceRuns) == 0 {
		t.Fatal("expected CI check run dispatched for slice owner alice")
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce alice draft: %v", err)
	}
	aliceAutoRuns, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account:     "acme",
		ChangesetID: aliceCS.GetId(),
	})
	if err != nil {
		t.Fatalf("alice ListAutomationRuns: %v", err)
	}
	if len(aliceAutoRuns) == 0 {
		t.Fatal("expected automation runs dispatched for slice owner alice")
	}
	if len(pushedRefs) == 0 {
		t.Fatal("expected draft git mirror push for slice owner alice")
	}
}
