package postgres

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/vfs"
	vfsmem "gitslice.io/gitslice/vfs/memory"
)

func TestRepositoryStoreVFSTreeReadsAndErrorMapping(t *testing.T) {
	ctx := context.Background()
	objs := vfsmem.NewObjectStore()
	trees := treestore.New(objs)
	if err := trees.EnsureEmptyRoot(ctx); err != nil {
		t.Fatal(err)
	}

	data := []byte("package app\n")
	hash := objectid.RawContentHash(data)
	blobID := objectid.BlobID(data)
	if err := objs.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}

	rootID, err := trees.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
		{
			Op:   "upsert",
			Path: "/acme/app/main.go",
			File: &treestore.FileEntry{
				Path:        "/acme/app/main.go",
				BlobID:      blobID,
				ContentHash: hash,
				Mode:        0o100644,
				Size:        int64(len(data)),
			},
		},
		{
			Op:   "mkdir",
			Path: "/acme/empty",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	repo := &RepositoryStore{}
	repo.setTreeStore(trees)
	if repo.VFS() == nil {
		t.Fatal("expected RepositoryStore.VFS() to be initialized by setTreeStore")
	}

	file, err := repo.GetFileAtTree(ctx, rootID, "/acme/app/main.go")
	if err != nil {
		t.Fatalf("GetFileAtTree: %v", err)
	}
	if file.ContentHash != hash || file.BlobID != blobID {
		t.Fatalf("GetFileAtTree = %+v, want hash=%s blob=%s", file, hash, blobID)
	}

	if _, err := repo.GetFileAtTree(ctx, rootID, "/acme/app/missing.go"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetFileAtTree(missing) err = %v, want ErrNotFound", err)
	}

	sub, err := repo.ReadSubtreeAtTree(ctx, rootID, "/acme", storage.SubtreeOptions{MaxDepth: 2})
	if err != nil {
		t.Fatalf("ReadSubtreeAtTree: %v", err)
	}
	if len(sub.Nodes) < 2 {
		t.Fatalf("ReadSubtreeAtTree nodes = %d, want >= 2", len(sub.Nodes))
	}

	if _, err := repo.ReadSubtreeAtTree(ctx, rootID, "/acme/app/main.go", storage.SubtreeOptions{}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("ReadSubtreeAtTree(file) err = %v, want storage.ErrInvalid", err)
	}

	var walked []string
	if err := repo.WalkTreeAtTree(ctx, rootID, "/acme", "/acme/app", func(e TreeEntry) (bool, error) {
		walked = append(walked, e.Path)
		return true, nil
	}); err != nil {
		t.Fatalf("WalkTreeAtTree: %v", err)
	}
	if len(walked) != 2 || walked[0] != "/acme/app/main.go" || walked[1] != "/acme/empty" {
		t.Fatalf("WalkTreeAtTree = %v", walked)
	}

	dirEntries, err := repo.ListDirectoryAtTree(ctx, rootID, "/acme")
	if err != nil {
		t.Fatalf("ListDirectoryAtTree: %v", err)
	}
	if len(dirEntries) != 2 {
		t.Fatalf("ListDirectoryAtTree(/acme) = %d entries, want 2", len(dirEntries))
	}

	treeEntries, err := repo.ListTreeAtTree(ctx, rootID, "/acme/app")
	if err != nil {
		t.Fatalf("ListTreeAtTree: %v", err)
	}
	if len(treeEntries) != 1 || treeEntries[0].Path != "/acme/app/main.go" {
		t.Fatalf("ListTreeAtTree(/acme/app) = %+v", treeEntries)
	}

	dataV2 := []byte("package app\n// v2\n")
	hashV2 := objectid.RawContentHash(dataV2)
	blobV2 := objectid.BlobID(dataV2)
	if err := objs.Put(ctx, objectstore.BlobKey(hashV2), bytes.NewReader(dataV2)); err != nil {
		t.Fatal(err)
	}
	rootID2, err := trees.ApplyEdits(ctx, rootID, []treestore.FileEdit{
		{
			Op:   "upsert",
			Path: "/acme/app/main.go",
			File: &treestore.FileEntry{
				Path:        "/acme/app/main.go",
				BlobID:      blobV2,
				ContentHash: hashV2,
				Mode:        0o100644,
				Size:        int64(len(dataV2)),
			},
		},
		{
			Op:   "upsert",
			Path: "/acme/app/extra.go",
			File: &treestore.FileEntry{
				Path:        "/acme/app/extra.go",
				BlobID:      blobV2,
				ContentHash: hashV2,
				Mode:        0o100644,
				Size:        int64(len(dataV2)),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	changed, removed, err := repo.DiffTreeAtTree(ctx, rootID, rootID2, "/acme/app")
	if err != nil {
		t.Fatalf("DiffTreeAtTree: %v", err)
	}
	if len(changed) != 2 || len(removed) != 0 {
		t.Fatalf("DiffTreeAtTree(rootID->rootID2) changed=%d removed=%v, want 2 changed / 0 removed", len(changed), removed)
	}
	changedRev, removedRev, err := repo.DiffTreeAtTree(ctx, rootID2, rootID, "/acme/app")
	if err != nil {
		t.Fatalf("DiffTreeAtTree reverse: %v", err)
	}
	if len(changedRev) != 1 || changedRev[0].Path != "/acme/app/main.go" || len(removedRev) != 1 || removedRev[0] != "/acme/app/extra.go" {
		t.Fatalf("DiffTreeAtTree(rootID2->rootID) changed=%+v removed=%v", changedRev, removedRev)
	}

	// Empty directory add/delete and whole directory removal must preserve
	// directory entries and topmost removed directory paths (for checkoutDelta).
	rootID3, err := trees.ApplyEdits(ctx, rootID2, []treestore.FileEdit{
		{Op: "mkdir", Path: "/acme/newempty"},
		{Op: "delete", Path: "/acme/empty"},
		{Op: "delete", Path: "/acme/app"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dirChanged, dirRemoved, err := repo.DiffTreeAtTree(ctx, rootID2, rootID3, "/acme")
	if err != nil {
		t.Fatalf("DiffTreeAtTree dir ops: %v", err)
	}
	if len(dirChanged) != 1 || dirChanged[0].Path != "/acme/newempty" || dirChanged[0].Kind != "directory" {
		t.Fatalf("DiffTreeAtTree(rootID2->rootID3) changed=%+v, want [/acme/newempty directory]", dirChanged)
	}
	if len(dirRemoved) != 2 || dirRemoved[0] != "/acme/app" || dirRemoved[1] != "/acme/empty" {
		t.Fatalf("DiffTreeAtTree(rootID2->rootID3) removed=%v, want [/acme/app /acme/empty]", dirRemoved)
	}

	if !errors.Is(mapVFSError(vfs.ErrConflict, ""), ErrConflict) {
		t.Fatal("mapVFSError(vfs.ErrConflict) did not map to ErrConflict")
	}
	if !errors.Is(mapVFSError(vfs.ErrNotDirectory, "/acme/a"), ErrInvalid) {
		t.Fatal("mapVFSError(vfs.ErrNotDirectory) did not map to ErrInvalid")
	}
}
