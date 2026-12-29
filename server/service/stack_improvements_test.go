package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/workflowspec"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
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
	baseCommit := commitSliceFile(t, ctx, handlers, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  unit:
    required: true
    base_sensitive: false
    runs_on: pool
    container:
      image: alpine
    run: echo unit
  flaky-optional:
    required: false
    base_sensitive: false
    runs_on: pool
    container:
      image: alpine
    run: echo flaky
`)

	stack, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseCommit,
		Title:          "check reuse stack",
	})
	if err != nil {
		t.Fatal(err)
	}
	root, rootPS := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, "", "", baseCommit, "root", "/acme/payment/a.go", "package payment\nconst A = 1\n")
	child, childPS1 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, root.Id, rootPS.Id, baseCommit, "child", "/acme/payment/b.go", "package payment\nconst B = 1\n")

	completeCheckRun := func(csID, psID, workflowID, conclusion string) {
		t.Helper()
		runs, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
			AccountID:   "acme",
			ChangesetID: csID,
			PatchsetID:  psID,
			WorkflowID:  workflowID,
			Limit:       10,
		})
		if err != nil || len(runs) == 0 {
			t.Fatalf("ListRuns(%s, %s, %s) = %d, %v; want >= 1", csID, psID, workflowID, len(runs), err)
		}
		run := runs[0]
		claimed, _, err := mem.Workflows.ClaimRunnerRun(ctx, run.ID, "rnr_test", "rnr_test/inst1", "wls_"+run.ID, 0, time.Minute, time.Minute)
		if err != nil {
			t.Fatalf("ClaimRunnerRun(%s): %v", run.ID, err)
		}
		exitCode := 0
		if conclusion != "success" {
			exitCode = 1
		}
		if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, run.ID, claimed.ExecutionEpoch, conclusion, "", &exitCode); err != nil {
			t.Fatalf("FinishRunAndPromoteStaged(%s): %v", run.ID, err)
		}
		finished, err := mem.Workflows.GetRun(ctx, run.ID)
		if err != nil {
			t.Fatalf("GetRun(%s): %v", run.ID, err)
		}
		handlers.Workflow.Engine.OnRunFinalized(ctx, finished)
	}

	completeCheckRun(root.Id, rootPS.Id, "payment/unit", "success")
	completeCheckRun(child.Id, childPS1.Id, "payment/unit", "success")
	completeCheckRun(child.Id, childPS1.Id, "payment/flaky-optional", "failure")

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

	checksResp, err := handlers.Check.ListChecks(ctx, &corev1.ListChecksRequest{
		ChangesetId: child.Id,
		PatchsetId:  childPS2.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]*corev1.CheckVerdict{}
	for _, c := range checksResp.GetChecks() {
		byKey[c.GetCheckKey()] = c
	}
	if unit := byKey["payment/unit"]; unit == nil || unit.GetStatus() != "passed" || unit.GetActiveEvidence().GetReusedFromSubjectId() == "" {
		t.Fatalf("expected passing check 'payment/unit' to be reused on ps2, got %#v", unit)
	}
	if flaky := byKey["payment/flaky-optional"]; flaky != nil && flaky.GetStatus() == "passed" {
		t.Fatalf("failed check must not be reused as passed across patchsets, got %#v", flaky)
	}
	if flaky := byKey["payment/flaky-optional"]; flaky != nil && flaky.GetActiveEvidence().GetReusedFromSubjectId() != "" {
		t.Fatalf("failed check must not carry over evidence across patchsets, got %#v", flaky)
	}

	// Child can now submit immediately without re-running 'payment/unit'!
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

	seedRun := func(id, wfName string) storage.WorkflowRunRecord {
		t.Helper()
		wf := workflowspec.CompiledWorkflow{
			ID:           "payment/" + wfName,
			Account:      "acme",
			Folder:       "/acme/payment",
			LocalName:    wfName,
			ExecutorKind: workflowspec.ExecutorBash,
			RunsOn:       &workflowspec.RunsOn{TrustClass: workflowspec.TrustClassPool},
			Enabled:      true,
		}
		specJSON, _ := json.Marshal(wf)
		revDigest := "sha256:rev_" + id
		if err := mem.Workflows.PutRevision(ctx, storage.WorkflowRevisionRecord{
			RevisionDigest:   revDigest,
			AccountID:        "acme",
			WorkflowID:       wf.ID,
			CompiledSpecJSON: string(specJSON),
		}); err != nil {
			t.Fatal(err)
		}
		evID := "wev_" + id
		if _, _, err := mem.Workflows.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
			ID:          evID,
			AccountID:   "acme",
			Kind:        storage.EventChangesetUpdated,
			RootEventID: evID,
			TrustLevel:  "trusted",
			ChangesetID: cs.Id,
			PatchsetID:  ps.Id,
			CreatedAt:   time.Now().UTC(),
		}, wf.ID, "test", "dedupe:"+id, time.Hour); err != nil {
			t.Fatal(err)
		}
		inv, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
			ID:             "winv_" + id,
			AccountID:      "acme",
			WorkflowID:     wf.ID,
			EventID:        evID,
			InvocationKey:  "inv:" + id,
			RevisionDigest: revDigest,
			AttemptsUsed:   1,
			MaxAttempts:    1,
			TrustLevel:     "trusted",
			Status:         "active",
		})
		if err != nil {
			t.Fatal(err)
		}
		run := storage.WorkflowRunRecord{
			ID:              "wrun_" + id,
			AccountID:       "acme",
			WorkflowID:      wf.ID,
			InvocationID:    inv.ID,
			ParentScopeID:   "root",
			RootRunID:       "wrun_" + id,
			ScopeKey:        "root",
			IsRoot:          true,
			Attempt:         1,
			ExecutionEpoch:  1,
			Folder:          "/acme/payment",
			Action:          "bash",
			EventID:         evID,
			EventKind:       storage.EventChangesetUpdated,
			ChangesetID:     cs.Id,
			PatchsetID:      ps.Id,
			Phase:           "queued",
			Conclusion:      "none",
			ExecutionTarget: "runner",
			TrustClass:      string(workflowspec.TrustClassPool),
			CreatedAt:       time.Now().UTC(),
		}
		if err := mem.Workflows.CreateRootRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		return run
	}

	queuedRun := seedRun("cancel_q", "lint")
	runningRun := seedRun("cancel_r", "unit")
	claimed, _, err := mem.Workflows.ClaimRunnerRun(ctx, runningRun.ID, "rnr_1", "rnr_1/inst_1", "wls_1", 0, time.Minute, time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun: %v", err)
	}

	canceled, err := mem.Workflows.CancelOpenRunsForChangesetBeforePatchset(ctx, cs.Id, "")
	if err != nil {
		t.Fatalf("CancelOpenRunsForChangesetBeforePatchset(empty patchset): %v", err)
	}
	if len(canceled) != 2 {
		t.Fatalf("canceled count = %d, want 2", len(canceled))
	}
	for _, id := range []string{queuedRun.ID, runningRun.ID} {
		got, err := mem.Workflows.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Phase != "completed" || got.Conclusion != "canceled" {
			t.Fatalf("run %s state = (%q, %q), want (completed, canceled)", id, got.Phase, got.Conclusion)
		}
	}
	if err := mem.Workflows.VerifyActiveRunAccess(ctx, runningRun.ID, claimed.ExecutionEpoch); err == nil {
		t.Fatalf("expected active run access for canceled run %s to be revoked", runningRun.ID)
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
