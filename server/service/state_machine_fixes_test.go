package service

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStateMachineSliceDeleteHomeAndRetiredUpdateGuards(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	// 1. DeleteSlice must reject deleting the home slice even with 0 changesets.
	homeSlice, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{
		Ref: &corev1.SliceRef{Account: "acme", Slice: "home"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Slice.DeleteSlice(ctx, &corev1.DeleteSliceRequest{SliceId: homeSlice.Id}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("DeleteSlice(home) err = %v, want InvalidArgument", err)
	}

	// 2. Retiring a slice prevents subsequent UpdateSliceDefinition mutations.
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "retire-guard"}
	mem.PutSlice(sliceRef, []string{"/acme/payment/retire-guard"}, "private")
	sl, err := handlers.Slice.ResolveSlice(ctx, &corev1.ResolveSliceRequest{Ref: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, ctx, handlers, sliceRef, ref.CommitId, "seed", "/acme/payment/retire-guard/a.txt", "v1\n")
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id, ExpectedCurrentPatchsetId: ps.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	delRes, err := handlers.Slice.DeleteSlice(ctx, &corev1.DeleteSliceRequest{SliceId: sl.Id})
	if err != nil || !delRes.HistoryKept {
		t.Fatalf("DeleteSlice(retire) = %+v, %v; want HistoryKept=true", delRes, err)
	}
	if _, err := handlers.Slice.UpdateSliceDefinition(ctx, &corev1.UpdateSliceDefinitionRequest{
		SliceId:                sl.Id,
		ExpectedDefinitionHash: sl.DefinitionHash,
		Definition: &corev1.SliceDefinition{
			IncludedPaths: []string{"/acme/payment/retire-guard"},
			Visibility:    "public",
		},
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("UpdateSliceDefinition on retired slice err = %v, want NotFound", err)
	}
}

func TestStateMachineGitImportCrossTenantImportIDRejected(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")

	aliceRef := &corev1.SliceRef{Account: "acme", Slice: "import-a"}
	mem.PutSlice(aliceRef, []string{"/acme/import-a"}, "private")
	bobRef := &corev1.SliceRef{Account: "acme", Slice: "import-b"}
	mem.PutSlice(bobRef, []string{"/acme/import-b"}, "private")
	mem.AddAccountRole("user_bob", "acme", "writer")

	aliceSlice, err := mem.Slices.Resolve(alice, aliceRef)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mem.Repository.GetOrCreateGitImport(alice, "user_alice", "https://example.com/a.git", "/acme/import-a", aliceRef, aliceSlice.Id, storage.DefaultTargetRef, "history", 1)
	if err != nil {
		t.Fatal(err)
	}

	// Bob targeting import-b must not be allowed to complete or inject into Alice's import_id.
	if _, err := handlers.Repository.CompleteGitImport(bob, &corev1.CompleteGitImportRequest{
		AuthoringSlice: bobRef,
		MountPath:      "/acme/import-b",
		ImportId:       rec.ID,
		FinalCommitId:  "bogus",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-slice CompleteGitImport err = %v, want PermissionDenied", err)
	}
	if _, err := handlers.Repository.ImportGitCommitBatch(bob, &corev1.ImportGitCommitBatchRequest{
		AuthoringSlice: bobRef,
		MountPath:      "/acme/import-b",
		ImportId:       rec.ID,
		Commits: []*corev1.ImportGitCommitInput{{
			GitCommitId: "1111111111111111111111111111111111111111",
			Message:     "hijack",
		}},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("cross-slice ImportGitCommitBatch err = %v, want PermissionDenied", err)
	}
}

func TestStateMachineJoinAgentInviteRevalidatesSliceAndInviter(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := authctx.WithSubjectID(context.Background(), "user_alice")
	bob := authctx.WithSubjectID(context.Background(), "user_bob")

	if err := mem.Auth.CreateOrganization(alice, "labs", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatal(err)
	}
	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "invite-check"}
	mem.PutSlice(sliceRef, []string{"/labs/invite-check"}, "private")
	mem.AddAccountRole("user_bob", "labs", "admin")

	inv, err := handlers.Auth.CreateAgentInvite(bob, &corev1.CreateAgentInviteRequest{
		Slice:            sliceRef,
		Role:             "writer",
		ExpiresInSeconds: 3600,
	})
	if err != nil {
		t.Fatalf("CreateAgentInvite: %v", err)
	}
	// Demote Bob to reader before invite redemption.
	if err := mem.Auth.SetAccountMemberRole(alice, "labs", "user_bob", "reader"); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Auth.JoinAgentInvite(context.Background(), &corev1.JoinAgentInviteRequest{
		Token:    inv.Token,
		Username: "late-bot",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("JoinAgentInvite after inviter demoted err = %v, want PermissionDenied", err)
	}
}

func TestStateMachineStackAndCheckLifecycleGuards(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "stack-guards"}
	mem.PutSlice(sliceRef, []string{"/acme/stack-guards"}, "private")
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}

	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "stack",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Build a 2-changeset stack: root -> child.
	blob1, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("root v1\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	rootCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "root",
		StackId:        stack.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	rootPS1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  rootCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/stack-guards/root.txt", BlobId: blob1.BlobId, ContentHash: blob1.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	blobChild, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("child v1\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	childCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice:    sliceRef,
		TargetRef:         storage.DefaultTargetRef,
		BaseCommitId:      ref.CommitId,
		Title:             "child",
		StackId:           rootCS.StackId,
		ParentChangesetId: rootCS.Id,
		ParentPatchsetId:  rootPS1.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	childPS1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:    childCS.Id,
		BaseCommitId:   ref.CommitId,
		BaseKind:       "patchset",
		BasePatchsetId: rootPS1.Id,
		FileEdits:      []*corev1.FileEdit{{Op: "upsert", Path: "/acme/stack-guards/child.txt", BlobId: blobChild.BlobId, ContentHash: blobChild.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Updating root marks child needs_restack; direct SubmitChangeset(child) must block even after root submits.
	blob2, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("root v2\n"), Slice: sliceRef})
	if err != nil {
		t.Fatal(err)
	}
	rootPS2, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  rootCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/stack-guards/root.txt", BlobId: blob2.BlobId, ContentHash: blob2.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               rootCS.Id,
		ExpectedCurrentPatchsetId: rootPS2.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               childCS.Id,
		ExpectedCurrentPatchsetId: childPS1.Id,
	}); err == nil || !strings.Contains(err.Error(), "NeedsBaseUpdate") {
		t.Fatalf("direct SubmitChangeset on needs_restack child err = %v, want NeedsBaseUpdate", err)
	}

	// Detaching child from stack where root is submitted must close the source stack.
	detachRes, err := handlers.Stack.DetachStackEntry(ctx, &corev1.DetachStackEntryRequest{
		StackId:     rootCS.StackId,
		ChangesetId: childCS.Id,
	})
	if err != nil {
		t.Fatalf("DetachStackEntry: %v", err)
	}
	if detachRes.SourceStack.Status != "closed" {
		t.Fatalf("source stack status after detaching only remaining draft = %q, want closed", detachRes.SourceStack.Status)
	}
	// SetStackStatus must not clobber a closed stack back to open.
	if err := mem.Changesets.SetStackStatus(ctx, rootCS.StackId, "open"); err != nil {
		t.Fatalf("SetStackStatus on closed stack: %v", err)
	}
	gotSource, err := mem.Changesets.GetStack(ctx, rootCS.StackId)
	if err != nil || gotSource.Status != "closed" {
		t.Fatalf("closed stack was clobbered to %q (err=%v)", gotSource.Status, err)
	}

	// RerunRun on a workflow run bound to a submitted changeset must fail with FailedPrecondition.
	wf := workflowspec.CompiledWorkflow{
		ID:           "stack-guards/unit",
		Account:      "acme",
		Folder:       "/acme/stack-guards",
		LocalName:    "unit",
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
		Enabled:      true,
	}
	specJSON, _ := json.Marshal(wf)
	const revDigest = "sha256:rev_sm_rerun"
	if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        "acme",
		WorkflowID:       wf.ID,
		CompiledSpecJSON: string(specJSON),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID:          "wev_sm_rerun",
		AccountID:   "acme",
		Kind:        storage.EventChangesetUpdated,
		RootEventID: "wev_sm_rerun",
		TrustLevel:  "trusted",
		ChangesetID: rootCS.Id,
		PatchsetID:  rootPS2.Id,
		CreatedAt:   time.Now().UTC(),
	}, wf.ID, "test", "dedupe:sm_rerun", time.Hour); err != nil {
		t.Fatal(err)
	}
	inv, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_sm_rerun",
		AccountID:      "acme",
		WorkflowID:     wf.ID,
		EventID:        "wev_sm_rerun",
		InvocationKey:  "inv:sm_rerun",
		RevisionDigest: revDigest,
		AttemptsUsed:   1,
		MaxAttempts:    1,
		TrustLevel:     "trusted",
		Status:         "failure",
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	run := storage.WorkflowRunRecord{
		ID:              "wrun_sm_rerun",
		AccountID:       "acme",
		WorkflowID:      wf.ID,
		InvocationID:    inv.ID,
		ParentScopeID:   "root",
		RootRunID:       "wrun_sm_rerun",
		ScopeKey:        "root",
		IsRoot:          true,
		Attempt:         1,
		ExecutionEpoch:  1,
		Folder:          "/acme/stack-guards",
		Action:          "bash",
		EventID:         "wev_sm_rerun",
		EventKind:       storage.EventChangesetUpdated,
		ChangesetID:     rootCS.Id,
		PatchsetID:      rootPS2.Id,
		Phase:           "completed",
		Conclusion:      "failure",
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
		CreatedAt:       now,
		FinishedAt:      &now,
	}
	if err := mem.Workflows.CreateRootRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Workflow.RerunRun(ctx, &corev1.RerunRunRequest{RunId: run.ID}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("RerunRun on submitted changeset err = %v, want FailedPrecondition", err)
	}
}
