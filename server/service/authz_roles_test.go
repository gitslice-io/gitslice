package service

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/workflowspec"
	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
)

func commitFileViaAlice(t *testing.T, ctx context.Context, handlers *Handlers, mem *memory.Stores, sliceRef *corev1.SliceRef, filePath, content string) string {
	t.Helper()
	head, err := mem.Repository.GetRef(ctx, "refs/global/main")
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, _ := createStandaloneChangesetWithPatchsetForSlice(t, ctx, handlers, sliceRef, head.GetCommitId(), "commit "+filePath, filePath, content)
	sub, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId: cs.GetId(),
	})
	if err != nil {
		t.Fatalf("SubmitChangeset(%s): %v", filePath, err)
	}
	if sub.GetNewRefCommitId() != "" {
		return sub.GetNewRefCommitId()
	}
	if _, err := mem.Changesets.PublishPending(context.Background(), 10); err != nil {
		t.Fatalf("PublishPending(%s): %v", filePath, err)
	}
	head, err = mem.Repository.GetRef(ctx, "refs/global/main")
	if err != nil {
		t.Fatalf("GetRef after publish: %v", err)
	}
	return head.GetCommitId()
}

func TestRoleValidationContributorAndRejectsMaintainer(t *testing.T) {
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")

	// Slice member: contributor accepted, maintainer rejected.
	m, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
		Role:     "contributor",
	})
	if err != nil {
		t.Fatalf("SetSliceMember(contributor): %v", err)
	}
	if m.GetRole() != "contributor" {
		t.Fatalf("SetSliceMember role = %q, want contributor", m.GetRole())
	}

	_, err = handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
		Role:     "maintainer",
	})
	wantCode(t, err, codes.InvalidArgument, "SetSliceMember maintainer")

	// Account member & invitation: create organization account so members can be managed.
	handlers.Auth.OperatorSubjects = []string{"user_alice"}
	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{
		Slug:           "orgone",
		OwnerUsernames: []string{"alice"},
	}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	mem.AddAccountRole("user_bob", "orgone", "reader")
	_, err = handlers.Auth.SetAccountMember(alice, &corev1.SetAccountMemberRequest{
		Account:  "orgone",
		Username: "bob",
		Role:     "contributor",
	})
	if err != nil {
		t.Fatalf("SetAccountMember(contributor): %v", err)
	}

	_, err = handlers.Auth.SetAccountMember(alice, &corev1.SetAccountMemberRequest{
		Account:  "orgone",
		Username: "bob",
		Role:     "maintainer",
	})
	wantCode(t, err, codes.InvalidArgument, "SetAccountMember maintainer")

	// Account invitation: contributor accepted, maintainer rejected.
	inv, err := handlers.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account:  "orgone",
		Username: "carol",
		Role:     "contributor",
	})
	if err != nil {
		t.Fatalf("InviteAccountMember(contributor): %v", err)
	}
	if inv.GetInvitation().GetRole() != "contributor" {
		t.Fatalf("InviteAccountMember role = %q, want contributor", inv.GetInvitation().GetRole())
	}

	_, err = handlers.Auth.InviteAccountMember(alice, &corev1.InviteAccountMemberRequest{
		Account:  "orgone",
		Username: "carol",
		Role:     "maintainer",
	})
	wantCode(t, err, codes.InvalidArgument, "InviteAccountMember maintainer")
	_ = mem
}

func TestContributorCapabilitiesAndBoundaries(t *testing.T) {
	mem, handlers := newSliceMemberHandlers(t)
	mem.PutSlice(paymentRef, []string{"/acme/payment"}, "private")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "secret"}, []string{"/acme/secret"}, "private")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddPersonalAccount("user_carol", "carol")
	mem.AddPersonalAccount("user_dana", "dana")
	mem.AddPersonalAccount("user_erin", "erin")

	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")     // contributor
	carol := subjectCtx("user_carol") // reader
	dana := subjectCtx("user_dana")   // writer
	erin := subjectCtx("user_erin")   // slice admin

	homeRef := &corev1.SliceRef{Account: "acme", Slice: "home"}
	hasHome := false
	if _, err := mem.Slices.Resolve(context.Background(), homeRef); err == nil {
		hasHome = true
	}
	for _, tc := range []struct {
		username string
		role     string
	}{
		{"bob", "contributor"},
		{"carol", "reader"},
		{"dana", "writer"},
		{"erin", "admin"},
	} {
		if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
			Slice:    paymentRef,
			Username: tc.username,
			Role:     tc.role,
		}); err != nil {
			t.Fatalf("SetSliceMember(%s=%s): %v", tc.username, tc.role, err)
		}
		if hasHome {
			if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
				Slice:    homeRef,
				Username: tc.username,
				Role:     tc.role,
			}); err != nil {
				t.Fatalf("SetSliceMember(home, %s=%s): %v", tc.username, tc.role, err)
			}
		}
	}

	// Commit base files, standalone v2 workflow file, and seed workflow catalog + run for capability checks.
	workflowYAML := `version: 2
on: [manual]
http:
  url: https://example.com/hook
`
	baseCommit := commitFileViaAlice(t, alice, handlers, mem, paymentRef, "/acme/payment/base.txt", "hello\n")
	baseCommit = commitFileViaAlice(t, alice, handlers, mem, paymentRef, "/acme/payment/.gitslice/workflows/notify.yaml", workflowYAML)
	projectV2WorkflowsAtHead(t, context.Background(), mem, handlers.Workflow.Engine, "acme", baseCommit)
	workflowID, err := workflowspec.QualifyID("acme", "/acme/payment", "notify")
	if err != nil {
		t.Fatalf("QualifyID: %v", err)
	}
	def, err := mem.Workflows.GetWorkflowDefinition(context.Background(), "acme", workflowID)
	if err != nil {
		t.Fatalf("GetWorkflowDefinition(%s): %v", workflowID, err)
	}
	revDigest := def.CurrentRevisionDigest
	if _, _, err := mem.Workflows.CreateOrGetInvocation(context.Background(), storage.WorkflowInvocationRecord{
		ID:             "winv_authz_1",
		AccountID:      "acme",
		WorkflowID:     workflowID,
		RevisionDigest: revDigest,
		EventID:        "evt_authz_1",
		TrustLevel:     "trusted",
		Status:         "failure",
		MaxAttempts:    3,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation(notify): %v", err)
	}
	if err := mem.Workflows.CreateRootRun(context.Background(), storage.WorkflowRunRecord{
		ID:              "tr_authz_1",
		InvocationID:    "winv_authz_1",
		AccountID:       "acme",
		WorkflowID:      workflowID,
		Folder:          "/acme/payment",
		Action:          "http",
		ExecutionTarget: "hosted",
		TrustClass:      "hosted",
		EventID:         "evt_authz_1",
		EventKind:       "manual",
		Phase:           "completed",
		Conclusion:      "failure",
	}); err != nil {
		t.Fatalf("CreateRootRun(tr_authz_1): %v", err)
	}

	// Alice creates a changeset, stack, and check workflow run to verify cross-user & check boundaries.
	aliceCS, alicePatch := createStandaloneChangesetWithPatchsetForSlice(t, alice, handlers, paymentRef, baseCommit, "alice cs", "/acme/payment/alice.txt", "alice v1\n")
	aliceStackResp, err := handlers.Stack.CreateStack(alice, &corev1.CreateStackRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          "alice stack",
	})
	if err != nil {
		t.Fatalf("alice CreateStack: %v", err)
	}
	if _, _, err := mem.Workflows.CreateOrGetInvocation(context.Background(), storage.WorkflowInvocationRecord{
		ID:             "winv_alice_unit",
		AccountID:      "acme",
		WorkflowID:     "payment/unit",
		RevisionDigest: revDigest,
		EventID:        "evt_alice_unit",
		TrustLevel:     "trusted",
		Status:         "failure",
		MaxAttempts:    3,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation(alice unit): %v", err)
	}
	const aliceCheckRunID = "wrun_alice_unit"
	if err := mem.Workflows.CreateRootRun(context.Background(), storage.WorkflowRunRecord{
		ID:               aliceCheckRunID,
		InvocationID:     "winv_alice_unit",
		AccountID:        "acme",
		WorkflowID:       "payment/unit",
		Folder:           "/acme/payment",
		Action:           "bash",
		ExecutionTarget:  "runner",
		TrustClass:       "pool",
		ChangesetID:      aliceCS.GetId(),
		PatchsetID:       alicePatch.GetId(),
		AssignedRunnerID: "runner_1",
		Phase:            "completed",
		Conclusion:       "failure",
	}); err != nil {
		t.Fatalf("CreateRootRun(alice unit): %v", err)
	}

	// 1. Reader is denied ActionPropose RPCs.
	readerBlobData := []byte("reader-data")
	_, err = handlers.Blob.UploadBlob(carol, &corev1.UploadBlobRequest{Data: readerBlobData, Slice: paymentRef})
	wantCode(t, err, codes.PermissionDenied, "reader UploadBlob")

	_, err = handlers.Blob.UploadBlobs(carol, &corev1.UploadBlobsRequest{
		Slice: paymentRef,
		Blobs: []*corev1.UploadBlobsEntry{{Data: readerBlobData}},
	})
	wantCode(t, err, codes.PermissionDenied, "reader UploadBlobs")

	err = handlers.Blob.UploadBlobStream(&uploadBlobStreamServerForTest{
		ctx: carol,
		chunks: []*corev1.UploadBlobChunk{{
			Payload: &corev1.UploadBlobChunk_Init{Init: &corev1.UploadBlobInit{
				Slice:       paymentRef,
				ContentHash: objectid.RawContentHash(readerBlobData),
				Size:        int64Ptr(int64(len(readerBlobData))),
			}},
		}},
	})
	wantCode(t, err, codes.PermissionDenied, "reader UploadBlobStream")

	_, err = handlers.Workspace.ValidateWorkspaceDiff(carol, &corev1.ValidateWorkspaceDiffRequest{
		Workspace:    &corev1.WorkspaceRef{Id: "acme/payment"},
		BaseCommitId: baseCommit,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/r.txt"}},
	})
	wantCode(t, err, codes.PermissionDenied, "reader ValidateWorkspaceDiff")

	_, err = handlers.Changeset.CreateChangeset(carol, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          "reader cs",
	})
	wantCode(t, err, codes.PermissionDenied, "reader CreateChangeset")

	_, err = handlers.Stack.CreateStack(carol, &corev1.CreateStackRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          "reader stack",
	})
	wantCode(t, err, codes.PermissionDenied, "reader CreateStack")

	// 2. Contributor is ALLOWED ActionPropose & own-changeset/own-stack mutations.
	bobData := []byte("bob blob payload")
	blobResp, err := handlers.Blob.UploadBlob(bob, &corev1.UploadBlobRequest{
		Data:  bobData,
		Slice: paymentRef,
	})
	if err != nil {
		t.Fatalf("contributor UploadBlob: %v", err)
	}
	if _, err := handlers.Blob.UploadBlobs(bob, &corev1.UploadBlobsRequest{
		Slice: paymentRef,
		Blobs: []*corev1.UploadBlobsEntry{{Data: []byte("bob batch blob")}},
	}); err != nil {
		t.Fatalf("contributor UploadBlobs: %v", err)
	}
	streamData := []byte("bob streamed payload")
	stream := &uploadBlobStreamServerForTest{
		ctx: bob,
		chunks: []*corev1.UploadBlobChunk{
			{Payload: &corev1.UploadBlobChunk_Init{Init: &corev1.UploadBlobInit{
				Slice:       paymentRef,
				ContentHash: objectid.RawContentHash(streamData),
				Size:        int64Ptr(int64(len(streamData))),
			}}},
			{Payload: &corev1.UploadBlobChunk_Data{Data: streamData}},
		},
	}
	if err := handlers.Blob.UploadBlobStream(stream); err != nil {
		t.Fatalf("contributor UploadBlobStream: %v", err)
	}
	if _, err := handlers.Workspace.ValidateWorkspaceDiff(bob, &corev1.ValidateWorkspaceDiffRequest{
		Workspace:    &corev1.WorkspaceRef{Id: "acme/payment"},
		BaseCommitId: baseCommit,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/bob.txt", BlobId: blobResp.GetBlobId()}},
	}); err != nil {
		t.Fatalf("contributor ValidateWorkspaceDiff: %v", err)
	}

	bobCS, err := handlers.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          "bob cs",
	})
	if err != nil {
		t.Fatalf("contributor CreateChangeset: %v", err)
	}
	bobPatchResp, err := handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  bobCS.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:     "upsert",
			Path:   "/acme/payment/bob.txt",
			BlobId: blobResp.GetBlobId(),
			Mode:   0o644,
		}},
	})
	if err != nil {
		t.Fatalf("contributor UpdateChangeset(own): %v", err)
	}
	newTitle := "bob cs updated"
	if _, err := handlers.Changeset.UpdateChangesetInfo(bob, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: bobCS.GetId(),
		Title:       &newTitle,
	}); err != nil {
		t.Fatalf("contributor UpdateChangesetInfo(own): %v", err)
	}

	// Contributor can create and manage own stack entries.
	bobStack, err := handlers.Stack.CreateStack(bob, &corev1.CreateStackRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          "bob stack",
	})
	if err != nil {
		t.Fatalf("contributor CreateStack: %v", err)
	}
	bobEntry1, err := handlers.Stack.AddStackEntry(bob, &corev1.AddStackEntryRequest{
		StackId: bobStack.GetId(),
		Title:   "entry 1",
	})
	if err != nil {
		t.Fatalf("contributor AddStackEntry(own): %v", err)
	}
	bobEntry1Patch, err := handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  bobEntry1.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:     "upsert",
			Path:   "/acme/payment/stack1.txt",
			BlobId: blobResp.GetBlobId(),
			Mode:   0o644,
		}},
	})
	if err != nil {
		t.Fatalf("contributor UpdateChangeset(stack entry 1): %v", err)
	}
	bobEntry2, err := handlers.Stack.AddStackEntry(bob, &corev1.AddStackEntryRequest{
		StackId:           bobStack.GetId(),
		Title:             "entry 2",
		ParentChangesetId: bobEntry1.GetId(),
		ParentPatchsetId:  bobEntry1Patch.GetId(),
	})
	if err != nil {
		t.Fatalf("contributor AddStackEntry(own child): %v", err)
	}
	if _, err := handlers.Stack.DetachStackEntry(bob, &corev1.DetachStackEntryRequest{
		StackId:     bobStack.GetId(),
		ChangesetId: bobEntry2.GetId(),
	}); err != nil {
		t.Fatalf("contributor DetachStackEntry(own): %v", err)
	}

	// Contributor can abandon own spare changeset.
	spareCS, err := handlers.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   baseCommit,
		Title:          "spare",
	})
	if err != nil {
		t.Fatalf("CreateChangeset(spare): %v", err)
	}
	if _, err := handlers.Changeset.AbandonChangeset(bob, &corev1.AbandonChangesetRequest{
		ChangesetId: spareCS.GetId(),
	}); err != nil {
		t.Fatalf("contributor AbandonChangeset(own): %v", err)
	}

	// 3. Contributor is DENIED writer+, review, tag, secret, trigger, manage-members, and cross-user writes.
	_, err = handlers.Changeset.UpdateChangeset(bob, &corev1.UpdateChangesetRequest{
		ChangesetId:  aliceCS.GetId(),
		BaseCommitId: baseCommit,
		FileEdits: []*corev1.FileEdit{{
			Op:     "upsert",
			Path:   "/acme/payment/hijack.txt",
			BlobId: blobResp.GetBlobId(),
			Mode:   0o644,
		}},
	})
	wantCode(t, err, codes.PermissionDenied, "contributor UpdateChangeset(other)")

	_, err = handlers.Stack.AddStackEntry(bob, &corev1.AddStackEntryRequest{
		StackId: aliceStackResp.GetId(),
		Title:   "hijack",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor AddStackEntry(other)")

	_, err = handlers.Changeset.SubmitChangeset(bob, &corev1.SubmitChangesetRequest{
		ChangesetId:               bobCS.GetId(),
		ExpectedCurrentPatchsetId: bobPatchResp.GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "contributor SubmitChangeset")

	_, err = handlers.Stack.SubmitStack(bob, &corev1.SubmitStackRequest{
		StackId: bobStack.GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "contributor SubmitStack")

	_, err = handlers.Changeset.ApproveChangeset(bob, &corev1.ApproveChangesetRequest{
		ChangesetId: aliceCS.GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "contributor ApproveChangeset")

	_, err = handlers.Workflow.RerunRun(bob, &corev1.RerunRunRequest{
		RunId: aliceCheckRunID,
	})
	wantCode(t, err, codes.PermissionDenied, "contributor RerunRun(check)")

	_, err = handlers.Check.ReportCheck(bob, &corev1.ReportExternalCheckRequest{
		ChangesetId: bobCS.GetId(),
		CheckKey:    "unit",
		Status:      "passed",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor ReportCheck")

	_, err = handlers.Slice.CreateTag(bob, &corev1.CreateTagRequest{
		Slice:    paymentRef,
		Name:     "v1.0.0",
		CommitId: baseCommit,
	})
	wantCode(t, err, codes.PermissionDenied, "contributor CreateTag")

	_, err = handlers.Slice.SetSliceMember(bob, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "carol",
		Role:     "writer",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor SetSliceMember")

	_, err = handlers.Slice.RemoveSliceMember(bob, &corev1.RemoveSliceMemberRequest{
		Slice:    paymentRef,
		Username: "carol",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor RemoveSliceMember(other)")

	_, err = handlers.Slice.ListSliceSecrets(bob, &corev1.ListSliceSecretsRequest{
		Slice: paymentRef,
	})
	wantCode(t, err, codes.PermissionDenied, "contributor ListSliceSecrets")

	_, err = handlers.Workflow.TriggerWorkflow(bob, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: workflowID,
	})
	wantCode(t, err, codes.PermissionDenied, "contributor TriggerWorkflow")

	_, err = handlers.Workflow.RerunRun(bob, &corev1.RerunRunRequest{
		RunId: "tr_authz_1",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor RerunRun")

	_, err = handlers.Workflow.CancelRun(bob, &corev1.CancelRunRequest{
		RunId: "tr_authz_1",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor CancelRun")

	_, err = handlers.Changeset.CopyPath(bob, &corev1.CopyPathRequest{
		Slice:           paymentRef,
		SourcePath:      "/acme/payment/base.txt",
		DestinationPath: "/acme/payment/base-copy.txt",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor CopyPath")

	_, err = handlers.Changeset.MovePath(bob, &corev1.MovePathRequest{
		Slice:           paymentRef,
		SourcePath:      "/acme/payment/base.txt",
		DestinationPath: "/acme/payment/base-moved.txt",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor MovePath")

	_, err = handlers.Repository.ImportGitRepository(bob, &corev1.ImportGitRepositoryRequest{
		AuthoringSlice: paymentRef,
		MountPath:      "/acme/payment/import",
		Source:         "https://example.com/repo.git",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor ImportGitRepository")

	// 4. Writer (dana) CAN review, report checks, tag, use secrets/triggers, and submit; CANNOT manage members.
	if _, err := handlers.Changeset.ApproveChangeset(dana, &corev1.ApproveChangesetRequest{
		ChangesetId: bobCS.GetId(),
	}); err != nil {
		t.Fatalf("writer ApproveChangeset: %v", err)
	}
	if _, err := handlers.Check.ReportCheck(dana, &corev1.ReportExternalCheckRequest{
		ChangesetId: bobCS.GetId(),
		CheckKey:    "unit",
		Status:      "passed",
	}); err != nil {
		t.Fatalf("writer ReportCheck: %v", err)
	}
	if _, err := handlers.Slice.CreateTag(dana, &corev1.CreateTagRequest{
		Slice:    paymentRef,
		Name:     "v1.0.0",
		CommitId: baseCommit,
	}); err != nil {
		t.Fatalf("writer CreateTag: %v", err)
	}
	if _, err := handlers.Slice.ListSliceSecrets(dana, &corev1.ListSliceSecretsRequest{
		Slice: paymentRef,
	}); err != nil {
		t.Fatalf("writer ListSliceSecrets: %v", err)
	}
	// Workflows may check account-level or covering-slice capabilities; verify contributor vs writer at both levels.
	mem.AddAccountRole("user_bob", "acme", "contributor")
	_, err = handlers.Workflow.TriggerWorkflow(bob, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: workflowID,
	})
	wantCode(t, err, codes.PermissionDenied, "contributor account TriggerWorkflow")
	_, err = handlers.Workflow.RerunRun(bob, &corev1.RerunRunRequest{
		RunId: "tr_authz_1",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor account RerunRun")
	_, err = handlers.Workflow.CancelRun(bob, &corev1.CancelRunRequest{
		RunId: "tr_authz_1",
	})
	wantCode(t, err, codes.PermissionDenied, "contributor account CancelRun")

	mem.AddAccountRole("user_dana", "acme", "writer")
	runResp, err := handlers.Workflow.TriggerWorkflow(dana, &corev1.TriggerWorkflowRequest{
		Account:    "acme",
		WorkflowId: workflowID,
	})
	if err != nil {
		t.Fatalf("writer TriggerWorkflow: %v", err)
	}
	if _, err := handlers.Workflow.CancelRun(dana, &corev1.CancelRunRequest{
		RunId: runResp.GetRun().GetId(),
	}); err != nil {
		t.Fatalf("writer CancelRun: %v", err)
	}
	if _, err := handlers.Workflow.RerunRun(dana, &corev1.RerunRunRequest{
		RunId: "tr_authz_1",
	}); err != nil {
		t.Fatalf("writer RerunRun: %v", err)
	}
	// A writer who does not own the changeset cannot submit it (design/36 section 2) ...
	_, err = handlers.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               bobCS.GetId(),
		ExpectedCurrentPatchsetId: bobPatchResp.GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "non-owner writer SubmitChangeset")
	// ... until a slice admin makes it a collaborator.
	if _, err := handlers.Changeset.AddChangesetCollaborator(erin, &corev1.AddChangesetCollaboratorRequest{
		ChangesetId: bobCS.GetId(),
		Username:    "dana",
	}); err != nil {
		t.Fatalf("admin AddChangesetCollaborator: %v", err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(dana, &corev1.SubmitChangesetRequest{
		ChangesetId:               bobCS.GetId(),
		ExpectedCurrentPatchsetId: bobPatchResp.GetId(),
	}); err != nil {
		t.Fatalf("collaborator writer SubmitChangeset: %v", err)
	}

	_, err = handlers.Slice.SetSliceMember(dana, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "carol",
		Role:     "contributor",
	})
	wantCode(t, err, codes.PermissionDenied, "writer SetSliceMember")

	// 5. Slice admin (erin) CAN manage members.
	if _, err := handlers.Slice.SetSliceMember(erin, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "carol",
		Role:     "contributor",
	}); err != nil {
		t.Fatalf("slice admin SetSliceMember: %v", err)
	}
}

func TestContributorPatchsetRunsSecretlessCIUntilWriterApproves(t *testing.T) {
	mem, handlers := newSliceMemberHandlers(t)
	mem.AddPersonalAccount("user_dana", "dana")

	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")   // contributor
	dana := subjectCtx("user_dana") // writer

	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
		Role:     "contributor",
	}); err != nil {
		t.Fatalf("SetSliceMember(bob=contributor): %v", err)
	}
	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "dana",
		Role:     "writer",
	}); err != nil {
		t.Fatalf("SetSliceMember(dana=writer): %v", err)
	}

	autoYAML := `version: 2
checks:
  unit:
    required: true
    runs_on: pool
    secrets: [API_TOKEN]
    container:
      image: alpine
    run: echo ok
`
	baseCommit := commitFileViaAlice(t, alice, handlers, mem, paymentRef, "/acme/payment/.gitslice/config.yaml", autoYAML)

	// Create account secret scoped to /acme.
	if _, err := handlers.Secret.CreateSecret(alice, &corev1.CreateSecretRequest{
		Account: "acme",
		Name:    "API_TOKEN",
		Value:   "super-secret-value",
		Scope:   &corev1.SecretScope{Paths: []string{"/acme"}},
	}); err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	// Register an online workflow runner and attach it to acme/payment.
	paymentSlice, err := mem.Slices.Resolve(context.Background(), paymentRef)
	if err != nil {
		t.Fatalf("Slices.Resolve: %v", err)
	}
	runner, err := mem.Runners.RegisterRunner(context.Background(), storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "ci-runner",
		Runtime:   workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	if err := mem.Runners.ExposeRunner(context.Background(), runner.GetId(), paymentSlice.GetId(), "user_alice"); err != nil {
		t.Fatalf("ExposeRunner: %v", err)
	}
	if _, _, err := mem.Runners.SetSliceRunnerPool(context.Background(), paymentSlice.GetId(), []string{runner.GetId()}); err != nil {
		t.Fatalf("SetSliceRunnerPool: %v", err)
	}
	conn := handlers.Runner.hub.RegisterDaemon(runner.GetId(), "inst-1", 4)
	defer handlers.Runner.hub.UnregisterDaemon(conn)

	// Contributor (bob) creates a patchset touching normal code (not .gitslice/).
	cs, _ := createDispatchTestPatchsetV2(t, bob, handlers, paymentRef, baseCommit, "/acme/payment/app.go", "package payment\n", "contributor patch")

	// Contributor CI runs automatically, but WITHOUT secrets.
	msg1 := waitForPoolAssignRuns(t, conn)
	if len(msg1.GetRuns()) != 1 {
		t.Fatalf("first AssignRuns len = %d, want 1", len(msg1.GetRuns()))
	}
	run1 := msg1.GetRuns()[0]
	if got := run1.GetEnv()["API_TOKEN"]; got != "" {
		t.Fatalf("contributor initial CI leaked API_TOKEN=%q, want empty", got)
	}
	for _, k := range run1.GetSecretEnv() {
		if k == "API_TOKEN" {
			t.Fatalf("contributor initial CI SecretEnv unexpectedly included API_TOKEN: %v", run1.GetSecretEnv())
		}
	}

	// Contributor cannot rerun workflow runs directly.
	_, err = handlers.Workflow.RerunRun(bob, &corev1.RerunRunRequest{
		RunId: run1.GetRunId(),
	})
	wantCode(t, err, codes.PermissionDenied, "contributor RerunRun before approval")

	// Mark run1 failed via epoch-fenced WorkflowRunUpdate so rerun can proceed.
	handlers.Runner.handleWorkflowRunUpdate(context.Background(), runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          run1.GetRunId(),
		ExecutionEpoch: run1.GetExecutionEpoch(),
		Final:          true,
		Conclusion:     "failure",
		ExitCode:       1,
		Summary:        "needs secrets",
	})

	// Code approval alone (ApproveChangeset) must NOT unlock CI secrets (Option A).
	if _, err := handlers.Changeset.ApproveChangeset(dana, &corev1.ApproveChangesetRequest{
		ChangesetId: cs.GetId(),
	}); err != nil {
		t.Fatalf("writer ApproveChangeset: %v", err)
	}
	if _, err := handlers.Workflow.RerunRun(dana, &corev1.RerunRunRequest{
		RunId: run1.GetRunId(),
	}); err != nil {
		t.Fatalf("writer RerunRun: %v", err)
	}
	msg2 := waitForPoolAssignRuns(t, conn)
	if len(msg2.GetRuns()) != 1 {
		t.Fatalf("rerun AssignRuns len = %d, want 1", len(msg2.GetRuns()))
	}
	run2 := msg2.GetRuns()[0]
	if got := run2.GetEnv()["API_TOKEN"]; got != "" {
		t.Fatalf("code-approved rerun unexpectedly leaked API_TOKEN = %q, want empty", got)
	}
	handlers.Runner.handleWorkflowRunUpdate(context.Background(), runner.GetId(), conn, &corev1.WorkflowRunUpdate{
		RunId:          run2.GetRunId(),
		ExecutionEpoch: run2.GetExecutionEpoch(),
		Final:          true,
		Conclusion:     "failure",
		ExitCode:       1,
		Summary:        "still needs secrets",
	})

	// Writer explicitly allows secrets for this revision -> check reruns with secrets injected.
	if _, err := handlers.Check.AllowPatchsetSecrets(dana, &corev1.AllowPatchsetSecretsRequest{
		ChangesetId: cs.GetId(),
	}); err != nil {
		t.Fatalf("writer AllowPatchsetSecrets: %v", err)
	}

	msg3 := waitForPoolAssignRuns(t, conn)
	if len(msg3.GetRuns()) != 1 {
		t.Fatalf("allowed AssignRuns len = %d, want 1", len(msg3.GetRuns()))
	}
	run3 := msg3.GetRuns()[0]
	if got := run3.GetEnv()["API_TOKEN"]; got != "super-secret-value" {
		t.Fatalf("allowed rerun Env[API_TOKEN] = %q, want %q", got, "super-secret-value")
	}
	foundSecretEnv := false
	for _, k := range run3.GetSecretEnv() {
		if strings.EqualFold(k, "API_TOKEN") {
			foundSecretEnv = true
			break
		}
	}
	if !foundSecretEnv {
		t.Fatalf("allowed rerun SecretEnv = %v, want API_TOKEN", run3.GetSecretEnv())
	}
}

func TestAuthorChangesetMutationsRequireActiveAccessAndUnarchivedSlice(t *testing.T) {
	mem, handlers := newSliceMemberHandlers(t)
	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")

	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
		Role:     "contributor",
	}); err != nil {
		t.Fatalf("SetSliceMember(bob=contributor): %v", err)
	}
	head, err := mem.Repository.GetRef(alice, "refs/global/main")
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, err := handlers.Changeset.CreateChangeset(bob, &corev1.CreateChangesetRequest{
		AuthoringSlice: paymentRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "bob initial",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}

	// Downgrading author from contributor to reader revokes UpdateChangesetInfo and AbandonChangeset.
	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
		Role:     "reader",
	}); err != nil {
		t.Fatalf("SetSliceMember(bob=reader): %v", err)
	}
	downgradeTitle := "should fail after downgrade"
	_, err = handlers.Changeset.UpdateChangesetInfo(bob, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: cs.GetId(),
		Title:       &downgradeTitle,
	})
	wantCode(t, err, codes.PermissionDenied, "downgraded reader author UpdateChangesetInfo")
	_, err = handlers.Changeset.AbandonChangeset(bob, &corev1.AbandonChangesetRequest{
		ChangesetId: cs.GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "downgraded reader author AbandonChangeset")

	// Removing author from the slice also revokes UpdateChangesetInfo and AbandonChangeset.
	if _, err := handlers.Slice.RemoveSliceMember(alice, &corev1.RemoveSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
	}); err != nil {
		t.Fatalf("RemoveSliceMember(bob): %v", err)
	}
	unsharedTitle := "should fail after unshare"
	_, err = handlers.Changeset.UpdateChangesetInfo(bob, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: cs.GetId(),
		Title:       &unsharedTitle,
	})
	wantCode(t, err, codes.PermissionDenied, "unshared author UpdateChangesetInfo")
	_, err = handlers.Changeset.AbandonChangeset(bob, &corev1.AbandonChangesetRequest{
		ChangesetId: cs.GetId(),
	})
	wantCode(t, err, codes.PermissionDenied, "unshared author AbandonChangeset")

	// Archiving the slice blocks UpdateChangesetInfo and AbandonChangeset even for the restored author.
	if _, err := handlers.Slice.SetSliceMember(alice, &corev1.SetSliceMemberRequest{
		Slice:    paymentRef,
		Username: "bob",
		Role:     "contributor",
	}); err != nil {
		t.Fatalf("SetSliceMember(bob=contributor restore): %v", err)
	}
	if _, err := handlers.Slice.SetSliceArchived(alice, &corev1.SetSliceArchivedRequest{
		Slice:    paymentRef,
		Archived: true,
	}); err != nil {
		t.Fatalf("SetSliceArchived(true): %v", err)
	}
	archivedTitle := "should fail while archived"
	_, err = handlers.Changeset.UpdateChangesetInfo(bob, &corev1.UpdateChangesetInfoRequest{
		ChangesetId: cs.GetId(),
		Title:       &archivedTitle,
	})
	wantCode(t, err, codes.FailedPrecondition, "archived slice author UpdateChangesetInfo")
	_, err = handlers.Changeset.AbandonChangeset(bob, &corev1.AbandonChangesetRequest{
		ChangesetId: cs.GetId(),
	})
	wantCode(t, err, codes.FailedPrecondition, "archived slice author AbandonChangeset")
}
