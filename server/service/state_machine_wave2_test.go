package service

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/automations"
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

func TestPathIntentRenameArchivedControllerAndNonDraftGuard(t *testing.T) {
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

	botCtx := authctx.WithSubjectID(context.Background(), agentReg.SubjectID)
	intent, err := handlers.Changeset.CreatePathIntent(botCtx, &corev1.CreatePathIntentRequest{
		Slice:   slice.Ref,
		Pattern: "/team/payments/**",
		Message: "working",
	})
	if err != nil {
		t.Fatalf("CreatePathIntent: %v", err)
	}

	// Rename slice and verify path_intents slice slug updated.
	renamed, err := handlers.Slice.RenameSlice(aliceCtx, &corev1.RenameSliceRequest{
		Slice:   slice.Ref,
		NewName: "billing",
	})
	if err != nil {
		t.Fatalf("RenameSlice: %v", err)
	}
	gotIntent, err := mem.Changesets.GetPathIntent(aliceCtx, intent.Id)
	if err != nil {
		t.Fatalf("GetPathIntent: %v", err)
	}
	if gotIntent.Slice != "billing" {
		t.Fatalf("intent.Slice after RenameSlice = %q, want billing", gotIntent.Slice)
	}

	// Archive slice and verify controller can still delete bot's intent on an archived slice.
	if _, err := mem.Slices.SetArchived(aliceCtx, renamed.Id, true); err != nil {
		t.Fatalf("SetArchived: %v", err)
	}
	if _, err := handlers.Changeset.DeletePathIntent(aliceCtx, &corev1.DeletePathIntentRequest{IntentId: intent.Id}); err != nil {
		t.Fatalf("DeletePathIntent on archived slice: %v", err)
	}

	// CreatePathIntent linking an abandoned changeset must fail at store level with ErrConflict.
	if _, err := mem.Slices.SetArchived(aliceCtx, renamed.Id, false); err != nil {
		t.Fatalf("SetArchived(false): %v", err)
	}
	ref, _ := handlers.Repository.GetRef(aliceCtx, &corev1.GetRefRequest{})
	cs, err := handlers.Changeset.CreateChangeset(aliceCtx, &corev1.CreateChangesetRequest{
		AuthoringSlice: renamed.Ref,
		BaseCommitId:   ref.CommitId,
		Title:          "abandoned cs",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	if _, err := handlers.Changeset.AbandonChangeset(aliceCtx, &corev1.AbandonChangesetRequest{ChangesetId: cs.Id}); err != nil {
		t.Fatalf("AbandonChangeset: %v", err)
	}
	_, err = mem.Changesets.CreatePathIntent(aliceCtx, storage.PathIntent{
		SliceID:     renamed.Id,
		Account:     "team",
		Slice:       "billing",
		SubjectID:   "user_alice",
		Pattern:     "/team/payments/a.go",
		ChangesetID: cs.Id,
		ExpiresAt:   time.Now().Add(time.Hour),
	})
	if !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("CreatePathIntent for abandoned changeset err = %v, want ErrConflict", err)
	}
}

type recordingCheckCanceler struct {
	canceled []*corev1.CheckRun
}

func (r *recordingCheckCanceler) LaunchAutomationBash(context.Context, storage.AutomationRun, automations.RunSpec) (int, error) {
	return 0, nil
}

func (r *recordingCheckCanceler) CancelCheckRun(run *corev1.CheckRun) {
	r.canceled = append(r.canceled, run)
}

func TestCheckRunTerminalDetailsGuardSupersededClaimsAndCloseChecksCancel(t *testing.T) {
	mem, _ := newMemoryHandlers()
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

	run1, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.Id,
		PatchsetID:      ps.Id,
		CheckName:       "unit",
		DaemonID:        "agent_1",
		Provenance:      "ci",
		Status:          "queued",
		AutomationRunID: "trun_1",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun 1: %v", err)
	}
	if _, err := mem.Checks.ClaimCheckRuns(ctx, "agent_1", "agent_1/inst1", 10, time.Minute); err != nil {
		t.Fatalf("ClaimCheckRuns: %v", err)
	}

	// Creating attempt 2 supersedes run1 and must clear run1's claim.
	run2, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID:     cs.Id,
		PatchsetID:      ps.Id,
		CheckName:       "unit",
		DaemonID:        "agent_1",
		Provenance:      "ci",
		Status:          "running",
		AutomationRunID: "trun_1",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun 2: %v", err)
	}
	claimed, err := mem.Checks.ListClaimedCheckRuns(ctx, "agent_1/inst1")
	if err != nil {
		t.Fatalf("ListClaimedCheckRuns: %v", err)
	}
	for _, c := range claimed {
		if c.Id == run1.Id {
			t.Fatalf("superseded run %s still claimed", run1.Id)
		}
	}

	// Engine.CloseChecks must cancel run2 and invoke CancelCheckRun on launcher.
	engine := automations.NewEngine(automations.Stores{
		Automations: mem.Automations,
		Checks:      mem.Checks,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
	}, automations.Options{})
	canceler := &recordingCheckCanceler{}
	engine.SetCheckLauncher(canceler)
	engine.CloseChecks(ctx, storage.AutomationRun{
		ID:          "trun_1",
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
	}, "canceled", "automation canceled")
	if len(canceler.canceled) != 1 || canceler.canceled[0].Id != run2.Id {
		t.Fatalf("CancelCheckRun called with %v, want [%s]", canceler.canceled, run2.Id)
	}

	// Mutating details on terminal run2 must fail with ErrConflict.
	_, err = mem.Checks.SetCheckRunDetails(ctx, run2.Id, storage.CheckRunDetails{Summary: "late edit"})
	if !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("SetCheckRunDetails on terminal check err = %v, want ErrConflict", err)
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

func TestDaemonStandbyClearedOnRegisterAndOffline(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	d, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice", Account: "acme", Name: "ci-1", Runtime: "ci",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}
	if err := mem.Agents.SetDaemonStandby(ctx, d.Id, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("SetDaemonStandby: %v", err)
	}
	if err := mem.Agents.SetDaemonStatus(ctx, d.Id, "offline"); err != nil {
		t.Fatalf("SetDaemonStatus offline: %v", err)
	}
	got, err := mem.Agents.GetDaemon(ctx, d.Id)
	if err != nil {
		t.Fatalf("GetDaemon: %v", err)
	}
	if got.GetStatus() != "offline" {
		t.Fatalf("daemon status after SetDaemonStatus(offline) with prior standby = %q, want offline", got.GetStatus())
	}
	if !daemonSeenAfter("2026-11-29T00:00:02Z", "2026-11-29T00:00:01Z") {
		t.Fatal("daemonSeenAfter should detect newer timestamp")
	}
	if daemonSeenAfter("2026-11-29T00:00:01Z", "2026-11-29T00:00:01Z") {
		t.Fatal("daemonSeenAfter should be false for equal timestamps")
	}
}
