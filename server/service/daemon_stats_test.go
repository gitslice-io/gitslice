package service

import (
	"context"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestGetRunnerStatsAndListRunnersSummary(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)

	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")

	// Register workflow runner for alice.
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "mac-pro",
		Runtime:   workflowRunnerRuntime,
		Version:   "0.4.40",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}

	// Create a changeset + patchset + workflow runs for that runner.
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	ref, err := mem.Repository.GetRef(ctx, "refs/global/main")
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	upload, err := handlers.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Data:  []byte("hi\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob: %v", err)
	}
	cs, err := handlers.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		BaseCommitId:   ref.CommitId,
		Title:          "test stats",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/a.txt",
			BlobId:      upload.GetBlobId(),
			ContentHash: upload.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	psID := ps.GetId()

	// Run 1: completed success on runner.
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_stats_1",
		AccountID:      "acme",
		WorkflowID:     "payment/unit",
		RevisionDigest: "sha256:rev_unit",
		EventID:        "wev_stats_1",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation r1: %v", err)
	}
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_stats_1",
		InvocationID:    "winv_stats_1",
		AccountID:       "acme",
		WorkflowID:      "payment/unit",
		Folder:          "/acme/payment",
		Action:          "bash",
		ExecutionTarget: "runner",
		TrustClass:      "pool",
		ChangesetID:     cs.GetId(),
		PatchsetID:      psID,
		Phase:           "queued",
	}); err != nil {
		t.Fatalf("CreateRootRun r1: %v", err)
	}
	claimed1, _, err := mem.Workflows.ClaimRunnerRun(ctx, "wrun_stats_1", runner.GetId(), "sess_1", "wls_1", 0, time.Minute, 5*time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun r1: %v", err)
	}
	exitZero := 0
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, claimed1.ID, claimed1.ExecutionEpoch, "success", "", &exitZero); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged r1: %v", err)
	}

	// Run 2: currently running on runner.
	if _, _, err := mem.Workflows.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "winv_stats_2",
		AccountID:      "acme",
		WorkflowID:     "payment/e2e",
		RevisionDigest: "sha256:rev_e2e",
		EventID:        "wev_stats_2",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation r2: %v", err)
	}
	if err := mem.Workflows.CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_stats_2",
		InvocationID:    "winv_stats_2",
		AccountID:       "acme",
		WorkflowID:      "payment/e2e",
		Folder:          "/acme/payment",
		Action:          "bash",
		ExecutionTarget: "runner",
		TrustClass:      "pool",
		ChangesetID:     cs.GetId(),
		PatchsetID:      psID,
		Phase:           "queued",
	}); err != nil {
		t.Fatalf("CreateRootRun r2: %v", err)
	}
	claimed2, _, err := mem.Workflows.ClaimRunnerRun(ctx, "wrun_stats_2", runner.GetId(), "sess_2", "wls_2", 0, time.Minute, 5*time.Minute)
	if err != nil {
		t.Fatalf("ClaimRunnerRun r2: %v", err)
	}

	// 1. ListRunners attaches stats_24h.
	listed, err := handlers.Runner.ListRunners(alice, &corev1.ListRunnersRequest{})
	if err != nil {
		t.Fatalf("ListRunners: %v", err)
	}
	if len(listed.GetRunners()) != 1 {
		t.Fatalf("listed = %d, want 1", len(listed.GetRunners()))
	}
	s24 := listed.GetRunners()[0].GetStats_24H()
	if s24 == nil || s24.GetTotalRuns() != 2 || s24.GetPassedRuns() != 1 || s24.GetRunningRuns() != 1 {
		t.Fatalf("stats_24h = %+v", s24)
	}

	// 2. GetRunnerStats returns detailed breakdown for owner.
	stats, err := handlers.Runner.GetRunnerStats(alice, &corev1.GetRunnerStatsRequest{
		RunnerId: runner.GetId(),
		Window:   "7d",
	})
	if err != nil {
		t.Fatalf("GetRunnerStats: %v", err)
	}
	if stats.GetWindow() != "7d" || len(stats.GetBuckets()) != 7 {
		t.Fatalf("window=%q buckets=%d", stats.GetWindow(), len(stats.GetBuckets()))
	}
	if stats.GetSummary().GetTotalRuns() != 2 || len(stats.GetWorkflows()) != 2 || len(stats.GetRecentRuns()) != 2 {
		t.Fatalf("unexpected stats: summary=%+v workflows=%d recent=%d", stats.GetSummary(), len(stats.GetWorkflows()), len(stats.GetRecentRuns()))
	}
	if stats.GetRecentRuns()[0].GetId() != claimed2.ID {
		t.Fatalf("expected active run %s first, got %s", claimed2.ID, stats.GetRecentRuns()[0].GetId())
	}

	// 3. Invalid window rejected with InvalidArgument.
	if _, err := handlers.Runner.GetRunnerStats(alice, &corev1.GetRunnerStatsRequest{
		RunnerId: runner.GetId(),
		Window:   "999d",
	}); grpcstatus.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad window err = %v, want InvalidArgument", err)
	}

	// 4. Non-manager (bob) gets NotFound (does not leak runner existence or changeset IDs).
	if _, err := handlers.Runner.GetRunnerStats(bob, &corev1.GetRunnerStatsRequest{
		RunnerId: runner.GetId(),
		Window:   "24h",
	}); grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("stranger err = %v, want NotFound", err)
	}
}
