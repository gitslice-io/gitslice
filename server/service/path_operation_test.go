package service

import (
	"context"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// newPathOperationFixture has alice writing an acme/payment slice with review
// and check requirements, and a globex/docs slice alice can't write.
func newPathOperationFixture(t *testing.T, globexVisibility string) (context.Context, *memory.Stores, *Handlers) {
	t.Helper()
	mem, handlers := newMemoryHandlers()
	mem.AddAccount("user_bob", "globex")
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "payment"}, []string{"/acme/payment"}, "private", 1)
	mem.PutSlice(&corev1.SliceRef{Account: "globex", Slice: "docs"}, []string{"/globex/docs"}, globexVisibility)
	file := func(p, hash string, mode uint32) storage.FileEntry {
		return storage.FileEntry{Path: p, BlobID: "blob_" + hash, ContentHash: "sha256:" + hash, Mode: mode, Size: 1}
	}
	mem.PutCommitWithFiles("commit_seed", []storage.FileEntry{
		file("/acme/payment/lib/a.go", "a", 0o100644),
		file("/acme/payment/lib/sub/b.sh", "b", 0o100755),
		file("/acme/payment/main.go", "m", 0o100644),
		file("/acme/payment/cfg/.gitslice/checks.yaml", "c", 0o100644),
		file("/globex/docs/guide/intro.md", "g", 0o100644),
	}, nil)
	return authctx.WithSubjectID(context.Background(), "user_alice"), mem, handlers
}

func entryAtHead(t *testing.T, ctx context.Context, handlers *Handlers, p string) *storage.TreeEntry {
	t.Helper()
	ref, err := handlers.Changeset.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := handlers.Changeset.Repository.GetEntry(ctx, ref.CommitId, p)
	if err != nil {
		return nil
	}
	return entry
}

func wantPathOpCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

var pathOpSlice = &corev1.SliceRef{Account: "acme", Slice: "payment"}

func TestCopyPathLandsAFolderWithoutTheSlicesRequirements(t *testing.T) {
	ctx, _, handlers := newPathOperationFixture(t, "private")

	res, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/lib",
		DestinationPath: "/acme/payment/vendor/lib",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.GetCommitId() == "" || res.GetChangeset().GetStatus() != "submitted" {
		t.Fatalf("response = %#v, want a published commit", res)
	}
	if got := res.GetChangeset().GetTitle(); got != "Copy //acme/payment/lib to //acme/payment/vendor/lib" {
		t.Fatalf("title = %q", got)
	}
	for _, p := range []string{"/acme/payment/lib/a.go", "/acme/payment/vendor/lib/a.go", "/acme/payment/vendor/lib/sub/b.sh"} {
		if entryAtHead(t, ctx, handlers, p) == nil {
			t.Fatalf("%s is missing after the copy", p)
		}
	}
	if got := entryAtHead(t, ctx, handlers, "/acme/payment/vendor/lib/sub/b.sh"); got.Mode != 0o100755 {
		t.Fatalf("copied mode = %o, want 100755", got.Mode)
	}
}

func TestMovePathRenamesWithinTheSlice(t *testing.T) {
	ctx, _, handlers := newPathOperationFixture(t, "private")

	if _, err := handlers.Changeset.MovePath(ctx, &corev1.MovePathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/main.go",
		DestinationPath: "/acme/payment/cmd/main.go",
	}); err != nil {
		t.Fatal(err)
	}
	if entryAtHead(t, ctx, handlers, "/acme/payment/main.go") != nil {
		t.Fatal("source still exists after the move")
	}
	if entryAtHead(t, ctx, handlers, "/acme/payment/cmd/main.go") == nil {
		t.Fatal("destination is missing after the move")
	}
}

func TestPathOperationsRefuseBadTargets(t *testing.T) {
	ctx, _, handlers := newPathOperationFixture(t, "private")
	copyTo := func(source, destination string) error {
		_, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{Slice: pathOpSlice, SourcePath: source, DestinationPath: destination})
		return err
	}
	moveTo := func(source, destination string) error {
		_, err := handlers.Changeset.MovePath(ctx, &corev1.MovePathRequest{Slice: pathOpSlice, SourcePath: source, DestinationPath: destination})
		return err
	}

	wantPathOpCode(t, copyTo("/acme/payment/lib", "/acme/payment/main.go"), codes.AlreadyExists)
	wantPathOpCode(t, copyTo("/acme/payment/missing", "/acme/payment/x"), codes.NotFound)
	wantPathOpCode(t, copyTo("/acme/payment/lib", "/acme/payment/lib/again"), codes.InvalidArgument)
	wantPathOpCode(t, copyTo("/acme/payment/lib", "/acme/other/lib"), codes.FailedPrecondition)
	wantPathOpCode(t, copyTo("/acme/payment/lib", "/acme/payment"), codes.FailedPrecondition)
	wantPathOpCode(t, moveTo("/acme/payment/lib", "/acme/payment/lib/inner"), codes.InvalidArgument)
	wantPathOpCode(t, moveTo("/acme/payment", "/acme/payment/x"), codes.FailedPrecondition)
	wantPathOpCode(t, moveTo("/globex/docs/guide", "/acme/payment/guide"), codes.FailedPrecondition)
	if entryAtHead(t, ctx, handlers, "/acme/payment/lib/again") != nil || entryAtHead(t, ctx, handlers, "/acme/payment/guide") != nil {
		t.Fatal("a refused operation changed the tree")
	}
}

func TestCopyPathReadsAnotherAccountOnlyThroughAReadableSlice(t *testing.T) {
	globex := &corev1.SliceRef{Account: "globex", Slice: "docs"}

	t.Run("public source", func(t *testing.T) {
		ctx, mem, handlers := newPathOperationFixture(t, "public")
		_, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{Slice: pathOpSlice, SourcePath: "/globex/docs/guide", DestinationPath: "/acme/payment/guide"})
		wantPathOpCode(t, err, codes.InvalidArgument) // source_slice is required

		// Cross-slice copy into a protected target slice is refused (must use a changeset).
		_, err = handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{Slice: pathOpSlice, SourceSlice: globex, SourcePath: "/globex/docs/guide", DestinationPath: "/acme/payment/guide"})
		wantPathOpCode(t, err, codes.FailedPrecondition)

		// Into an unprotected target slice, cross-slice copy from a readable source lands cleanly.
		mem.PutSliceWithSubmitSettings(pathOpSlice, []string{"/acme/payment"}, "private", 0)
		if _, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{Slice: pathOpSlice, SourceSlice: globex, SourcePath: "/globex/docs/guide", DestinationPath: "/acme/payment/guide"}); err != nil {
			t.Fatal(err)
		}
		if entryAtHead(t, ctx, handlers, "/acme/payment/guide/intro.md") == nil {
			t.Fatal("cross-account copy is missing")
		}
		if entryAtHead(t, ctx, handlers, "/globex/docs/guide/intro.md") == nil {
			t.Fatal("cross-account copy removed the source")
		}
	})

	t.Run("private source", func(t *testing.T) {
		ctx, _, handlers := newPathOperationFixture(t, "private")
		_, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{Slice: pathOpSlice, SourceSlice: globex, SourcePath: "/globex/docs/guide", DestinationPath: "/acme/payment/guide"})
		if code := status.Code(err); code != codes.PermissionDenied && code != codes.NotFound {
			t.Fatalf("error = %v, want PermissionDenied or NotFound", err)
		}
	})

	t.Run("destination outside writable slice", func(t *testing.T) {
		ctx, _, handlers := newPathOperationFixture(t, "public")
		_, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{Slice: globex, SourcePath: "/globex/docs/guide", DestinationPath: "/globex/docs/guide2"})
		if code := status.Code(err); code != codes.PermissionDenied && code != codes.NotFound {
			t.Fatalf("error = %v, want PermissionDenied or NotFound", err)
		}
	})
}

func TestUpdateChangesetRefusesACopyFromOutsideTheSlice(t *testing.T) {
	ctx, mem, handlers := newPathOperationFixture(t, "public")
	mem.PutSliceWithSubmitSettings(pathOpSlice, []string{"/acme/payment"}, "private", 1)
	ref, err := handlers.Changeset.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{AuthoringSlice: pathOpSlice, BaseCommitId: ref.CommitId, Title: "copy"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "copy", OldPath: "/globex/docs/guide", Path: "/acme/payment/guide"}},
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)

	// Inside the slice, a copy edit goes through the normal review path.
	patchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    []*corev1.FileEdit{{Op: "copy", OldPath: "/acme/payment/lib", Path: "/acme/payment/lib2"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := patchset.GetChangedPaths(); len(got) != 1 || got[0] != "/acme/payment/lib2" {
		t.Fatalf("changed paths = %v, want only the destination", got)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: cs.Id, ExpectedCurrentPatchsetId: patchset.Id}); err == nil {
		t.Fatal("a reviewed copy submitted without the slice's required approval")
	}
}

func TestPathOperationsRefuseCrossSliceProtectedBypassAndGitslicePaths(t *testing.T) {
	ctx, mem, handlers := newPathOperationFixture(t, "public")
	globex := &corev1.SliceRef{Account: "globex", Slice: "docs"}

	// Direct .gitslice source, destination, or nested .gitslice folder must ALWAYS fail, even on an unprotected slice.
	mem.PutSliceWithSubmitSettings(pathOpSlice, []string{"/acme/payment"}, "private", 0)
	_, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/main.go",
		DestinationPath: "/acme/payment/.gitslice/checks.yaml",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)

	_, err = handlers.Changeset.MovePath(ctx, &corev1.MovePathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/cfg/.gitslice/checks.yaml",
		DestinationPath: "/acme/payment/moved-checks.yaml",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)

	_, err = handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/cfg",
		DestinationPath: "/acme/payment/cfg-copy",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)

	// Cross-slice CopyPath into a slice with required approvals or required checks is rejected.
	mem.PutSliceWithSubmitSettings(pathOpSlice, []string{"/acme/payment"}, "private", 1)
	_, err = handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           pathOpSlice,
		SourceSlice:     globex,
		SourcePath:      "/globex/docs/guide",
		DestinationPath: "/acme/payment/guide-approvals",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)

	mem.PutSliceWithSubmitSettings(pathOpSlice, []string{"/acme/payment"}, "private", 0)
	headRef, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatal(err)
	}
	putV2CheckConfig(t, mem, headRef.GetCommitId(), "/acme/.gitslice/config.yaml", "version: 2\nchecks:\n  unit:\n    required: true\n    runs_on: pool\n    container:\n      image: alpine\n    run: echo unit\n")
	_, err = handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           pathOpSlice,
		SourceSlice:     globex,
		SourcePath:      "/globex/docs/guide",
		DestinationPath: "/acme/payment/guide-checks",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)

	// Re-seed clean commit without root required check for remaining sub-slice test.
	ctx, mem, handlers = newPathOperationFixture(t, "public")

	// Parent-slice CopyPath/MovePath from outside a protected sub-slice into that sub-slice is also rejected.
	mem.PutSliceWithSubmitSettings(pathOpSlice, []string{"/acme/payment"}, "private", 0)
	mem.PutSliceWithSubmitSettings(&corev1.SliceRef{Account: "acme", Slice: "subreq"}, []string{"/acme/payment/lib"}, "private", 1)
	_, err = handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/main.go",
		DestinationPath: "/acme/payment/lib/injected.go",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)
	_, err = handlers.Changeset.MovePath(ctx, &corev1.MovePathRequest{
		Slice:           pathOpSlice,
		SourcePath:      "/acme/payment/main.go",
		DestinationPath: "/acme/payment/lib/moved.go",
	})
	wantPathOpCode(t, err, codes.FailedPrecondition)
}

func TestPathOperationBlocksRequiredHumanApprovalsBypass(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	srcSlice := &corev1.SliceRef{Account: "acme", Slice: "outside-human"}
	mem.PutSliceWithHumanApprovals(srcSlice, []string{"/acme/outside-human"}, "private", 0, 0)
	parentSlice := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSliceWithHumanApprovals(parentSlice, []string{"/acme/payment"}, "private", 0, 0)

	seedFile := func(slice *corev1.SliceRef, filePath, content string) {
		t.Helper()
		ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
		if err != nil {
			t.Fatal(err)
		}
		upload, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Data:  []byte(content),
			Slice: slice,
		})
		if err != nil {
			t.Fatal(err)
		}
		cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
			AuthoringSlice: slice,
			TargetRef:      storage.DefaultTargetRef,
			BaseCommitId:   ref.CommitId,
			Title:          "seed " + filePath,
		})
		if err != nil {
			t.Fatal(err)
		}
		ps, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
			ChangesetId:  cs.Id,
			BaseCommitId: ref.CommitId,
			FileEdits: []*corev1.FileEdit{{
				Op:          "add",
				Path:        filePath,
				BlobId:      upload.BlobId,
				ContentHash: upload.ContentHash,
				Mode:        0o100644,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{
			ChangesetId:               cs.Id,
			ExpectedCurrentPatchsetId: ps.Id,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
			t.Fatal(err)
		}
	}

	seedFile(srcSlice, "/acme/outside-human/src.txt", "from outside\n")
	seedFile(parentSlice, "/acme/payment/outside.txt", "parent file\n")

	// Cross-slice CopyPath into a slice requiring human approvals is rejected.
	humanDst := &corev1.SliceRef{Account: "acme", Slice: "human-dst"}
	mem.PutSliceWithHumanApprovals(humanDst, []string{"/acme/human-dst"}, "private", 0, 1)
	if _, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           humanDst,
		SourceSlice:     srcSlice,
		SourcePath:      "/acme/outside-human/src.txt",
		DestinationPath: "/acme/human-dst/src.txt",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("cross-slice CopyPath into required_human_approvals>0 slice code = %v, want FailedPrecondition (err=%v)", status.Code(err), err)
	}

	// Parent-slice CopyPath/MovePath from outside a protected human-gated sub-slice into it is also rejected.
	mem.PutSliceWithHumanApprovals(&corev1.SliceRef{Account: "acme", Slice: "human-sub"}, []string{"/acme/payment/humanlib"}, "private", 0, 1)
	if _, err := handlers.Changeset.CopyPath(ctx, &corev1.CopyPathRequest{
		Slice:           parentSlice,
		SourcePath:      "/acme/payment/outside.txt",
		DestinationPath: "/acme/payment/humanlib/copied.txt",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("parent CopyPath into required_human_approvals>0 sub-slice code = %v, want FailedPrecondition (err=%v)", status.Code(err), err)
	}
	if _, err := handlers.Changeset.MovePath(ctx, &corev1.MovePathRequest{
		Slice:           parentSlice,
		SourcePath:      "/acme/payment/outside.txt",
		DestinationPath: "/acme/payment/humanlib/moved.txt",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("parent MovePath into required_human_approvals>0 sub-slice code = %v, want FailedPrecondition (err=%v)", status.Code(err), err)
	}
}
