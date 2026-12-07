package vfs_test

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/memory"
)

func TestSnapshotFSPassesStandardFSTest(t *testing.T) {
	ctx := context.Background()
	fsys, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "seed files and empty dir",
		Edits: []vfs.Edit{
			{Path: "/svc/api/main.go", Content: []byte("package main\n")},
			{Path: "/svc/api/README.md", Content: []byte("# API\n")},
			{Path: "/docs/guide.md", Content: []byte("# Guide\n")},
			{Path: "/empty/sub", Mkdir: true},
		},
	}); err != nil {
		t.Fatal(err)
	}

	snap, err := fsys.Snapshot(ctx, vfs.DefaultRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(snap, "svc/api/main.go", "svc/api/README.md", "docs/guide.md", "empty/sub"); err != nil {
		t.Fatalf("fstest.TestFS(SnapshotFS): %v", err)
	}

	view, err := fsys.View("/svc/api")
	if err != nil {
		t.Fatal(err)
	}
	viewSnap, err := view.Snapshot(ctx, vfs.DefaultRef)
	if err != nil {
		t.Fatal(err)
	}
	if err := fstest.TestFS(viewSnap, "svc/api/main.go", "svc/api/README.md"); err != nil {
		t.Fatalf("fstest.TestFS(View.Snapshot): %v", err)
	}
	if _, err := viewSnap.ReadFile("docs/guide.md"); err == nil {
		t.Fatal("expected View.Snapshot to hide out-of-scope file docs/guide.md")
	}
}

func TestTxStoreAtomicRollbackAndHooks(t *testing.T) {
	ctx := context.Background()
	fsys, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := fsys.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "seed",
		Edits: []vfs.Edit{
			{Path: "/app/a.txt", Content: []byte("hello\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	hookErr := errors.New("secondary index failure")
	_, err = fsys.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: seed.Commit.ID,
		Author:       "bob",
		Message:      "should roll back",
		Edits: []vfs.Edit{
			{Path: "/app/b.txt", Content: []byte("world\n")},
			{Path: "/app/sub", Mkdir: true},
		},
		OnCommitTx: func(_ context.Context, _ vfs.MetaTx, _ vfs.Commit, _ []vfs.FileChange) error {
			return hookErr
		},
	})
	if !errors.Is(err, hookErr) {
		t.Fatalf("Commit error = %v, want %v", err, hookErr)
	}

	ref, err := fsys.GetRef(ctx, vfs.DefaultRef)
	if err != nil {
		t.Fatal(err)
	}
	if ref.CommitID != seed.Commit.ID {
		t.Fatalf("ref advanced despite OnCommitTx rollback: got %s, want %s", ref.CommitID, seed.Commit.ID)
	}
	if _, _, err := fsys.ReadFile(ctx, vfs.DefaultRef, "/app/b.txt"); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("expected /app/b.txt to be absent after rollback, err=%v", err)
	}

	// Mkdir under an existing file must fail with ErrNotDirectory.
	if _, err := fsys.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: seed.Commit.ID,
		Author:       "bob",
		Message:      "bad mkdir",
		Edits:        []vfs.Edit{{Path: "/app/a.txt/child", Mkdir: true}},
	}); !errors.Is(err, vfs.ErrNotDirectory) {
		t.Fatalf("mkdir under file err = %v, want ErrNotDirectory", err)
	}
}

func TestMergeFileHooksAndReadSubtreeWalkTree(t *testing.T) {
	ctx := context.Background()
	out, err := vfs.MergeFile(ctx, vfs.FileMergeInput{
		Path:   "/app/a.txt",
		Base:   []byte("a\n"),
		Ours:   []byte("b\n"),
		Theirs: []byte("c\n"),
	}, vfs.MergeOptions{
		Hooks: vfs.MergeHooks{
			ResolveConflict: func(_ string, _, ours, theirs []byte, _ []diffutil.ConflictHunk) (vfs.FileMergeOutcome, bool) {
				return vfs.FileMergeOutcome{
					Merged: append(append([]byte(nil), ours...), theirs...),
					Clean:  true,
				}, true
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Clean || string(out.Merged) != "b\nc\n" {
		t.Fatalf("MergeFile hook outcome = %+v, want clean \"b\\nc\\n\"", out)
	}

	fsys, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fsys.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "seed tree",
		Edits: []vfs.Edit{
			{Path: "/a/1.txt", Content: []byte("1")},
			{Path: "/a/2.txt", Content: []byte("2")},
			{Path: "/b/3.txt", Content: []byte("3")},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var walked []string
	if err := fsys.WalkTree(ctx, vfs.DefaultRef, "/", "/a/1.txt", func(e treestore.TreeEntry) (bool, error) {
		walked = append(walked, e.Path)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(walked) != 3 || walked[0] != "/a/2.txt" || walked[1] != "/b" || walked[2] != "/b/3.txt" {
		t.Fatalf("WalkTree after /a/1.txt = %v", walked)
	}

	sub, err := fsys.ReadSubtree(ctx, vfs.DefaultRef, "/", vfs.SubtreeOptions{
		MaxDepth: 1,
		PathFilter: func(p string) bool {
			return p == "/a" || p == "/a/1.txt" || p == "/a/2.txt"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sub.Nodes) != 2 {
		t.Fatalf("ReadSubtree filtered nodes = %d, want 2 (%+v)", len(sub.Nodes), sub.Nodes)
	}
}
