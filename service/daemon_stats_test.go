package service

import (
	"context"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

func TestGetDaemonStatsAndListDaemonsSummary(t *testing.T) {
	ctx := context.Background()
	mem, handlers := newSliceMemberHandlers(t)

	alice := subjectCtx("user_alice")
	bob := subjectCtx("user_bob")

	// Register daemon for alice.
	daemon, err := mem.Agents.RegisterDaemon(ctx, storage.AgentDaemonInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "mac-pro",
		Runtime:   "automation",
		Version:   "0.4.40",
	})
	if err != nil {
		t.Fatalf("RegisterDaemon: %v", err)
	}

	// Create a changeset + patchset + check runs for that daemon.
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

	r1, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		CheckName:   "unit",
		DaemonID:    daemon.GetId(),
		Provenance:  "ci",
		Status:      "queued",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun r1: %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, r1.GetId(), "running", 0, ""); err != nil {
		t.Fatalf("running r1: %v", err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, r1.GetId(), "passed", 0, "ok"); err != nil {
		t.Fatalf("passed r1: %v", err)
	}

	r2, err := mem.Checks.CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		CheckName:   "e2e",
		DaemonID:    daemon.GetId(),
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun r2: %v", err)
	}

	// 1. ListDaemons attaches stats_24h.
	listed, err := handlers.Agent.ListDaemons(alice, &corev1.ListDaemonsRequest{})
	if err != nil {
		t.Fatalf("ListDaemons: %v", err)
	}
	if len(listed.GetDaemons()) != 1 {
		t.Fatalf("listed = %d, want 1", len(listed.GetDaemons()))
	}
	s24 := listed.GetDaemons()[0].GetStats_24H()
	if s24 == nil || s24.GetTotalRuns() != 2 || s24.GetPassedRuns() != 1 || s24.GetRunningRuns() != 1 {
		t.Fatalf("stats_24h = %+v", s24)
	}

	// 2. GetDaemonStats returns detailed breakdown for owner.
	stats, err := handlers.Agent.GetDaemonStats(alice, &corev1.GetDaemonStatsRequest{
		DaemonId: daemon.GetId(),
		Window:   "7d",
	})
	if err != nil {
		t.Fatalf("GetDaemonStats: %v", err)
	}
	if stats.GetWindow() != "7d" || len(stats.GetBuckets()) != 7 {
		t.Fatalf("window=%q buckets=%d", stats.GetWindow(), len(stats.GetBuckets()))
	}
	if stats.GetSummary().GetTotalRuns() != 2 || len(stats.GetChecks()) != 2 || len(stats.GetRecentRuns()) != 2 {
		t.Fatalf("unexpected stats: summary=%+v checks=%d recent=%d", stats.GetSummary(), len(stats.GetChecks()), len(stats.GetRecentRuns()))
	}
	if stats.GetRecentRuns()[0].GetId() != r2.GetId() {
		t.Fatalf("expected active run %s first, got %s", r2.GetId(), stats.GetRecentRuns()[0].GetId())
	}

	// 3. Invalid window rejected with InvalidArgument.
	if _, err := handlers.Agent.GetDaemonStats(alice, &corev1.GetDaemonStatsRequest{
		DaemonId: daemon.GetId(),
		Window:   "999d",
	}); grpcstatus.Code(err) != codes.InvalidArgument {
		t.Fatalf("bad window err = %v, want InvalidArgument", err)
	}

	// 4. Non-manager (bob) gets NotFound (does not leak daemon existence or changeset IDs).
	if _, err := handlers.Agent.GetDaemonStats(bob, &corev1.GetDaemonStatsRequest{
		DaemonId: daemon.GetId(),
		Window:   "24h",
	}); grpcstatus.Code(err) != codes.NotFound {
		t.Fatalf("stranger err = %v, want NotFound", err)
	}
}
