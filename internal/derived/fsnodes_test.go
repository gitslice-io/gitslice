package derived

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func buildRichCommitHistory(ctx context.Context, repo *testRepo) []*corev1.Commit {
	// C1: initial multi-level tree with multiple modules and an empty dir.
	c1 := repo.commit(ctx, "",
		upsertFile("/acme/alpha/main.go", "package alpha\n", 0o100644),
		upsertFile("/acme/alpha/sub/util.go", "package sub\nfunc U(){}\n", 0o100644),
		upsertFile("/acme/beta/run.sh", "#!/bin/sh\necho hi\n", 0o100755),
		upsertFile("/acme/beta/nested/deep/data.bin", "0123456789", 0o100644),
		mkdirEdit("/acme/empty_dir"),
	)
	// C2: edit file content & size inside /acme/alpha/sub (beta & empty_dir untouched).
	c2 := repo.commit(ctx, c1.Id,
		upsertFile("/acme/alpha/sub/util.go", "package sub\nfunc U() int { return 42 }\n", 0o100644),
	)
	// C3: add files, nested dirs, and another empty dir.
	c3 := repo.commit(ctx, c2.Id,
		upsertFile("/acme/alpha/extra.go", "package alpha\nconst X = 1\n", 0o100644),
		upsertFile("/acme/gamma/new/file.txt", "brand new content", 0o100644),
		mkdirEdit("/acme/gamma/empty_sub"),
	)
	// C4: rename/move file across directories (delete old + upsert new) + mode change.
	c4 := repo.commit(ctx, c3.Id,
		deleteEdit("/acme/alpha/extra.go"),
		upsertFile("/acme/beta/extra_moved.go", "package alpha\nconst X = 1\n", 0o100644),
		upsertFile("/acme/beta/run.sh", "#!/bin/sh\necho hi\n", 0o100644),
	)
	// C5: delete files and delete empty directory.
	c5 := repo.commit(ctx, c4.Id,
		deleteEdit("/acme/empty_dir"),
		deleteEdit("/acme/beta/nested/deep/data.bin"),
	)
	// C6: file <-> directory kind swaps.
	c6 := repo.commit(ctx, c5.Id,
		deleteEdit("/acme/alpha/main.go"),
		upsertFile("/acme/alpha/main.go/inner.txt", "was file now dir", 0o100644),
		deleteEdit("/acme/gamma/empty_sub"),
		upsertFile("/acme/gamma/empty_sub", "was dir now file", 0o100644),
	)
	// C7: metadata-only commit reusing identical root tree as C6.
	c7 := repo.recordCommit([]string{c6.Id}, c6.RootTreeId, "metadata-only commit")

	return []*corev1.Commit{c1, c2, c3, c4, c5, c6, c7}
}

func TestFsnodesIncrementalMatchesFullEquivalence(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	commits := buildRichCommitHistory(ctx, repo)

	incMgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	for idx, c := range commits {
		// Derive incrementally on incMgr (reusing prior commits' subtrees).
		incVal, err := incMgr.DeriveOrGet(ctx, c.Id, FsnodesName)
		if err != nil {
			t.Fatalf("incremental commit %d: %v", idx+1, err)
		}
		incFC := incVal.(*FsnodeCommit)

		// Derive from scratch on an isolated Manager with ONLY tree objects (zero derived objects).
		freshObjs := repo.objects.cloneTreesOnly()
		fullMgr, err := NewDefaultManager(Config{Objects: freshObjs, Commits: repo.commits})
		if err != nil {
			t.Fatal(err)
		}
		fullVal, err := fullMgr.DeriveOrGet(ctx, c.Id, FsnodesName)
		if err != nil {
			t.Fatalf("full commit %d: %v", idx+1, err)
		}
		fullFC := fullVal.(*FsnodeCommit)

		if *incFC != *fullFC {
			t.Fatalf("commit %d FsnodeCommit mismatch:\n inc=%+v\nfull=%+v", idx+1, *incFC, *fullFC)
		}

		// Verify every directory in this commit matches exactly between incremental and full.
		entries, err := repo.trees.ListTree(ctx, c.RootTreeId, "/")
		if err != nil {
			t.Fatalf("ListTree commit %d: %v", idx+1, err)
		}
		dirPaths := []string{"/"}
		for _, e := range entries {
			if e.Kind == "directory" {
				dirPaths = append(dirPaths, e.Path)
			}
		}
		for _, dp := range dirPaths {
			gotInc, err := incMgr.GetFsnode(ctx, c.Id, dp)
			if err != nil {
				t.Fatalf("inc GetFsnode(c%d, %q): %v", idx+1, dp, err)
			}
			gotFull, err := fullMgr.GetFsnode(ctx, c.Id, dp)
			if err != nil {
				t.Fatalf("full GetFsnode(c%d, %q): %v", idx+1, dp, err)
			}
			if *gotInc != *gotFull {
				t.Fatalf("commit %d dir %q FsnodeSummary mismatch:\n inc=%+v\nfull=%+v", idx+1, dp, *gotInc, *gotFull)
			}
		}
	}

	// Spot-check exact counts on C1.
	c1Root, err := incMgr.GetFsnode(ctx, commits[0].Id, "/")
	if err != nil {
		t.Fatal(err)
	}
	// C1 dirs: /acme, /acme/alpha, /acme/alpha/sub, /acme/beta, /acme/beta/nested,
	// /acme/beta/nested/deep, /acme/empty_dir => 7 total dirs.
	// C1 files: 4 files.
	wantBytes := int64(len("package alpha\n") + len("package sub\nfunc U(){}\n") + len("#!/bin/sh\necho hi\n") + len("0123456789"))
	if c1Root.DirectDirs != 1 || c1Root.DirectFiles != 0 || c1Root.TotalDirs != 7 || c1Root.TotalFiles != 4 || c1Root.TotalBytes != wantBytes {
		t.Fatalf("unexpected C1 root fsnode: %+v (want TotalDirs=7 TotalFiles=4 TotalBytes=%d)", c1Root, wantBytes)
	}

	c1Empty, err := incMgr.GetFsnode(ctx, commits[0].Id, "/acme/empty_dir")
	if err != nil {
		t.Fatal(err)
	}
	if c1Empty.DirectFiles != 0 || c1Empty.DirectDirs != 0 || c1Empty.TotalFiles != 0 || c1Empty.TotalDirs != 0 || c1Empty.TotalBytes != 0 {
		t.Fatalf("unexpected C1 empty_dir fsnode: %+v", c1Empty)
	}
}

func TestFsnodesIncrementalReusesUnchangedSubtrees(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	// Build 20 sibling modules, each 3 levels deep (60+ tree nodes).
	var edits []treestore.FileEdit
	for i := 0; i < 20; i++ {
		edits = append(edits,
			upsertFile(fmt.Sprintf("/acme/mod%02d/sub/leaf/file.go", i), fmt.Sprintf("package mod%02d\n", i), 0o100644),
			upsertFile(fmt.Sprintf("/acme/mod%02d/README.md", i), "readme", 0o100644),
		)
	}
	c1 := repo.commit(ctx, "", edits...)
	// C2 edits a single leaf file in mod00 only; mod01..mod19 are untouched.
	c2 := repo.commit(ctx, c1.Id,
		upsertFile("/acme/mod00/sub/leaf/file.go", "package mod00\nconst Changed = true\n", 0o100644),
	)

	// Use an uncached treestore so every single tree node read hits repo.objects.
	mgr, err := NewDefaultManager(Config{
		Objects: repo.objects,
		Commits: repo.commits,
		Trees:   treestore.NewUncached(repo.objects),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Derive C1 (warms LRU and ObjectStore).
	if _, err := mgr.DeriveOrGet(ctx, c1.Id, FsnodesName); err != nil {
		t.Fatal(err)
	}

	// Reset object counters and derive C2 on warm LRU.
	repo.objects.resetCounts()
	statsBefore := mgr.Stats()
	if _, err := mgr.DeriveOrGet(ctx, c2.Id, FsnodesName); err != nil {
		t.Fatal(err)
	}
	statsAfter := mgr.Stats()

	// Changed directories along path "/" -> "/acme" -> "/acme/mod00" -> "/acme/mod00/sub" -> "/acme/mod00/sub/leaf" = 5 tree nodes!
	treeReads := repo.objects.getCountPrefix("trees/")
	if treeReads != 5 {
		t.Fatalf("incremental C2 read %d tree nodes (warm LRU), want 5 (O(changed dirs))", treeReads)
	}
	if derivedTrees := statsAfter.TreeDerivations - statsBefore.TreeDerivations; derivedTrees != 5 {
		t.Fatalf("incremental C2 derived %d trees, want 5", derivedTrees)
	}

	// Also verify cold LRU (simulating server restart) reuses persisted subtree
	// artifacts from ObjectStore without reading untouched tree nodes!
	coldMgr, err := NewDefaultManager(Config{
		Objects: repo.objects,
		Commits: repo.commits,
		Trees:   treestore.NewUncached(repo.objects),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Delete C2's commit & changed tree artifacts from ObjectStore so C2 must
	// re-derive incrementally using C1's persisted subtree artifacts on cold LRU.
	c2Key, _ := CommitArtifactKey(FsnodesName, FsnodesVersion, c2.Id)
	_ = repo.objects.Delete(ctx, c2Key)
	for _, dp := range []string{"/", "/acme", "/acme/mod00", "/acme/mod00/sub", "/acme/mod00/sub/leaf"} {
		e, err := repo.trees.GetEntry(ctx, c2.RootTreeId, dp)
		if err != nil {
			t.Fatal(err)
		}
		tk, _ := TreeArtifactKey(FsnodesName, FsnodesVersion, e.TreeID)
		_ = repo.objects.Delete(ctx, tk)
	}

	repo.objects.resetCounts()
	if _, err := coldMgr.DeriveOrGet(ctx, c2.Id, FsnodesName); err != nil {
		t.Fatal(err)
	}
	coldTreeReads := repo.objects.getCountPrefix("trees/")
	if coldTreeReads != 5 {
		t.Fatalf("incremental C2 read %d tree nodes (cold LRU, warm ObjectStore), want 5", coldTreeReads)
	}
	if coldMgr.Stats().TreeObjectHits < 19 {
		t.Fatalf("expected >= 19 untouched sibling subtrees loaded from ObjectStore, got %d", coldMgr.Stats().TreeObjectHits)
	}
}

func TestGetFsnodeErrorsAndCloneSafety(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := repo.commit(ctx, "", upsertFile("/acme/app/file.txt", "abc", 0o100644))

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	// Missing directory.
	if _, err := mgr.GetFsnode(ctx, c1.Id, "/acme/missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing dir err = %v, want storage.ErrNotFound", err)
	}
	// File path (not a directory).
	if _, err := mgr.GetFsnode(ctx, c1.Id, "/acme/app/file.txt"); !errors.Is(err, ErrNotDirectory) {
		t.Fatalf("file path err = %v, want ErrNotDirectory", err)
	}
	// Path traversal / relative path rejected.
	for _, bad := range []string{"acme/app", "/acme/../etc"} {
		if _, err := mgr.GetFsnode(ctx, c1.Id, bad); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("bad path %q err = %v, want storage.ErrInvalid", bad, err)
		}
	}

	// Mutating returned summary must not mutate cached state.
	got1, err := mgr.GetFsnode(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	got1.TotalBytes = 999999
	got1.TotalFiles = 999999

	got2, err := mgr.GetFsnode(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if got2.TotalBytes != 3 || got2.TotalFiles != 1 {
		t.Fatalf("LRU cache aliased caller mutation: got %+v", got2)
	}
}
