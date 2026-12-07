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

	if !errors.Is(mapVFSError(vfs.ErrConflict, ""), ErrConflict) {
		t.Fatal("mapVFSError(vfs.ErrConflict) did not map to ErrConflict")
	}
	if !errors.Is(mapVFSError(vfs.ErrNotDirectory, "/acme/a"), ErrInvalid) {
		t.Fatal("mapVFSError(vfs.ErrNotDirectory) did not map to ErrInvalid")
	}
}
