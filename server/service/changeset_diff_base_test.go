package service

import (
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDiffChangesetBaseCheckpointSelectors(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	upload := func(content string) *corev1.UploadBlobResponse {
		t.Helper()
		blob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Data:  []byte(content),
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatal(err)
		}
		return blob
	}

	const filePath = "/acme/payment/app.txt"

	// Seed commit C1 with initial file content.
	commitC1 := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		filePath: "line1-v1\nline2-v1\n",
	}, "seed v1")

	// Start the changeset under review at base C1 -> P1 edits line2.
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   commitC1,
		Title:          "feature on C1 then rebased onto C2",
	})
	if err != nil {
		t.Fatal(err)
	}
	p1Blob := upload("line1-v1\nline2-feature\n")
	ps1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: commitC1,
		FileEdits: []*corev1.FileEdit{{
			Op: "upsert", Path: filePath, BlobId: p1Blob.BlobId, ContentHash: p1Blob.ContentHash, Mode: 0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Upstream lands C2 editing line1.
	commitC2 := landFilesForHotMergeTest(t, ctx, mem, handlers, sliceRef, map[string]string{
		filePath: "line1-upstream-v2\nline2-v1\n",
	}, "upstream C2")

	// Rebase the changeset onto C2 -> P2 carries both upstream line1 and feature line2.
	p2Blob := upload("line1-upstream-v2\nline2-feature\n")
	ps2, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: ps1.Id,
		BaseCommitId:              commitC2,
		PatchsetKind:              "sync",
		FileEdits: []*corev1.FileEdit{{
			Op: "upsert", Path: filePath, BlobId: p2Blob.BlobId, ContentHash: p2Blob.ContentHash, Mode: 0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Diff between old base (base:ps1) and new base (base:ps2): shows upstream C1 -> C2 change only.
	baseToBase, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId:  cs.Id,
		FromPatchset: "base:" + ps1.Id,
		ToPatchset:   "base:" + ps2.Id,
	})
	if err != nil {
		t.Fatalf("DiffChangeset(base:ps1 -> base:ps2): %v", err)
	}
	if baseToBase.FromPatchsetId != "base:"+ps1.Id || baseToBase.ToPatchsetId != "base:"+ps2.Id {
		t.Fatalf("unexpected endpoint IDs: from=%q to=%q", baseToBase.FromPatchsetId, baseToBase.ToPatchsetId)
	}
	if !strings.Contains(baseToBase.Diff, "-line1-v1") || !strings.Contains(baseToBase.Diff, "+line1-upstream-v2") {
		t.Fatalf("base->base diff missing upstream change:\n%s", baseToBase.Diff)
	}
	if strings.Contains(baseToBase.Diff, "line2-feature") {
		t.Fatalf("base->base diff should not include feature change:\n%s", baseToBase.Diff)
	}

	// 2. Empty from with to=base:ps2 defaults from to the first patchset's base (base:ps1).
	implicitBaseToBase, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		ToPatchset:  "base:2",
	})
	if err != nil {
		t.Fatalf("DiffChangeset('' -> base:2): %v", err)
	}
	if implicitBaseToBase.FromPatchsetId != "base:"+ps1.Id || implicitBaseToBase.ToPatchsetId != "base:"+ps2.Id {
		t.Fatalf("unexpected implicit endpoint IDs: from=%q to=%q", implicitBaseToBase.FromPatchsetId, implicitBaseToBase.ToPatchsetId)
	}
	if implicitBaseToBase.Diff != baseToBase.Diff {
		t.Fatalf("implicit base->base diff mismatch:\ngot:\n%s\nwant:\n%s", implicitBaseToBase.Diff, baseToBase.Diff)
	}

	// 3. Diff between old base (base:ps1) and rebased patchset (ps2): shows both upstream + feature edits.
	oldBaseToP2, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId:  cs.Id,
		FromPatchset: "base:" + ps1.Id,
		ToPatchset:   ps2.Id,
	})
	if err != nil {
		t.Fatalf("DiffChangeset(base:ps1 -> ps2): %v", err)
	}
	if !strings.Contains(oldBaseToP2.Diff, "+line1-upstream-v2") || !strings.Contains(oldBaseToP2.Diff, "+line2-feature") {
		t.Fatalf("base:ps1 -> ps2 diff missing combined changes:\n%s", oldBaseToP2.Diff)
	}

	// 4. Diff between new base (base:ps2) and rebased patchset (ps2): matches default "" -> ps2 (feature only).
	newBaseToP2, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId:  cs.Id,
		FromPatchset: "base:" + ps2.Id,
		ToPatchset:   ps2.Id,
	})
	if err != nil {
		t.Fatalf("DiffChangeset(base:ps2 -> ps2): %v", err)
	}
	defaultP2, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		ToPatchset:  ps2.Id,
	})
	if err != nil {
		t.Fatalf("DiffChangeset('' -> ps2): %v", err)
	}
	if defaultP2.FromPatchsetId != "" {
		t.Fatalf("defaultP2.FromPatchsetId = %q, want empty", defaultP2.FromPatchsetId)
	}
	if newBaseToP2.Diff != defaultP2.Diff {
		t.Fatalf("base:ps2 -> ps2 diff != default '' -> ps2:\ngot:\n%s\nwant:\n%s", newBaseToP2.Diff, defaultP2.Diff)
	}
	if strings.Contains(newBaseToP2.Diff, "-line1-v1") {
		t.Fatalf("base:ps2 -> ps2 should not show upstream diff:\n%s", newBaseToP2.Diff)
	}

	// 5. StatsOnly works with base: selectors and caches independently from non-base keys.
	statsResp, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId:  cs.Id,
		FromPatchset: "base:" + ps1.Id,
		ToPatchset:   "base:" + ps2.Id,
		StatsOnly:    true,
	})
	if err != nil {
		t.Fatalf("DiffChangeset(statsOnly base->base): %v", err)
	}
	if len(statsResp.FileStats) != 1 || statsResp.FileStats[0].Additions != 1 || statsResp.FileStats[0].Deletions != 1 {
		t.Fatalf("unexpected base->base stats: %+v", statsResp.FileStats)
	}

	// 6. Invalid base selectors return clear gRPC errors.
	if _, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId:  cs.Id,
		FromPatchset: "base:",
		ToPatchset:   ps2.Id,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty base selector code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId:  cs.Id,
		FromPatchset: "base:ps_missing",
		ToPatchset:   ps2.Id,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("missing base selector code = %v, want NotFound", status.Code(err))
	}
}
