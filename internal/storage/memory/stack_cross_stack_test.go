package memory

import (
	"context"
	"errors"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestReparentStackEntryCrossStackAndPartialSource(t *testing.T) {
	ctx := context.Background()
	stores := New()
	aliceID, err := stores.Auth.EnsureExternalSubject(ctx, storage.ProviderService, "svc-alice-xstack", "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := stores.Auth.SetVerifiedEmails(ctx, aliceID, storage.ProviderService, []string{"alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Auth.ChooseUsername(ctx, aliceID, "alice"); err != nil {
		t.Fatal(err)
	}
	slice := &corev1.SliceRef{Account: "alice", Slice: "app"}
	if _, err := stores.Slices.Create(ctx, aliceID, slice, []string{"/alice/app"}, "private", 0); err != nil {
		t.Fatal(err)
	}
	ref, err := stores.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}

	makeCS := func(stackID, parentID, parentPS, title, path string) (*corev1.Changeset, *corev1.Patchset) {
		t.Helper()
		cs, err := stores.Changesets.Create(ctx, aliceID, &corev1.CreateChangesetRequest{
			AuthoringSlice:    slice,
			TargetRef:         storage.DefaultTargetRef,
			BaseCommitId:      ref.CommitId,
			Title:             title,
			StackId:           stackID,
			ParentChangesetId: parentID,
			ParentPatchsetId:  parentPS,
		})
		if err != nil {
			t.Fatal(err)
		}
		data := []byte(title + "\n")
		blobID := "blob_" + title
		hash := "sha256:" + title
		if err := stores.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), "blobs/"+title); err != nil {
			t.Fatal(err)
		}
		psReq := &corev1.Patchset{
			Author:       aliceID,
			BaseCommitId: ref.CommitId,
			ChangedPaths: []string{path},
			FileEdits:    []*corev1.FileEdit{{Op: "upsert", Path: path, BlobId: blobID, ContentHash: hash, Mode: 0o100644}},
		}
		if parentPS != "" {
			psReq.BaseKind = "patchset"
			psReq.BasePatchsetId = parentPS
		}
		ps, err := stores.Changesets.AddPatchset(ctx, cs.Id, "", psReq)
		if err != nil {
			t.Fatal(err)
		}
		return cs, ps
	}

	// Source stack: s1 -> s2 -> s3. Move subtree s2 -> s3 onto target stack t1.
	srcStack, err := stores.Changesets.CreateStack(ctx, aliceID, &corev1.CreateStackRequest{
		AuthoringSlice: slice, TargetRef: storage.DefaultTargetRef, BaseCommitId: ref.CommitId, Title: "src",
	})
	if err != nil {
		t.Fatal(err)
	}
	s1, ps1 := makeCS(srcStack.Id, "", "", "s1", "/alice/app/s1.txt")
	s2, ps2 := makeCS(srcStack.Id, s1.Id, ps1.Id, "s2", "/alice/app/s2.txt")
	s3, _ := makeCS(srcStack.Id, s2.Id, ps2.Id, "s3", "/alice/app/s3.txt")

	dstStack, err := stores.Changesets.CreateStack(ctx, aliceID, &corev1.CreateStackRequest{
		AuthoringSlice: slice, TargetRef: storage.DefaultTargetRef, BaseCommitId: ref.CommitId, Title: "dst",
	})
	if err != nil {
		t.Fatal(err)
	}
	t1, pt1 := makeCS(dstStack.Id, "", "", "t1", "/alice/app/t1.txt")

	gotDst, err := stores.Changesets.ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{
		StackId:              srcStack.Id,
		ChangesetId:          s2.Id,
		NewParentChangesetId: t1.Id,
		NewParentPatchsetId:  pt1.Id,
	})
	if err != nil {
		t.Fatalf("cross-stack reparent subtree: %v", err)
	}
	if gotDst.Id != dstStack.Id || len(gotDst.Entries) != 3 {
		t.Fatalf("dest stack = (id=%q, entries=%d), want (%q, 3)", gotDst.Id, len(gotDst.Entries), dstStack.Id)
	}
	if gotDst.Entries[0].ChangesetId != t1.Id || gotDst.Entries[1].ChangesetId != s2.Id || gotDst.Entries[2].ChangesetId != s3.Id {
		t.Fatalf("dest order = %+v", gotDst.Entries)
	}
	if gotDst.Entries[1].Depth != 1 || gotDst.Entries[2].Depth != 2 {
		t.Fatalf("dest depths = (%d, %d), want (1, 2)", gotDst.Entries[1].Depth, gotDst.Entries[2].Depth)
	}

	// Source stack still has s1, so it must stay open with root/active = s1.
	gotSrc, err := stores.Changesets.GetStack(ctx, srcStack.Id)
	if err != nil {
		t.Fatal(err)
	}
	if gotSrc.Status != "open" || len(gotSrc.Entries) != 1 || gotSrc.RootEntryId != s1.Id || gotSrc.ActiveEntryId != s1.Id {
		t.Fatalf("source stack after partial move = %+v", gotSrc)
	}

	// Now move the last remaining entry s1 onto t1 as sibling order 1 -> srcStack closes.
	gotDst, err = stores.Changesets.ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{
		StackId:              srcStack.Id,
		ChangesetId:          s1.Id,
		NewParentChangesetId: t1.Id,
		NewParentPatchsetId:  pt1.Id,
		SiblingOrder:         1,
	})
	if err != nil {
		t.Fatalf("cross-stack reparent last entry: %v", err)
	}
	if len(gotDst.Entries) != 4 || gotDst.Entries[1].ChangesetId != s1.Id || gotDst.Entries[1].SiblingOrder != 1 {
		t.Fatalf("dest stack after moving s1 with order 1 = %+v", gotDst.Entries)
	}
	gotSrc, err = stores.Changesets.GetStack(ctx, srcStack.Id)
	if err != nil {
		t.Fatal(err)
	}
	if gotSrc.Status != "closed" || len(gotSrc.Entries) != 0 {
		t.Fatalf("source stack after moving all entries = (status=%q, entries=%d), want (closed, 0)", gotSrc.Status, len(gotSrc.Entries))
	}

	// Reparenting onto a closed stack must fail with ErrConflict.
	closedStack, err := stores.Changesets.CreateStack(ctx, aliceID, &corev1.CreateStackRequest{
		AuthoringSlice: slice, TargetRef: storage.DefaultTargetRef, BaseCommitId: ref.CommitId, Title: "closed",
	})
	if err != nil {
		t.Fatal(err)
	}
	c1, pc1 := makeCS(closedStack.Id, "", "", "c1", "/alice/app/c1.txt")
	if err := stores.Changesets.SetStackStatus(ctx, closedStack.Id, "closed"); err != nil {
		t.Fatal(err)
	}
	if _, err := stores.Changesets.ReparentStackEntry(ctx, &corev1.ReparentStackEntryRequest{
		StackId:              dstStack.Id,
		ChangesetId:          s1.Id,
		NewParentChangesetId: c1.Id,
		NewParentPatchsetId:  pc1.Id,
	}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("reparent onto closed stack err = %v, want ErrConflict", err)
	}
}
