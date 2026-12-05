package service

import (
	"context"
	"testing"

	"gitslice.io/gitslice/internal/authctx"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCrossStackReparentMovesSubtreeAndRestacks(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	slice := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(slice, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}

	upload := func(content string) *corev1.UploadBlobResponse {
		t.Helper()
		res, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{Data: []byte(content), Slice: slice})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Stack A: a1 -> a2
	stackA, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: slice,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "stack A",
	})
	if err != nil {
		t.Fatal(err)
	}
	a1, err := handlers.Stack.AddStackEntry(ctx, &corev1.AddStackEntryRequest{StackId: stackA.Id, Title: "a1"})
	if err != nil {
		t.Fatal(err)
	}
	blobA1 := upload("a1\n")
	psA1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  a1.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/a1.txt", BlobId: blobA1.BlobId, ContentHash: blobA1.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}
	a2, err := handlers.Stack.AddStackEntry(ctx, &corev1.AddStackEntryRequest{
		StackId:           stackA.Id,
		Title:             "a2",
		ParentChangesetId: a1.Id,
		ParentPatchsetId:  psA1.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	blobA2 := upload("a2\n")
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:              a2.Id,
		BaseCommitId:             ref.CommitId,
		BaseKind:                 "patchset",
		BasePatchsetId:           psA1.Id,
		ExpectedParentPatchsetId: psA1.Id,
		FileEdits:                []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/a2.txt", BlobId: blobA2.BlobId, ContentHash: blobA2.ContentHash, Mode: 0o100644}},
	}); err != nil {
		t.Fatal(err)
	}

	// Stack B: b1
	stackB, err := handlers.Stack.CreateStack(ctx, &corev1.CreateStackRequest{
		AuthoringSlice: slice,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "stack B",
	})
	if err != nil {
		t.Fatal(err)
	}
	b1, err := handlers.Stack.AddStackEntry(ctx, &corev1.AddStackEntryRequest{StackId: stackB.Id, Title: "b1"})
	if err != nil {
		t.Fatal(err)
	}
	blobB1 := upload("b1\n")
	psB1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  b1.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/b1.txt", BlobId: blobB1.BlobId, ContentHash: blobB1.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Move a1 (and its child a2) from stackA onto b1 in stackB.
	dest, err := handlers.Stack.ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{
		StackId:              stackA.Id,
		ChangesetId:          a1.Id,
		NewParentChangesetId: b1.Id,
		NewParentPatchsetId:  psB1.Id,
	})
	if err != nil {
		t.Fatalf("cross-stack ReparentStackEntry: %v", err)
	}
	if dest.Id != stackB.Id {
		t.Fatalf("returned stack id = %q, want %q", dest.Id, stackB.Id)
	}
	if len(dest.Entries) != 3 {
		t.Fatalf("dest stack entry count = %d, want 3", len(dest.Entries))
	}
	if dest.Entries[0].ChangesetId != b1.Id || dest.Entries[1].ChangesetId != a1.Id || dest.Entries[2].ChangesetId != a2.Id {
		t.Fatalf("unexpected dest stack order: %+v", dest.Entries)
	}
	if dest.Entries[1].ParentChangesetId != b1.Id || dest.Entries[1].Depth != 1 || dest.Entries[1].State != "needs_restack" {
		t.Fatalf("unexpected moved root entry: %+v", dest.Entries[1])
	}
	if dest.Entries[2].ParentChangesetId != a1.Id || dest.Entries[2].Depth != 2 || dest.Entries[2].State != "needs_restack" {
		t.Fatalf("unexpected moved child entry: %+v", dest.Entries[2])
	}

	// Source stack is now empty and closed.
	srcAfter, err := handlers.Stack.GetStack(ctx, &corev1.GetStackRequest{StackId: stackA.Id})
	if err != nil {
		t.Fatalf("GetStack(source): %v", err)
	}
	if len(srcAfter.Entries) != 0 || srcAfter.Status != "closed" {
		t.Fatalf("source stack after moving all entries = (entries=%d, status=%q), want (0, closed)", len(srcAfter.Entries), srcAfter.Status)
	}

	// Restack in stackB rebases a1 onto b1 and a2 onto a1.
	restacked, err := handlers.Stack.Restack(ctx, &corev1.RestackRequest{
		StackId:          stackB.Id,
		StartChangesetId: a1.Id,
	})
	if err != nil {
		t.Fatalf("Restack after cross-stack move: %v", err)
	}
	if restacked.Status != "clean" || len(restacked.Entries) != 2 {
		t.Fatalf("restack result = (status=%q, entries=%d), want (clean, 2)", restacked.Status, len(restacked.Entries))
	}
	a1After, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: a1.Id})
	if err != nil {
		t.Fatal(err)
	}
	if a1After.StackId != stackB.Id || a1After.ParentChangesetId != b1.Id || a1After.ParentPatchsetId != psB1.Id {
		t.Fatalf("a1 after restack = stack=%q parent=%q parent_ps=%q", a1After.StackId, a1After.ParentChangesetId, a1After.ParentPatchsetId)
	}
	a2After, err := handlers.Changeset.GetChangeset(ctx, &corev1.GetChangesetRequest{ChangesetId: a2.Id})
	if err != nil {
		t.Fatal(err)
	}
	if a2After.StackId != stackB.Id || a2After.ParentChangesetId != a1.Id || a2After.ParentPatchsetId != a1After.CurrentPatchsetId {
		t.Fatalf("a2 after restack = stack=%q parent=%q parent_ps=%q want %q", a2After.StackId, a2After.ParentChangesetId, a2After.ParentPatchsetId, a1After.CurrentPatchsetId)
	}
}

func TestCrossStackReparentRejectsCrossSliceAndUnauthorizedTarget(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.AddAccountRole("user_owner", "acme", "writer")
	mem.AddAccountRole("user_other", "acme", "writer")
	admin := authctx.WithSubjectID(context.Background(), "user_alice")
	owner := authctx.WithSubjectID(context.Background(), "user_owner")
	other := authctx.WithSubjectID(context.Background(), "user_other")

	slice1 := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	slice2 := &corev1.SliceRef{Account: "acme", Slice: "billing"}
	mem.PutSlice(slice1, []string{"/acme/payment"}, "private")
	mem.PutSlice(slice2, []string{"/acme/billing"}, "private")

	ref, err := handlers.Repository.GetRef(admin, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}

	makeStackWithOne := func(callCtx context.Context, sl *corev1.SliceRef, path string) (*corev1.ChangesetStack, *corev1.Changeset) {
		t.Helper()
		st, err := handlers.Stack.CreateStack(callCtx, &corev1.CreateStackRequest{
			AuthoringSlice: sl,
			TargetRef:      storage.DefaultTargetRef,
			BaseCommitId:   ref.CommitId,
			Title:          "stack",
		})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := handlers.Stack.AddStackEntry(callCtx, &corev1.AddStackEntryRequest{StackId: st.Id, Title: "entry"})
		if err != nil {
			t.Fatal(err)
		}
		blob, err := handlers.Blob.UploadBlob(callCtx, &corev1.UploadBlobRequest{Data: []byte("x\n"), Slice: sl})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := handlers.Changeset.UpdateChangeset(callCtx, &corev1.UpdateChangesetRequest{
			ChangesetId:  cs.Id,
			BaseCommitId: ref.CommitId,
			FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: path, BlobId: blob.BlobId, ContentHash: blob.ContentHash, Mode: 0o100644}},
		}); err != nil {
			t.Fatal(err)
		}
		cs, err = handlers.Changeset.GetChangeset(callCtx, &corev1.GetChangesetRequest{ChangesetId: cs.Id})
		if err != nil {
			t.Fatal(err)
		}
		return st, cs
	}

	// Cross-slice reparent must fail with InvalidArgument.
	st1, cs1 := makeStackWithOne(owner, slice1, "/acme/payment/p.txt")
	_, csOtherSlice := makeStackWithOne(owner, slice2, "/acme/billing/b.txt")
	_, err = handlers.Stack.ReparentStackEntry(owner, &corev1.ReparentStackEntryRequest{
		StackId:              st1.Id,
		ChangesetId:          cs1.Id,
		NewParentChangesetId: csOtherSlice.Id,
		NewParentPatchsetId:  csOtherSlice.CurrentPatchsetId,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("cross-slice ReparentStackEntry err = %v, want InvalidArgument", err)
	}

	// Reparenting into another user's stack without ownership must fail with PermissionDenied.
	_, otherCS := makeStackWithOne(other, slice1, "/acme/payment/o.txt")
	_, err = handlers.Stack.ReparentStackEntry(owner, &corev1.ReparentStackEntryRequest{
		StackId:              st1.Id,
		ChangesetId:          cs1.Id,
		NewParentChangesetId: otherCS.Id,
		NewParentPatchsetId:  otherCS.CurrentPatchsetId,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unauthorized cross-stack ReparentStackEntry err = %v, want PermissionDenied", err)
	}
}

func TestAddStackEntryAdoptsStandaloneDraftParentAndEnforcesOwnership(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	mem.AddAccountRole("user_owner", "acme", "writer")
	mem.AddAccountRole("user_other", "acme", "writer")
	owner := authctx.WithSubjectID(context.Background(), "user_owner")
	other := authctx.WithSubjectID(context.Background(), "user_other")

	slice := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(slice, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(owner, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}

	// Create a standalone draft owned by user_owner.
	standalone, err := handlers.Changeset.CreateChangeset(owner, &corev1.CreateChangesetRequest{
		AuthoringSlice: slice,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "standalone root",
	})
	if err != nil {
		t.Fatal(err)
	}
	blob, err := handlers.Blob.UploadBlob(owner, &corev1.UploadBlobRequest{Data: []byte("root\n"), Slice: slice})
	if err != nil {
		t.Fatal(err)
	}
	ps, err := handlers.Changeset.UpdateChangeset(owner, &corev1.UpdateChangesetRequest{
		ChangesetId:  standalone.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: "/acme/payment/root.txt", BlobId: blob.BlobId, ContentHash: blob.ContentHash, Mode: 0o100644}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-owner cannot hijack user_owner's standalone draft into their own stack.
	otherStack, err := handlers.Stack.CreateStack(other, &corev1.CreateStackRequest{
		AuthoringSlice: slice,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "other stack",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handlers.Stack.AddStackEntry(other, &corev1.AddStackEntryRequest{
		StackId:           otherStack.Id,
		Title:             "intruder child",
		ParentChangesetId: standalone.Id,
		ParentPatchsetId:  ps.Id,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("non-owner adopting standalone draft err = %v, want PermissionDenied", err)
	}

	// Owner creates an empty stack and attaches a child with ParentChangesetId = standalone.Id.
	ownerStack, err := handlers.Stack.CreateStack(owner, &corev1.CreateStackRequest{
		AuthoringSlice: slice,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          standalone.Title,
	})
	if err != nil {
		t.Fatal(err)
	}
	child, err := handlers.Stack.AddStackEntry(owner, &corev1.AddStackEntryRequest{
		StackId:           ownerStack.Id,
		Title:             "child on standalone",
		ParentChangesetId: standalone.Id,
		ParentPatchsetId:  ps.Id,
	})
	if err != nil {
		t.Fatalf("owner AddStackEntry adopting standalone draft: %v", err)
	}
	if child.StackId != ownerStack.Id || child.ParentChangesetId != standalone.Id || child.StackDepth != 1 {
		t.Fatalf("unexpected child metadata: stack=%q parent=%q depth=%d", child.StackId, child.ParentChangesetId, child.StackDepth)
	}
	gotStack, err := handlers.Stack.GetStack(owner, &corev1.GetStackRequest{StackId: ownerStack.Id})
	if err != nil {
		t.Fatal(err)
	}
	if gotStack.RootEntryId != standalone.Id || len(gotStack.Entries) != 2 {
		t.Fatalf("adopted stack = (root=%q, entries=%d), want (root=%q, entries=2)", gotStack.RootEntryId, len(gotStack.Entries), standalone.Id)
	}
	if gotStack.Entries[0].ChangesetId != standalone.Id || gotStack.Entries[1].ChangesetId != child.Id {
		t.Fatalf("unexpected stack entry order: %+v", gotStack.Entries)
	}
}
