package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestSubmitRejectsConcurrentAncestorFileVsDirConflict(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	blobA, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("file at /acme/app/foo\n"),
		Slice: slice.Ref,
	})
	if err != nil {
		t.Fatalf("UploadBlob A: %v", err)
	}
	blobB, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("file at /acme/app/foo/bar.txt\n"),
		Slice: slice.Ref,
	})
	if err != nil {
		t.Fatalf("UploadBlob B: %v", err)
	}

	csFile, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   ref.CommitId,
		Title:          "create file at /acme/app/foo",
	})
	if err != nil {
		t.Fatalf("CreateChangeset file: %v", err)
	}
	psFile, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  csFile.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/app/foo",
			BlobId:      blobA.BlobId,
			ContentHash: blobA.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset file: %v", err)
	}

	csChild, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   ref.CommitId,
		Title:          "create child under /acme/app/foo/bar.txt",
	})
	if err != nil {
		t.Fatalf("CreateChangeset child: %v", err)
	}
	psChild, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  csChild.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/app/foo/bar.txt",
			BlobId:      blobB.BlobId,
			ContentHash: blobB.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset child: %v", err)
	}

	// Submit csFile first (creates file /acme/app/foo).
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csFile.Id,
		ExpectedCurrentPatchsetId: psFile.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset file: %v", err)
	}

	// Submitting csChild (creating /acme/app/foo/bar.txt) must now fail at
	// submit time due to ancestor_not_file conflict.
	_, err = handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               csChild.Id,
		ExpectedCurrentPatchsetId: psChild.Id,
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("SubmitChangeset child err = %v, want FailedPrecondition", err)
	}
}

func TestAddPatchsetRejectsStaleParentPatchsetAndClosedStackAttach(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: slice.Ref,
		Title:          "stack",
	})
	if err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	parent, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   ref.CommitId,
		StackId:        stack.Id,
		Title:          "parent",
	})
	if err != nil {
		t.Fatalf("CreateChangeset parent: %v", err)
	}
	blob1, _ := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("v1\n"), Slice: slice.Ref})
	psParent1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  parent.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.txt", BlobId: blob1.BlobId, ContentHash: blob1.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset parent 1: %v", err)
	}
	child, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice:    slice.Ref,
		BaseCommitId:      ref.CommitId,
		StackId:           stack.Id,
		ParentChangesetId: parent.Id,
		ParentPatchsetId:  psParent1.Id,
		Title:             "child",
	})
	if err != nil {
		t.Fatalf("CreateChangeset child: %v", err)
	}
	// Advance parent to psParent2.
	blob2, _ := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte("v2\n"), Slice: slice.Ref})
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  parent.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.txt", BlobId: blob2.BlobId, ContentHash: blob2.ContentHash, Mode: 0o100644}},
	}); err != nil {
		t.Fatalf("UpdateChangeset parent 2: %v", err)
	}

	// Direct AddPatchset on child referencing stale psParent1 must fail with ErrConflict.
	_, err = mem.Changesets.AddPatchset(ctx, child.Id, "", &corev1.Patchset{
		Author:         "user_alice",
		BaseCommitId:   ref.CommitId,
		BaseKind:       "patchset",
		BasePatchsetId: psParent1.Id,
		FileEdits:      []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/b.txt", BlobId: blob1.BlobId, ContentHash: blob1.ContentHash, Mode: 0o100644}},
		ChangedPaths:   []string{"/acme/app/b.txt"},
	})
	if !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("AddPatchset with stale parent patchset err = %v, want ErrConflict", err)
	}

	// Abandon both entries to close the stack, then verify attaching a new draft fails.
	if _, err := handlers.Changeset.AbandonChangeset(ctx, &corev1.AbandonChangesetRequest{ChangesetId: child.Id}); err != nil {
		t.Fatalf("Abandon child: %v", err)
	}
	if _, err := handlers.Changeset.AbandonChangeset(ctx, &corev1.AbandonChangesetRequest{ChangesetId: parent.Id}); err != nil {
		t.Fatalf("Abandon parent: %v", err)
	}
	closedStack, err := handlers.Stack.GetStack(ctx, &corev1.GetStackRequest{StackId: stack.Id})
	if err != nil {
		t.Fatalf("GetStack: %v", err)
	}
	if closedStack.Status != "closed" {
		t.Fatalf("stack status = %q, want closed", closedStack.Status)
	}
	_, err = handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   ref.CommitId,
		StackId:        stack.Id,
		Title:          "late draft on closed stack",
	})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("CreateChangeset on closed stack err = %v, want FailedPrecondition", err)
	}
}

func TestAcceptClaimSetsAddedByUsername(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	aliceCtx := authctx.WithSubjectID(context.Background(), "user_alice")
	if _, err := mem.Auth.ChooseUsername(aliceCtx, "user_alice", "alice"); err != nil {
		t.Fatalf("ChooseUsername: %v", err)
	}
	if err := mem.Auth.CreateOrganization(aliceCtx, "team", []string{"user_alice"}, "user_alice"); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	slice := mem.PutSlice(&corev1.SliceRef{Account: "team", Slice: "payments"}, []string{"/team/payments"}, "private")

	// Register an agent controlled by user_alice.
	agentReg, err := mem.Auth.RegisterAgent(aliceCtx, storage.RegisterAgentInput{
		Username:              "pay-bot",
		OwnerEmail:            "alice@example.com",
		RequestedSliceAccount: "team",
		RequestedSliceSlug:    "payments",
		RequestedSliceRole:    "writer",
	})
	if err != nil {
		t.Fatalf("RegisterAgent: %v", err)
	}
	if err := mem.Auth.SetVerifiedEmails(aliceCtx, "user_alice", "clerk", []string{"alice@example.com"}); err != nil {
		t.Fatalf("SetVerifiedEmails: %v", err)
	}
	acceptResp, err := handlers.Auth.AcceptClaim(aliceCtx, &corev1.AcceptClaimRequest{
		AgentSubjectId:      agentReg.SubjectID,
		GrantRequestedSlice: true,
	})
	if err != nil {
		t.Fatalf("AcceptClaim: %v", err)
	}
	if acceptResp.GetGrantedSlice().GetSlice() != "payments" {
		t.Fatalf("GrantedSlice = %v, want payments", acceptResp.GetGrantedSlice())
	}
	members, err := mem.Slices.ListMembers(aliceCtx, slice.Id)
	if err != nil {
		t.Fatalf("ListMembers: %v", err)
	}
	var foundAddedBy string
	for _, m := range members {
		if m.SubjectID == agentReg.SubjectID {
			foundAddedBy = m.AddedBy
		}
	}
	if foundAddedBy != "alice" {
		t.Fatalf("AcceptClaim member AddedBy = %q, want username \"alice\"", foundAddedBy)
	}
}

func TestWorkflowRunTerminalGuardSupersededEpochAndCancelRun(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")
	ref, _ := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	cs, _ := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "checks",
	})
	ps, _ := mem.Changesets.AddPatchset(ctx, cs.Id, "", &corev1.Patchset{
		Author:       "user_alice",
		BaseCommitId: ref.CommitId,
	})

	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "wave2-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), storage.InstanceKey(runner.GetId(), "inst1"), 4)
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	wf := workflowspec.CompiledWorkflow{
		ID:           "app/unit",
		Account:      "acme",
		Folder:       "/acme/app",
		LocalName:    "unit",
		ExecutorKind: workflowspec.ExecutorBash,
		RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
		Enabled:      true,
	}
	specJSON, _ := json.Marshal(wf)
	const revDigest = "sha256:rev_wave2_unit"
	if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   revDigest,
		AccountID:        "acme",
		WorkflowID:       wf.ID,
		CompiledSpecJSON: string(specJSON),
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID:          "wev_wave2_1",
		AccountID:   "acme",
		Kind:        storage.EventChangesetUpdated,
		RootEventID: "wev_wave2_1",
		TrustLevel:  "trusted",
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CreatedAt:   time.Now().UTC(),
	}, wf.ID, "test", "dedupe:wave2_1", time.Hour); err != nil {
		t.Fatal(err)
	}
	inv, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_wave2_1",
		AccountID:      "acme",
		WorkflowID:     wf.ID,
		EventID:        "wev_wave2_1",
		InvocationKey:  "inv:wave2_1",
		RevisionDigest: revDigest,
		AttemptsUsed:   1,
		MaxAttempts:    2,
		TrustLevel:     "trusted",
		Status:         "active",
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	run1 := storage.WorkflowRunRecord{
		ID:              "wrun_wave2_1",
		AccountID:       "acme",
		WorkflowID:      wf.ID,
		InvocationID:    inv.ID,
		ParentScopeID:   "root",
		RootRunID:       "wrun_wave2_1",
		ScopeKey:        "root",
		IsRoot:          true,
		Attempt:         1,
		ExecutionEpoch:  1,
		Folder:          "/acme/app",
		Action:          "bash",
		EventID:         "wev_wave2_1",
		EventKind:       storage.EventChangesetUpdated,
		ChangesetID:     cs.Id,
		PatchsetID:      ps.Id,
		Phase:           "queued",
		Conclusion:      "none",
		ExecutionTarget: "runner",
		TrustClass:      string(workflowspec.TrustClassPool),
		CreatedAt:       now,
	}
	if err := mem.Workflows.CreateRootRun(ctx, run1); err != nil {
		t.Fatalf("CreateRootRun 1: %v", err)
	}
	claimed1, _, err := mem.Workflows.ClaimRunnerRun(ctx, run1.ID, runner.GetId(), conn.Instance, "wls_1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun 1: %v", err)
	}

	// Replacing attempt 1 with attempt 2 supersedes run1 and revokes its lease epoch.
	run2 := run1
	run2.ID = "wrun_wave2_2"
	run2.RootRunID = "wrun_wave2_2"
	run2.Attempt = 2
	run2.RerunOf = run1.ID
	if _, err := mem.Workflows.ReplaceRootRun(ctx, inv.ID, run1.ID, run2, true); err != nil {
		t.Fatalf("ReplaceRootRun: %v", err)
	}
	if err := mem.Workflows.VerifyActiveRunAccess(ctx, run1.ID, claimed1.ExecutionEpoch); !errors.Is(err, storage.ErrStaleEpoch) {
		t.Fatalf("superseded run %s VerifyActiveRunAccess err = %v, want ErrStaleEpoch", run1.ID, err)
	}

	claimed2, _, err := mem.Workflows.ClaimRunnerRun(ctx, run2.ID, runner.GetId(), conn.Instance, "wls_2", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun 2: %v", err)
	}

	// CancelRun cancels run2 and delivers CancelAssignedRun to the connected runner.
	if _, err := handlers.Workflow.CancelRun(ctx, &corev1.CancelRunRequest{
		RunId:  run2.ID,
		Reason: "workflow canceled",
	}); err != nil {
		t.Fatalf("CancelRun: %v", err)
	}
	select {
	case msg := <-conn.Send:
		if cancelMsg := msg.GetCancelRun(); cancelMsg == nil || cancelMsg.GetRunId() != run2.ID {
			t.Fatalf("runner received %+v, want CancelAssignedRun for %s", msg, run2.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for CancelAssignedRun for %s", run2.ID)
	}

	// Mutating details on terminal run2 must fail with ErrStaleEpoch.
	err = mem.Workflows.SetRunDetailsURL(ctx, run2.ID, claimed2.ExecutionEpoch, "https://example.test/late")
	if !errors.Is(err, storage.ErrStaleEpoch) {
		t.Fatalf("SetRunDetailsURL on terminal run err = %v, want ErrStaleEpoch", err)
	}
}

func TestMemoryStoreParityDeleteUpdateDefAndGitImportDedupe(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	// Empty expectedHash must return ErrInvalid.
	if _, err := mem.Slices.UpdateDefinition(ctx, "user_alice", slice.Id, "", slice.Definition); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("UpdateDefinition empty hash err = %v, want ErrInvalid", err)
	}

	// Slice with changesets cannot be deleted.
	ref, _ := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if _, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "slice has cs",
	}); err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	if err := mem.Slices.Delete(ctx, slice.Id); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("Delete slice with changeset err = %v, want ErrConflict", err)
	}

	// RecordGitImportCommit upserts on (import_id, git_commit_id) and updates counts; FailGitImport marks failed.
	imp, err := mem.Repository.GetOrCreateGitImport(ctx, "user_alice", "https://example.com/repo.git", "/acme/app", slice.Ref, slice.Id, storage.DefaultTargetRef, "deep", 2)
	if err != nil {
		t.Fatalf("GetOrCreateGitImport: %v", err)
	}
	rec := storage.GitImportedCommitRecord{ImportID: imp.ID, GitCommitID: "git1", NativeCommitID: "nat1", Message: "first", Position: 1}
	if err := mem.Repository.RecordGitImportCommit(ctx, rec); err != nil {
		t.Fatalf("RecordGitImportCommit 1: %v", err)
	}
	rec.NativeCommitID = "nat1b"
	if err := mem.Repository.RecordGitImportCommit(ctx, rec); err != nil {
		t.Fatalf("RecordGitImportCommit dup: %v", err)
	}
	gotImp, err := mem.Repository.GetGitImportByID(ctx, imp.ID)
	if err != nil {
		t.Fatalf("GetGitImportByID: %v", err)
	}
	if gotImp.ImportedCount != 1 || gotImp.LastGitCommitID != "git1" || gotImp.FinalNativeCommitID != "nat1b" {
		t.Fatalf("unexpected import record after upsert: %+v", gotImp)
	}
	if err := mem.Repository.FailGitImport(ctx, imp.ID); err != nil {
		t.Fatalf("FailGitImport: %v", err)
	}
	gotImp, _ = mem.Repository.GetGitImportByID(ctx, imp.ID)
	if gotImp.Status != "failed" {
		t.Fatalf("import status after FailGitImport = %q, want failed", gotImp.Status)
	}
}

func TestRunnerStandbyClearedOnRegisterAndOffline(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	d, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice", Account: "acme", Name: "ci-1", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if err := mem.Runners.SetRunnerStandby(ctx, d.Id, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("SetRunnerStandby: %v", err)
	}
	if err := mem.Runners.SetRunnerStatus(ctx, d.Id, "offline"); err != nil {
		t.Fatalf("SetRunnerStatus offline: %v", err)
	}
	got, err := mem.Runners.GetRunner(ctx, d.Id)
	if err != nil {
		t.Fatalf("GetRunner: %v", err)
	}
	if got.GetStatus() != "offline" {
		t.Fatalf("runner status after SetRunnerStatus(offline) with prior standby = %q, want offline", got.GetStatus())
	}
	if !runnerSeenAfter("2026-11-29T00:00:02Z", "2026-11-29T00:00:01Z") {
		t.Fatal("runnerSeenAfter should detect newer timestamp")
	}
	if runnerSeenAfter("2026-11-29T00:00:01Z", "2026-11-29T00:00:01Z") {
		t.Fatal("runnerSeenAfter should be false for equal timestamps")
	}
}
