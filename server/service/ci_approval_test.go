package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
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
)

func TestApprovePatchsetCIUnlocksAutomationsChecksAndMirrorWithoutSecrets(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_outsider", "outsider")

	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "docs"}, []string{"/acme/docs"}, "public")
	// Bob is a non-admin slice writer; Alice is account owner/admin.
	if _, err := mem.Slices.SetMember(ctx, slice.Id, "user_bob", "writer", "user_alice"); err != nil {
		t.Fatalf("SetMember bob: %v", err)
	}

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
		Checks:              mem.Checks,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC) },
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
	bob := subjectCtx("user_bob")
	outsider := subjectCtx("user_outsider")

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

	headCommit := commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/automations.yaml", `version: 1
automations:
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

	// Outsider proposes patchset 1 touching a normal doc file.
	outCS, outPS1 := createStandaloneChangesetWithPatchsetForSlice(t, outsider, h, docsRef, headCommit, "docs: typo fix", "/acme/docs/guide.md", "hello\n")
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider ps1: %v", err)
	}

	// Before CI approval: GetChangeset reports required=true, approved=false; 0 automations/checks/mirrors.
	gotCS, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}
	ciStatus := gotCS.GetCiApprovalStatus()
	if ciStatus == nil || !ciStatus.GetRequired() || ciStatus.GetApproved() || ciStatus.GetTouchesSensitiveConfig() {
		t.Fatalf("unexpected initial CiApprovalStatus: %+v", ciStatus)
	}
	if len(pushedRefs) != 0 {
		t.Fatalf("expected 0 mirror pushes before CI approval, got %v", pushedRefs)
	}

	// Outsider cannot approve their own CI.
	_, err = h.Check.ApprovePatchsetCI(outsider, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "outsider ApprovePatchsetCI")

	// Slice writer (bob) approves CI for patchset 1.
	approveResp, err := h.Check.ApprovePatchsetCI(bob, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("bob ApprovePatchsetCI: %v", err)
	}
	if !approveResp.GetCreated() || approveResp.GetPatchsetId() != outPS1.GetId() || approveResp.GetAllowedBySubjectId() != "user_bob" {
		t.Fatalf("unexpected ApprovePatchsetCI response: %+v", approveResp)
	}

	// Second call is idempotent (created=false).
	approveResp2, err := h.Check.ApprovePatchsetCI(bob, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("second ApprovePatchsetCI: %v", err)
	}
	if approveResp2.GetCreated() {
		t.Fatalf("expected created=false on idempotent ApprovePatchsetCI")
	}

	// Drain event outbox -> automation run, daemon CheckRun, and draft mirror push are all triggered.
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce after ApprovePatchsetCI: %v", err)
	}
	autoRuns, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account:     "acme",
		ChangesetID: outCS.GetId(),
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns: %v", err)
	}
	if len(autoRuns) == 0 {
		t.Fatalf("expected automation runs after ApprovePatchsetCI, got 0")
	}
	checkRuns, err := mem.Checks.ListCheckRuns(ctx, outCS.GetId(), outPS1.GetId())
	if err != nil {
		t.Fatalf("ListCheckRuns: %v", err)
	}
	if len(checkRuns) == 0 {
		t.Fatalf("expected check runs queued after ApprovePatchsetCI, got 0")
	}
	if len(pushedRefs) != 1 {
		t.Fatalf("expected 1 draft mirror push after ApprovePatchsetCI, got %v", pushedRefs)
	}

	// Approving CI must NOT grant folder/account secrets.
	if h.Check.dispatcher.patchsetApprovedForGitsliceSecrets(ctx, outCS, slice, outPS1) {
		t.Fatalf("ApprovePatchsetCI must not grant folder secrets")
	}

	// GetChangeset reflects approved status.
	gotCS, err = h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset after approval: %v", err)
	}
	ciStatus = gotCS.GetCiApprovalStatus()
	if ciStatus == nil || !ciStatus.GetRequired() || !ciStatus.GetApproved() || ciStatus.GetApprovedBy() != "bob" {
		t.Fatalf("unexpected approved CiApprovalStatus: %+v", ciStatus)
	}

	// When outsider uploads patchset 2, patchset 2 is NOT approved and triggers no new mirror push or checks.
	pushedRefs = nil
	blob2, err := h.Blob.UploadBlob(outsider, &corev1.UploadBlobRequest{
		Slice: docsRef,
		Data:  []byte("FROM alpine\nRUN echo hi\n"),
	})
	if err != nil {
		t.Fatalf("UploadBlob ps2: %v", err)
	}
	outPS2, err := h.Changeset.UpdateChangeset(outsider, &corev1.UpdateChangesetRequest{
		ChangesetId:  outCS.GetId(),
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/docs/ops/ci/Dockerfile",
			BlobId:      blob2.GetBlobId(),
			ContentHash: blob2.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset ps2: %v", err)
	}
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce ps2: %v", err)
	}
	if len(pushedRefs) != 0 {
		t.Fatalf("expected 0 mirror pushes for unapproved patchset 2, got %v", pushedRefs)
	}
	ps2Checks, err := mem.Checks.ListCheckRuns(ctx, outCS.GetId(), outPS2.GetId())
	if err != nil {
		t.Fatalf("ListCheckRuns ps2: %v", err)
	}
	if len(ps2Checks) != 0 {
		t.Fatalf("expected 0 check runs for unapproved patchset 2, got %d", len(ps2Checks))
	}

	// Patchset 2 touches ops/ci/Dockerfile -> flagged sensitive, non-admin writer bob is rejected, account owner alice succeeds.
	gotCS2, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset ps2: %v", err)
	}
	ciStatus2 := gotCS2.GetCiApprovalStatus()
	if ciStatus2 == nil || !ciStatus2.GetRequired() || ciStatus2.GetApproved() || !ciStatus2.GetTouchesSensitiveConfig() || !strings.Contains(ciStatus2.GetSensitivePath(), "Dockerfile") {
		t.Fatalf("unexpected sensitive CiApprovalStatus on ps2: %+v", ciStatus2)
	}

	_, err = h.Check.ApprovePatchsetCI(bob, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "non-admin writer ApprovePatchsetCI on Dockerfile")

	if _, err := h.Check.ApprovePatchsetCI(alice, &corev1.ApprovePatchsetCIRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("account owner ApprovePatchsetCI on Dockerfile: %v", err)
	}
}
