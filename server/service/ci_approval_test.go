package service

import (
	"context"
	"errors"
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

	headCommit := commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/config.yaml", `version: 1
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

func TestAllowPatchsetSecretsUnlocksPublicSliceMirrorAndAutomations(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_outsider", "outsider")
	if _, err := mem.Auth.UpsertGitHubIdentity(ctx, storage.UpsertGitHubIdentityInput{
		SubjectID:    "user_outsider",
		Host:         "127.0.0.1",
		GitHubUserID: 303,
		GitHubLogin:  "outsider-gh",
		GitHubEmail:  "outsider@verified.example",
		Token:        "ghp_outsider_personal",
	}); err != nil {
		t.Fatalf("UpsertGitHubIdentity: %v", err)
	}

	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "docs"}, []string{"/acme/docs"}, "public")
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

	var pushedTokens []string
	mirrors := &gitmirror.Runner{
		Mirrors:             mem.GitMirrors,
		Slices:              mem.Slices,
		Changesets:          mem.Changesets,
		Checks:              mem.Checks,
		Events:              mem.Events,
		Auth:                mem.Auth,
		AllowPrivateTargets: true,
		Now:                 func() time.Time { return time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC) },
	}
	mirrors.SetChangesetPusher(GitMirrorChangesetPusher(
		func(_ context.Context, _ string, _ string, target gitcompat.MirrorTarget, spec gitcompat.ChangesetMirrorSpec) (*gitcompat.ChangesetMirrorResult, error) {
			pushedTokens = append(pushedTokens, target.Token)
			if target.Token == "ghp_outsider_personal" {
				return nil, errors.New("push changeset mirror ref: remote: Permission to acme/docs.git denied to outsider-gh.\nfatal: unable to access 'https://github.com/acme/docs.git/': The requested URL returned error: 403")
			}
			return &gitcompat.ChangesetMirrorResult{GitSHA: "feedface1234", Ref: spec.Ref, Subdir: "acme/docs"}, nil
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

	for _, sec := range []struct{ name, val string }{
		{name: "API_TOKEN", val: "super-secret-api"},
		{name: "MIRROR_TOKEN", val: "ghp_mirror_bot"},
	} {
		if _, err := h.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
			Account: "acme",
			Name:    sec.name,
			Value:   sec.val,
			Scope:   &corev1.SecretScope{Paths: []string{"/acme"}},
		}); err != nil {
			t.Fatalf("CreateSecret(%s): %v", sec.name, err)
		}
	}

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
	conn := h.Agent.hub.RegisterDaemon(daemon.Id, "inst-pub-allow-1", 4)
	t.Cleanup(func() { h.Agent.hub.UnregisterDaemon(conn) })

	if _, err := mem.GitMirrors.PutGitMirror(ctx, storage.GitMirror{
		SliceID:            slice.Id,
		URL:                "https://127.0.0.1/acme/docs.git",
		Branch:             "main",
		TokenSecret:        "MIRROR_TOKEN",
		MirrorChangesets:   true,
		ChangesetRefPrefix: "gitslice/cs-",
		PRIdentity:         storage.GitMirrorPRIdentityAuthor,
		CreatedBy:          "user_alice",
	}); err != nil {
		t.Fatalf("PutGitMirror: %v", err)
	}
	_ = mem.GitMirrors.FinishGitMirror(ctx, slice.Id, storage.GitMirrorPush{Seq: 1, OK: true, At: time.Now().UTC()})

	headCommit := commitSliceFile(t, alice, h, mem, docsRef, "/acme/docs/.gitslice/config.yaml", `version: 1
automations:
  docs-lint:
    on: [changeset.created, changeset.updated]
    secrets: [API_TOKEN]
    action:
      bash:
        image: alpine
        run: echo ok
  gh-ci:
    on: [changeset.mirrored]
    checks: [github-ci]
    action:
      worker: ci.js
`)
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce seed: %v", err)
	}
	pushedTokens = nil

	// Outsider proposes patchset 1 on the public slice.
	outCS, outPS1 := createStandaloneChangesetWithPatchsetForSlice(t, outsider, h, docsRef, headCommit, "docs: external fix", "/acme/docs/guide.md", "hello\n")
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce outsider ps1: %v", err)
	}
	if len(pushedTokens) != 0 {
		t.Fatalf("expected 0 mirror pushes before AllowPatchsetSecrets, got %v", pushedTokens)
	}

	// Writer (bob) calls AllowPatchsetSecrets directly WITHOUT calling ApprovePatchsetCI first.
	allowResp, err := h.Check.AllowPatchsetSecrets(bob, &corev1.AllowPatchsetSecretsRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("bob AllowPatchsetSecrets: %v", err)
	}
	if allowResp.GetPatchsetId() != outPS1.GetId() || allowResp.GetAllowedBySubjectId() != "user_bob" {
		t.Fatalf("unexpected AllowPatchsetSecrets response: %+v", allowResp)
	}

	// Drain 1: fans out changeset.updated -> docs-lint (with secrets) and draft mirror push
	// (tries outsider token -> 403 -> falls back to slice mirror token -> emits changeset.mirrored).
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce 1 after AllowPatchsetSecrets: %v", err)
	}
	// Drain 2: fans out changeset.mirrored -> gh-ci automation.
	if err := dispatcher.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce 2 after changeset.mirrored: %v", err)
	}

	if len(pushedTokens) != 2 || pushedTokens[0] != "ghp_outsider_personal" || pushedTokens[1] != "ghp_mirror_bot" {
		t.Fatalf("pushedTokens = %v, want [ghp_outsider_personal ghp_mirror_bot]", pushedTokens)
	}

	msg := waitForRunChecksMessage(t, conn)
	if len(msg.GetChecks()) != 1 || msg.GetChecks()[0].GetEnv()["API_TOKEN"] != "super-secret-api" {
		t.Fatalf("expected docs-lint dispatched with API_TOKEN, got %+v", msg.GetChecks())
	}

	autoRuns, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{
		Account:     "acme",
		ChangesetID: outCS.GetId(),
	})
	if err != nil {
		t.Fatalf("ListAutomationRuns: %v", err)
	}
	var sawLint, sawMirrored bool
	for _, r := range autoRuns {
		switch r.AutomationID {
		case "docs/docs-lint":
			sawLint = true
			if r.Status == storage.AutomationRunSucceeded {
				t.Fatalf("docs/docs-lint marked succeeded before check finished: %+v", r)
			}
		case "docs/gh-ci":
			if r.EventKind == storage.EventChangesetMirrored {
				sawMirrored = true
			}
		}
	}
	if !sawLint || !sawMirrored {
		t.Fatalf("expected both docs/docs-lint and changeset.mirrored docs/gh-ci runs, got %+v", autoRuns)
	}

	// GetChangeset now reports CI approved by bob.
	gotCS, err := h.Changeset.GetChangeset(alice, &corev1.GetChangesetRequest{ChangesetId: outCS.GetId()})
	if err != nil {
		t.Fatalf("GetChangeset: %v", err)
	}
	if st := gotCS.GetCiApprovalStatus(); st == nil || !st.GetRequired() || !st.GetApproved() || st.GetApprovedBy() != "bob" {
		t.Fatalf("unexpected CiApprovalStatus after AllowPatchsetSecrets: %+v", st)
	}

	// Patchset 2 touches ops/ci/Dockerfile -> AllowPatchsetSecrets rejects non-admin writer bob, accepts account owner alice.
	blob2, err := h.Blob.UploadBlob(outsider, &corev1.UploadBlobRequest{
		Slice: docsRef,
		Data:  []byte("FROM alpine\nRUN echo hi\n"),
	})
	if err != nil {
		t.Fatalf("UploadBlob ps2: %v", err)
	}
	if _, err := h.Changeset.UpdateChangeset(outsider, &corev1.UpdateChangesetRequest{
		ChangesetId:  outCS.GetId(),
		BaseCommitId: headCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/docs/ops/ci/Dockerfile",
			BlobId:      blob2.GetBlobId(),
			ContentHash: blob2.GetContentHash(),
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatalf("UpdateChangeset ps2: %v", err)
	}

	_, err = h.Check.AllowPatchsetSecrets(bob, &corev1.AllowPatchsetSecretsRequest{ChangesetId: outCS.GetId()})
	wantCode(t, err, codes.PermissionDenied, "non-admin writer AllowPatchsetSecrets on Dockerfile")

	if _, err := h.Check.AllowPatchsetSecrets(alice, &corev1.AllowPatchsetSecretsRequest{ChangesetId: outCS.GetId()}); err != nil {
		t.Fatalf("account owner AllowPatchsetSecrets on Dockerfile: %v", err)
	}
}

func TestPatchsetTouchedSensitiveCIPathDirectoryCopyRenameAndCase(t *testing.T) {
	mem, h := newMemoryHandlers()
	ctx := context.Background()
	alice := asUser(t, h, "user_alice", "alice")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "ciorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	appRef := &corev1.SliceRef{Account: "ciorg", Slice: "app"}
	if _, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           appRef,
		Visibility:    "public",
		IncludedPaths: []string{"/ciorg/app"},
	}); err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	// Seed a directory containing a Dockerfile and another under /ci/.
	head1 := commitSliceFile(t, alice, h, mem, appRef, "/ciorg/app/templates/worker.Dockerfile", "FROM alpine\n")
	head2 := commitSliceFile(t, alice, h, mem, appRef, "/ciorg/app/ci/build.sh", "#!/bin/sh\necho hi\n")
	_ = head1

	// 1. Directory copy of /ciorg/app/templates -> /ciorg/app/copied must detect worker.Dockerfile.
	copyPS := &corev1.Patchset{
		BaseCommitId: head2,
		FileEdits: []*corev1.FileEdit{{
			Op:      "copy",
			OldPath: "/ciorg/app/templates",
			Path:    "/ciorg/app/copied",
		}},
	}
	if touched, err := patchsetTouchedSensitiveCIPathAt(ctx, mem.Repository, head2, copyPS); err != nil || touched == "" {
		t.Fatalf("directory copy containing Dockerfile: touched=%q err=%v, want non-empty sensitive path", touched, err)
	}

	// 2. Directory rename of /ciorg/app/ci -> /ciorg/app/scripts must detect /ci (via OldPath & expanded descendants).
	renamePS := &corev1.Patchset{
		BaseCommitId: head2,
		FileEdits: []*corev1.FileEdit{{
			Op:      "rename",
			OldPath: "/ciorg/app/ci",
			Path:    "/ciorg/app/scripts",
		}},
	}
	if touched, err := patchsetTouchedSensitiveCIPathAt(ctx, mem.Repository, head2, renamePS); err != nil || touched == "" {
		t.Fatalf("directory rename of /ci: touched=%q err=%v, want non-empty sensitive path", touched, err)
	}

	// 3. File rename moving a Dockerfile out via OldPath must be detected.
	fileRenamePS := &corev1.Patchset{
		BaseCommitId: head2,
		FileEdits: []*corev1.FileEdit{{
			Op:      "rename",
			OldPath: "/ciorg/app/templates/worker.Dockerfile",
			Path:    "/ciorg/app/notes.txt",
		}},
	}
	if touched, err := patchsetTouchedSensitiveCIPathAt(ctx, mem.Repository, head2, fileRenamePS); err != nil || touched == "" {
		t.Fatalf("file rename from *.Dockerfile: touched=%q err=%v, want non-empty sensitive path", touched, err)
	}

	// 4. Case-insensitive /CI/ and exact /ci directory targets must be detected.
	for _, p := range []string{
		"/ciorg/app/CI/release.sh",
		"/ciorg/app/OPS/CI/image.sh",
		"/ciorg/app/Ops/Proto/gen.sh",
		"/ciorg/app/ci",
		"/ciorg/app/ops/ci",
	} {
		if !isSensitiveCIBuildPath(p) {
			t.Fatalf("isSensitiveCIBuildPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{
		"/ciorg/app/docs/readme.md",
		"/ciorg/app/social/feed.go",
		"/ciorg/app/recipe.txt",
	} {
		if isSensitiveCIBuildPath(p) {
			t.Fatalf("isSensitiveCIBuildPath(%q) = true, want false", p)
		}
	}
}
