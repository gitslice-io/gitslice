package service

import (
	"context"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestPathDisjointSpeculativeMergeQueue(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	h := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:     mem.Runners,
		Workflows:     mem.Workflows,
	}, mem.Objects, nil)

	alice := asUser(t, h, "ext_alice_mq", "alice_mq")
	if _, err := h.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "mqorg"}); err != nil {
		t.Fatalf("CreateOrganization: %v", err)
	}
	sliceRef := &corev1.SliceRef{Account: "mqorg", Slice: "app"}
	sl, err := h.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/mqorg/app"},
		Visibility:    "private",
	})
	if err != nil {
		t.Fatalf("CreateSlice: %v", err)
	}

	// Enable path_disjoint_auto_rebase merge queue mode (merge_on_submit remains false).
	updatedSlice, err := h.Slice.SetSliceMergeQueueMode(alice, &corev1.SetSliceMergeQueueModeRequest{
		Slice: sliceRef,
		Mode:  storage.MergeQueueModePathDisjointAutoRebase,
	})
	if err != nil || updatedSlice.GetMergeQueueMode() != storage.MergeQueueModePathDisjointAutoRebase {
		t.Fatalf("SetSliceMergeQueueMode = (%v, %v)", updatedSlice, err)
	}

	// Seed an initial file so we have a shared base commit.
	head0, _ := mem.Repository.GetRef(ctx, "refs/global/main")
	seedBlob, seedHash := putTestBlob(t, ctx, mem, sl.GetId(), []byte("shared line 1\n"))
	seedCS, _ := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef, BaseCommitId: head0.GetCommitId(), Title: "seed",
	})
	seedPS, _ := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId: seedCS.GetId(), BaseCommitId: head0.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{Op: "add", Path: "/mqorg/app/shared.txt", BlobId: seedBlob, ContentHash: seedHash, Mode: 0o100644}},
	})
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: seedCS.GetId(), ExpectedCurrentPatchsetId: seedPS.GetId(),
	}); err != nil {
		t.Fatalf("submit seed: %v", err)
	}
	_, _ = mem.Changesets.PublishPendingForRef(ctx, "refs/global/main", 16)
	baseHead, _ := mem.Repository.GetRef(ctx, "refs/global/main")

	// Two agents create changesets from the SAME base commit touching DISJOINT files: a.txt and b.txt.
	aBlob, aHash := putTestBlob(t, ctx, mem, sl.GetId(), []byte("file a\n"))
	bBlob, bHash := putTestBlob(t, ctx, mem, sl.GetId(), []byte("file b\n"))

	csA, _ := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef, BaseCommitId: baseHead.GetCommitId(), Title: "agent A",
	})
	psA, _ := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId: csA.GetId(), BaseCommitId: baseHead.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{Op: "add", Path: "/mqorg/app/a.txt", BlobId: aBlob, ContentHash: aHash, Mode: 0o100644}},
	})

	csB, _ := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef, BaseCommitId: baseHead.GetCommitId(), Title: "agent B",
	})
	psB, _ := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId: csB.GetId(), BaseCommitId: baseHead.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{Op: "add", Path: "/mqorg/app/b.txt", BlobId: bBlob, ContentHash: bHash, Mode: 0o100644}},
	})

	// Agent A lands first.
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: csA.GetId(), ExpectedCurrentPatchsetId: psA.GetId(),
	}); err != nil {
		t.Fatalf("submit csA: %v", err)
	}
	_, _ = mem.Changesets.PublishPendingForRef(ctx, "refs/global/main", 16)

	// Agent B has a stale base, but touches a strictly disjoint path -> auto-rebases and lands!
	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: csB.GetId(), ExpectedCurrentPatchsetId: psB.GetId(),
	}); err != nil {
		t.Fatalf("submit path-disjoint csB: %v, want auto-rebase success", err)
	}
	_, _ = mem.Changesets.PublishPendingForRef(ctx, "refs/global/main", 16)

	// Now create two changesets from the SAME head touching the SAME file shared.txt (overlapping!).
	head2, _ := mem.Repository.GetRef(ctx, "refs/global/main")
	s1Blob, s1Hash := putTestBlob(t, ctx, mem, sl.GetId(), []byte("shared line 1\nagent 1 edit\n"))
	s2Blob, s2Hash := putTestBlob(t, ctx, mem, sl.GetId(), []byte("shared line 1\nagent 2 edit\n"))

	csO1, _ := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef, BaseCommitId: head2.GetCommitId(), Title: "overlap 1",
	})
	psO1, _ := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId: csO1.GetId(), BaseCommitId: head2.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{Op: "update", Path: "/mqorg/app/shared.txt", BlobId: s1Blob, ContentHash: s1Hash, Mode: 0o100644}},
	})
	csO2, _ := h.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef, BaseCommitId: head2.GetCommitId(), Title: "overlap 2",
	})
	psO2, _ := h.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId: csO2.GetId(), BaseCommitId: head2.GetCommitId(),
		FileEdits: []*corev1.FileEdit{{Op: "update", Path: "/mqorg/app/shared.txt", BlobId: s2Blob, ContentHash: s2Hash, Mode: 0o100644}},
	})

	if _, err := h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: csO1.GetId(), ExpectedCurrentPatchsetId: psO1.GetId(),
	}); err != nil {
		t.Fatalf("submit csO1: %v", err)
	}
	_, _ = mem.Changesets.PublishPendingForRef(ctx, "refs/global/main", 16)

	_, err = h.Changeset.SubmitChangeset(alice, &corev1.SubmitChangesetRequest{
		ChangesetId: csO2.GetId(), ExpectedCurrentPatchsetId: psO2.GetId(),
	})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "/mqorg/app/shared.txt") {
		t.Fatalf("submit overlapping csO2 = %v, want FailedPrecondition naming /mqorg/app/shared.txt", err)
	}
}
