package service

import (
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestPublishPromotesOpenStackChildrenAndRestacksCleanly(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "auto-advance stack",
	})
	if err != nil {
		t.Fatal(err)
	}

	root, rootPS := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, "", "", ref.CommitId, "root", "/acme/payment/root.go", "package payment\nconst Root = 1\n")
	child, childPS := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, root.Id, rootPS.Id, ref.CommitId, "child", "/acme/payment/child.go", "package payment\nconst Child = 1\n")
	grandchild, _ := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, child.Id, childPS.Id, ref.CommitId, "grandchild", "/acme/payment/grandchild.go", "package payment\nconst Grandchild = 1\n")

	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               root.Id,
		ExpectedCurrentPatchsetId: rootPS.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset(root): %v", err)
	}
	if published, err := mem.Changesets.PublishPending(ctx, 10); err != nil || published != 1 {
		t.Fatalf("PublishPending = %d, %v; want 1, nil", published, err)
	}

	submittedRoot, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: root.Id})
	if err != nil {
		t.Fatal(err)
	}
	afterPublish, err := handlers.Stack.GetStack(ctx, &corev1.GetStackRequest{StackId: stack.Id})
	if err != nil {
		t.Fatal(err)
	}
	if afterPublish.BaseCommitId != submittedRoot.CommitId {
		t.Fatalf("stack BaseCommitId = %q, want %q", afterPublish.BaseCommitId, submittedRoot.CommitId)
	}
	if afterPublish.RootEntryId != child.Id {
		t.Fatalf("stack RootEntryId = %q, want %q", afterPublish.RootEntryId, child.Id)
	}
	childEntry := stackEntryForTest(t, afterPublish, child.Id)
	if childEntry.ParentChangesetId != "" || childEntry.ParentPatchsetId != "" || childEntry.Depth != 0 || childEntry.State != "needs_restack" {
		t.Fatalf("unexpected promoted child entry: %#v", childEntry)
	}
	grandchildEntry := stackEntryForTest(t, afterPublish, grandchild.Id)
	if grandchildEntry.ParentChangesetId != child.Id || grandchildEntry.Depth != 1 || grandchildEntry.State != "needs_restack" {
		t.Fatalf("unexpected grandchild entry after root publish: %#v", grandchildEntry)
	}

	restacked, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:            stack.Id,
		TargetBaseCommitId: submittedRoot.CommitId,
	})
	if err != nil {
		t.Fatalf("Restack after root publish: %v", err)
	}
	if restacked.Status != "clean" || len(restacked.Entries) != 2 {
		t.Fatalf("unexpected restack response: %#v", restacked)
	}
	restackedChild, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: child.Id})
	if err != nil {
		t.Fatal(err)
	}
	curChildPS := currentPatchset(restackedChild)
	if curChildPS.BaseKind != "commit" || curChildPS.BaseCommitId != submittedRoot.CommitId {
		t.Fatalf("restacked child patchset base = (%q, %q), want (commit, %q)", curChildPS.BaseKind, curChildPS.BaseCommitId, submittedRoot.CommitId)
	}
}

func TestRestackReusesPassingChecksOnlyOnIdenticalResultTree(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSliceWithSubmitSettings(sliceRef, []string{"/acme/payment"}, "private", 0)
	putRootCheckFileForDispatchTest(t, mem, "unit", "echo unit")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "check reuse stack",
	})
	if err != nil {
		t.Fatal(err)
	}
	root, rootPS := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, "", "", ref.CommitId, "root", "/acme/payment/a.go", "package payment\nconst A = 1\n")
	child, childPS1 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, root.Id, rootPS.Id, ref.CommitId, "child", "/acme/payment/b.go", "package payment\nconst B = 1\n")

	recordCheck := func(csID, psID, checkName, status string) {
		t.Helper()
		run, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
			ChangesetID: csID,
			PatchsetID:  psID,
			CheckName:   checkName,
			Provenance:  "ci",
			Status:      "running",
		})
		if err != nil {
			t.Fatal(err)
		}
		exitCode := int32(0)
		if status != "passed" {
			exitCode = 1
		}
		if _, err := mem.Checks.UpdateCheckRunStatus(ctx, run.Id, status, exitCode, "initial "+status); err != nil {
			t.Fatal(err)
		}
	}

	recordCheck(root.Id, rootPS.Id, "unit", "passed")
	recordCheck(child.Id, childPS1.Id, "unit", "passed")
	recordCheck(child.Id, childPS1.Id, "flaky-optional", "failed")

	// Land root; child's restacked tree on root's commit has the exact same ResultTreeId.
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               root.Id,
		ExpectedCurrentPatchsetId: rootPS.Id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	landedRoot, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: root.Id})
	if err != nil {
		t.Fatal(err)
	}

	restacked, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:            stack.Id,
		TargetBaseCommitId: landedRoot.CommitId,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(restacked.Entries) != 1 {
		t.Fatalf("restacked entries = %d, want 1", len(restacked.Entries))
	}
	childPS2 := currentPatchset(restacked.Entries[0])
	if childPS2.ResultTreeId != childPS1.ResultTreeId {
		t.Fatalf("ResultTreeId changed across pure parent-landed restack: %q vs %q", childPS2.ResultTreeId, childPS1.ResultTreeId)
	}

	runsPS2, err := mem.Checks.ListCheckRuns(ctx, child.Id, childPS2.Id)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*corev1.CheckRun{}
	for _, r := range runsPS2 {
		byName[r.CheckName] = r
	}
	if byName["unit"] == nil || byName["unit"].Status != "passed" {
		t.Fatalf("expected passing check 'unit' to be reused on ps2, got %#v", byName["unit"])
	}
	if byName["flaky-optional"] != nil {
		t.Fatalf("failed check must not be reused across patchsets, got %#v", byName["flaky-optional"])
	}

	// Child can now submit immediately without re-running 'unit'!
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               child.Id,
		ExpectedCurrentPatchsetId: childPS2.Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset(child) after tree-identical check reuse failed: %v", err)
	}
}

func TestAbandonChangesetCancelsOpenQueuedAndRunningCheckRuns(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "abandon check cancel",
	})
	if err != nil {
		t.Fatal(err)
	}
	cs, ps := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, "", "", ref.CommitId, "draft", "/acme/payment/cancel.go", "package payment\n")
	queuedRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "lint",
		DaemonID:    "dmn_1",
		Provenance:  "ci",
		Status:      "queued",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Checks.ClaimCheckRuns(ctx, "dmn_1", "inst_1", 1, time.Minute); err != nil {
		t.Fatal(err)
	}
	runningRun, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		CheckName:   "unit",
		DaemonID:    "dmn_1",
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatal(err)
	}

	canceled, err := mem.Checks.CancelOpenCheckRunsBeforePatchset(ctx, cs.Id, "")
	if err != nil {
		t.Fatalf("CancelOpenCheckRunsBeforePatchset(empty patchset): %v", err)
	}
	if len(canceled) != 2 {
		t.Fatalf("canceled count = %d, want 2", len(canceled))
	}
	for _, id := range []string{queuedRun.Id, runningRun.Id} {
		got, err := mem.Checks.GetCheckRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "canceled" {
			t.Fatalf("run %s status = %q, want canceled", id, got.Status)
		}
	}
	claimed, err := mem.Checks.ListClaimedCheckRuns(ctx, "inst_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 0 {
		t.Fatalf("claimed runs after cancel = %d, want 0", len(claimed))
	}
}

func TestRestackStopsAtFirstConflictedLayerInSubtree(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "bottom-up conflict stack",
	})
	if err != nil {
		t.Fatal(err)
	}
	c1, ps1 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, "", "", ref.CommitId, "c1", "/acme/payment/shared.go", "package payment\nconst V = 1\n")
	c2, ps2 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, c1.Id, ps1.Id, ref.CommitId, "c2", "/acme/payment/shared.go", "package payment\nconst V = 2\n")
	c3, ps3 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, c2.Id, ps2.Id, ref.CommitId, "c3", "/acme/payment/other.go", "package payment\nconst Other = 1\n")

	// Modify c1 on the same line so c2 conflicts during restack.
	conflictBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("package payment\nconst V = 99\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:               c1.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
		BaseCommitId:              ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/shared.go",
			BlobId:      conflictBlob.BlobId,
			ContentHash: conflictBlob.ContentHash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:          stack.Id,
		StartChangesetId: c1.Id,
	})
	if err != nil {
		t.Fatalf("Restack: %v", err)
	}
	if res.Status != "conflicts" {
		t.Fatalf("Restack status = %q, want conflicts", res.Status)
	}
	// Only c2 should have received a conflict patchset; c3 must NOT have been
	// given a cascaded conflict patchset on top of broken c2.
	gotC3, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: c3.Id})
	if err != nil {
		t.Fatal(err)
	}
	if gotC3.CurrentPatchsetId != ps3.Id {
		t.Fatalf("c3 was restacked onto conflicted c2 (patchset %s != %s)", gotC3.CurrentPatchsetId, ps3.Id)
	}
}
