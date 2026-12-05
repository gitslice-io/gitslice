package service

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type countingStackChangesetStore struct {
	storage.ChangesetStore
	getStackCalls    atomic.Int32
	addPatchsetCalls atomic.Int32
}

func (s *countingStackChangesetStore) GetStack(ctx context.Context, stackID string) (*corev1.ChangesetStack, error) {
	s.getStackCalls.Add(1)
	return s.ChangesetStore.GetStack(ctx, stackID)
}

func (s *countingStackChangesetStore) AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error) {
	s.addPatchsetCalls.Add(1)
	return s.ChangesetStore.AddPatchset(ctx, changesetID, expectedCurrentPatchsetID, patchset)
}

func TestSubmitStackDeepStackLinearRestackCount(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	counter := &countingStackChangesetStore{ChangesetStore: mem.Changesets}
	handlers.Stack.Changesets = counter
	handlers.Changeset.Changesets = counter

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
		Title:          "deep linear stack",
	})
	if err != nil {
		t.Fatal(err)
	}

	const depth = 10
	entries := make([]*corev1.Changeset, 0, depth)
	patchsets := make([]*corev1.Patchset, 0, depth)
	parentID, parentPSID := "", ""
	for i := 0; i < depth; i++ {
		cs, ps := createStackEntryWithPatchset(
			t,
			ctx,
			handlers,
			stack.Id,
			parentID,
			parentPSID,
			ref.CommitId,
			fmt.Sprintf("layer-%d", i),
			fmt.Sprintf("/acme/payment/deep/layer_%02d.go", i),
			fmt.Sprintf("package deep\nconst Layer%d = %d\n", i, i),
		)
		entries = append(entries, cs)
		patchsets = append(patchsets, ps)
		parentID = cs.Id
		parentPSID = ps.Id
	}

	// Land layer-0 first so layers 1..9 all transition to needs_restack.
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
		ChangesetId:               entries[0].Id,
		ExpectedCurrentPatchsetId: patchsets[0].Id,
	}); err != nil {
		t.Fatalf("SubmitChangeset(layer-0): %v", err)
	}
	if published, err := mem.Changesets.PublishPending(ctx, 10); err != nil || published != 1 {
		t.Fatalf("PublishPending(layer-0) = (%d, %v), want (1, nil)", published, err)
	}

	// Reset counters right before SubmitStack.
	counter.getStackCalls.Store(0)
	counter.addPatchsetCalls.Store(0)

	res, err := handlers.Stack.SubmitStack(ctx, &corev1.SubmitStackRequest{StackId: stack.Id})
	if err != nil {
		t.Fatalf("SubmitStack: %v", err)
	}
	if res.Status != "submitted" || len(res.Results) != depth {
		t.Fatalf("SubmitStack = (status=%q, len=%d), want (submitted, %d)", res.Status, len(res.Results), depth)
	}
	if res.Results[0].Status != "submitted" {
		t.Fatalf("layer-0 result = %+v, want submitted", res.Results[0])
	}
	for i := 1; i < depth; i++ {
		if res.Results[i].Status != "pending_publish" {
			t.Fatalf("layer-%d result = %+v, want pending_publish", i, res.Results[i])
		}
	}

	// Assert O(1) GetStack calls (only the initial load) and O(D) restack patchsets
	// (depth-1 = 9, NOT O(D^2) = 45!).
	if got := counter.getStackCalls.Load(); got != 1 {
		t.Fatalf("GetStack calls during SubmitStack = %d, want 1", got)
	}
	if got := counter.addPatchsetCalls.Load(); got != depth-1 {
		t.Fatalf("restack AddPatchset calls during SubmitStack = %d, want %d (O(D), not O(D^2))", got, depth-1)
	}
	for i := 1; i < depth; i++ {
		gotCS, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: entries[i].Id})
		if err != nil {
			t.Fatalf("GetChangeset(layer-%d): %v", i, err)
		}
		if gotCS.CurrentPatchsetNumber != 2 {
			t.Fatalf("layer-%d CurrentPatchsetNumber = %d, want 2 (restacked exactly once)", i, gotCS.CurrentPatchsetNumber)
		}
	}

	if published, err := mem.Changesets.PublishPending(ctx, 20); err != nil || published != depth-1 {
		t.Fatalf("PublishPending(remaining) = (%d, %v), want (%d, nil)", published, err, depth-1)
	}
	closedStack, err := handlers.Stack.GetStack(ctx, &corev1.GetStackRequest{StackId: stack.Id})
	if err != nil {
		t.Fatal(err)
	}
	if closedStack.Status != "closed" {
		t.Fatalf("stack status after publish = %q, want closed", closedStack.Status)
	}
}

func TestSubmitStackPartialConflictDoesNotCascadeRestackDescendants(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	counter := &countingStackChangesetStore{ChangesetStore: mem.Changesets}
	handlers.Stack.Changesets = counter
	handlers.Changeset.Changesets = counter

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
		Title:          "partial conflict stack",
	})
	if err != nil {
		t.Fatal(err)
	}

	c0, ps0 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, "", "", ref.CommitId, "c0", "/acme/payment/conflict/shared.go", "package conflict\nconst V = 1\n")
	c1, ps1 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, c0.Id, ps0.Id, ref.CommitId, "c1", "/acme/payment/conflict/shared.go", "package conflict\nconst V = 2\n")
	c2, ps2 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, c1.Id, ps1.Id, ref.CommitId, "c2", "/acme/payment/conflict/c2.go", "package conflict\nconst C2 = 1\n")
	c3, ps3 := createStackEntryWithPatchset(t, ctx, handlers, stack.Id, c2.Id, ps2.Id, ref.CommitId, "c3", "/acme/payment/conflict/c3.go", "package conflict\nconst C3 = 1\n")

	// Update c0 on the same line so c1 conflicts when restacked onto c0.
	updatedBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("package conflict\nconst V = 99\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:               c0.Id,
		ExpectedCurrentPatchsetId: ps0.Id,
		BaseCommitId:              ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/acme/payment/conflict/shared.go",
			BlobId:      updatedBlob.BlobId,
			ContentHash: updatedBlob.ContentHash,
			Mode:        0o100644,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	counter.getStackCalls.Store(0)
	counter.addPatchsetCalls.Store(0)

	res, err := handlers.Stack.SubmitStack(ctx, &corev1.SubmitStackRequest{StackId: stack.Id})
	if err != nil {
		t.Fatalf("SubmitStack: %v", err)
	}
	if res.Status != "partial" || len(res.Results) != 4 {
		t.Fatalf("SubmitStack = (status=%q, results=%+v), want partial with 4 results", res.Status, res.Results)
	}
	if res.Results[0].Status != "pending_publish" {
		t.Fatalf("c0 status = %q, want pending_publish", res.Results[0].Status)
	}
	if res.Results[1].Status != "blocked" {
		t.Fatalf("c1 status = %q, want blocked", res.Results[1].Status)
	}
	if res.Results[2].Status != "blocked" || res.Results[2].BlockedReason != "BlockedOnBaseChangeset" {
		t.Fatalf("c2 result = %+v, want blocked/BlockedOnBaseChangeset", res.Results[2])
	}
	if res.Results[3].Status != "blocked" || res.Results[3].BlockedReason != "BlockedOnBaseChangeset" {
		t.Fatalf("c3 result = %+v, want blocked/BlockedOnBaseChangeset", res.Results[3])
	}
	// Only c1 should have been attempted (1 conflict patchset); c2 and c3 must not be restacked.
	if got := counter.addPatchsetCalls.Load(); got != 1 {
		t.Fatalf("AddPatchset calls = %d, want 1 (only conflicted c1)", got)
	}
	gotC2, _ := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: c2.Id})
	gotC3, _ := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: c3.Id})
	if gotC2.CurrentPatchsetId != ps2.Id || gotC3.CurrentPatchsetId != ps3.Id {
		t.Fatalf("descendants c2/c3 were unexpectedly restacked: (%q vs %q, %q vs %q)", gotC2.CurrentPatchsetId, ps2.Id, gotC3.CurrentPatchsetId, ps3.Id)
	}
}
