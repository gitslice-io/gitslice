package derived

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/treestore"
)

func TestSkeletonIncrementalMatchesFullEquivalence(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	commits := buildRichCommitHistory(ctx, repo)

	incMgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}

	for idx, c := range commits {
		incVal, err := incMgr.DeriveOrGet(ctx, c.Id, SkeletonManifestsName)
		if err != nil {
			t.Fatalf("incremental skeleton commit %d: %v", idx+1, err)
		}
		incSC := incVal.(*SkeletonCommit)

		freshObjs := repo.objects.cloneTreesOnly()
		fullMgr, err := NewDefaultManager(Config{Objects: freshObjs, Commits: repo.commits})
		if err != nil {
			t.Fatal(err)
		}
		fullVal, err := fullMgr.DeriveOrGet(ctx, c.Id, SkeletonManifestsName)
		if err != nil {
			t.Fatalf("full skeleton commit %d: %v", idx+1, err)
		}
		fullSC := fullVal.(*SkeletonCommit)

		if !reflect.DeepEqual(incSC, fullSC) {
			t.Fatalf("commit %d SkeletonCommit mismatch:\n inc=%+v\nfull=%+v", idx+1, incSC, fullSC)
		}

		entries, err := repo.trees.ListTree(ctx, c.RootTreeId, "/")
		if err != nil {
			t.Fatal(err)
		}
		dirPaths := []string{"/"}
		for _, e := range entries {
			if e.Kind == "directory" {
				dirPaths = append(dirPaths, e.Path)
			}
		}
		for _, dp := range dirPaths {
			gotInc, err := incMgr.GetSkeletonManifest(ctx, c.Id, dp)
			if err != nil {
				t.Fatalf("inc GetSkeletonManifest(c%d, %q): %v", idx+1, dp, err)
			}
			gotFull, err := fullMgr.GetSkeletonManifest(ctx, c.Id, dp)
			if err != nil {
				t.Fatalf("full GetSkeletonManifest(c%d, %q): %v", idx+1, dp, err)
			}
			if !reflect.DeepEqual(gotInc, gotFull) {
				t.Fatalf("commit %d dir %q SkeletonManifest mismatch:\n inc=%+v\nfull=%+v", idx+1, dp, gotInc, gotFull)
			}
		}
	}
}

func TestSkeletonStripsMetadataAndInvarianceOnContentEdits(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	c1 := repo.commit(ctx, "",
		upsertFile("/acme/svc/a.go", "package svc\nconst V = 1\n", 0o100644),
		upsertFile("/acme/svc/sub/b.sh", "#!/bin/sh\necho one\n", 0o100644),
	)
	// Edit file contents, sizes, and executable mode without changing structure.
	c2 := repo.commit(ctx, c1.Id,
		upsertFile("/acme/svc/a.go", "package svc\nconst V = 99999999999\n", 0o100644),
		upsertFile("/acme/svc/sub/b.sh", "#!/bin/sh\necho two two two\n", 0o100755),
	)
	if c1.RootTreeId == c2.RootTreeId {
		t.Fatal("expected distinct RootTreeId after content edits")
	}

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	s1, err := mgr.GetSkeletonManifest(ctx, c1.Id, "/")
	if err != nil {
		t.Fatal(err)
	}
	s2, err := mgr.GetSkeletonManifest(ctx, c2.Id, "/")
	if err != nil {
		t.Fatal(err)
	}

	if s1.TreeID == s2.TreeID {
		t.Fatal("expected different TreeIDs")
	}
	if s1.SkeletonID != s2.SkeletonID {
		t.Fatalf("SkeletonID changed on pure content/mode edit: %s != %s", s1.SkeletonID, s2.SkeletonID)
	}

	// Verify encoded JSON contains no blob_id, content_hash, size, or mode fields.
	svcSkel, err := mgr.GetSkeletonManifest(ctx, c1.Id, "/acme/svc")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(svcSkel)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"blob_id", "content_hash", `"size"`, `"mode"`} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("SkeletonManifest JSON contains forbidden field %s: %s", forbidden, string(raw))
		}
	}

	// DiffSkeleton must return empty immediately with zero skeleton node loads.
	statsBefore := mgr.Stats()
	changes, err := mgr.DiffSkeleton(ctx, c1.RootTreeId, c2.RootTreeId)
	if err != nil {
		t.Fatalf("DiffSkeleton: %v", err)
	}
	if len(changes) != 0 {
		t.Fatalf("DiffSkeleton on content-only edit = %+v, want empty", changes)
	}
	statsAfter := mgr.Stats()
	if statsAfter.SkeletonNodeCacheHits != statsBefore.SkeletonNodeCacheHits ||
		statsAfter.SkeletonNodeObjectHits != statsBefore.SkeletonNodeObjectHits {
		t.Fatalf("DiffSkeleton read child nodes despite identical root SkeletonID: before=%+v after=%+v", statsBefore, statsAfter)
	}
}

func TestDiffSkeletonSkipsIdenticalSubtreesAndReportsAllChanges(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	// Build 3 subtrees:
	// 1. /acme/untouched_big: deep subtree with zero changes
	// 2. /acme/content_only_big: deep subtree whose files get content edits (TreeID changes, SkeletonID stays IDENTICAL!)
	// 3. /acme/structural: subtree with adds, removes, renames, kind swaps, and empty dir changes
	var initEdits []treestore.FileEdit
	for i := 0; i < 10; i++ {
		initEdits = append(initEdits,
			upsertFile(fmt.Sprintf("/acme/untouched_big/d%02d/sub/f.txt", i), "static", 0o100644),
			upsertFile(fmt.Sprintf("/acme/content_only_big/d%02d/sub/f.txt", i), "v1", 0o100644),
		)
	}
	initEdits = append(initEdits,
		upsertFile("/acme/structural/keep.txt", "keep", 0o100644),
		upsertFile("/acme/structural/remove_me.txt", "bye", 0o100644),
		upsertFile("/acme/structural/file_to_dir", "was file", 0o100644),
		upsertFile("/acme/structural/dir_to_file/child.txt", "was inside dir", 0o100644),
		upsertFile("/acme/structural/removed_dir/nested/a.txt", "gone", 0o100644),
	)
	c1 := repo.commit(ctx, "", initEdits...)

	var c2Edits []treestore.FileEdit
	for i := 0; i < 10; i++ {
		c2Edits = append(c2Edits,
			upsertFile(fmt.Sprintf("/acme/content_only_big/d%02d/sub/f.txt", i), fmt.Sprintf("v2-edited-%d", i), 0o100755),
		)
	}
	c2Edits = append(c2Edits,
		upsertFile("/acme/structural/keep.txt", "keep edited content", 0o100644),
		deleteEdit("/acme/structural/remove_me.txt"),
		upsertFile("/acme/structural/added.txt", "hi", 0o100644),
		mkdirEdit("/acme/structural/new_empty_dir"),
		upsertFile("/acme/structural/new_dir/inside.txt", "new", 0o100644),
		deleteEdit("/acme/structural/file_to_dir"),
		upsertFile("/acme/structural/file_to_dir/became_child.txt", "now dir", 0o100644),
		deleteEdit("/acme/structural/dir_to_file"),
		upsertFile("/acme/structural/dir_to_file", "now file", 0o100644),
		deleteEdit("/acme/structural/removed_dir"),
	)
	c2 := repo.commit(ctx, c1.Id, c2Edits...)

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	// Pre-derive both commits so ObjectStore has all skeleton manifests & nodes.
	if err := mgr.Backfill(ctx, []string{c1.Id, c2.Id}, []string{SkeletonManifestsName}); err != nil {
		t.Fatal(err)
	}

	// Verify /acme/content_only_big changed TreeID but kept identical SkeletonID.
	co1, err := mgr.GetSkeletonManifest(ctx, c1.Id, "/acme/content_only_big")
	if err != nil {
		t.Fatal(err)
	}
	co2, err := mgr.GetSkeletonManifest(ctx, c2.Id, "/acme/content_only_big")
	if err != nil {
		t.Fatal(err)
	}
	if co1.TreeID == co2.TreeID {
		t.Fatal("expected /acme/content_only_big TreeID to differ")
	}
	if co1.SkeletonID != co2.SkeletonID {
		t.Fatalf("expected /acme/content_only_big SkeletonID to match: %s != %s", co1.SkeletonID, co2.SkeletonID)
	}

	// Run DiffSkeleton on a COLD Manager (empty LRU, warm ObjectStore) so we can
	// verify via ObjectStore GET keys that ZERO nodes inside /acme/untouched_big
	// or /acme/content_only_big are ever read!
	coldMgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	repo.objects.resetCounts()
	changes, err := coldMgr.DiffSkeleton(ctx, c1.RootTreeId, c2.RootTreeId)
	if err != nil {
		t.Fatalf("DiffSkeleton: %v", err)
	}

	want := []SkeletonChange{
		{Path: "/acme/structural/added.txt", Op: SkeletonOpAdded, NewKind: "file"},
		{Path: "/acme/structural/dir_to_file", Op: SkeletonOpKindChanged, OldKind: "directory", NewKind: "file"},
		{Path: "/acme/structural/dir_to_file/child.txt", Op: SkeletonOpRemoved, OldKind: "file"},
		{Path: "/acme/structural/file_to_dir", Op: SkeletonOpKindChanged, OldKind: "file", NewKind: "directory"},
		{Path: "/acme/structural/file_to_dir/became_child.txt", Op: SkeletonOpAdded, NewKind: "file"},
		{Path: "/acme/structural/new_dir", Op: SkeletonOpAdded, NewKind: "directory"},
		{Path: "/acme/structural/new_dir/inside.txt", Op: SkeletonOpAdded, NewKind: "file"},
		{Path: "/acme/structural/new_empty_dir", Op: SkeletonOpAdded, NewKind: "directory"},
		{Path: "/acme/structural/remove_me.txt", Op: SkeletonOpRemoved, OldKind: "file"},
		{Path: "/acme/structural/removed_dir", Op: SkeletonOpRemoved, OldKind: "directory"},
		{Path: "/acme/structural/removed_dir/nested", Op: SkeletonOpRemoved, OldKind: "directory"},
		{Path: "/acme/structural/removed_dir/nested/a.txt", Op: SkeletonOpRemoved, OldKind: "file"},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("DiffSkeleton changes mismatch:\n got=%+v\nwant=%+v", changes, want)
	}

	// Confirm the skeleton nodes of untouched_big and content_only_big were NEVER read.
	ut1, _ := mgr.GetSkeletonManifest(ctx, c1.Id, "/acme/untouched_big")
	utKey, _ := SkeletonNodeKey(SkeletonManifestsVersion, ut1.SkeletonID)
	coKey, _ := SkeletonNodeKey(SkeletonManifestsVersion, co1.SkeletonID)
	if got := repo.objects.getCountKey(utKey); got != 0 {
		t.Fatalf("DiffSkeleton read /acme/untouched_big skeleton node %d times, want 0", got)
	}
	if got := repo.objects.getCountKey(coKey); got != 0 {
		t.Fatalf("DiffSkeleton read /acme/content_only_big skeleton node %d times, want 0", got)
	}

	// DiffCommitSkeletons must produce the exact same result.
	commitChanges, err := coldMgr.DiffCommitSkeletons(ctx, c1.Id, c2.Id)
	if err != nil {
		t.Fatalf("DiffCommitSkeletons: %v", err)
	}
	if !reflect.DeepEqual(commitChanges, want) {
		t.Fatalf("DiffCommitSkeletons mismatch:\n got=%+v\nwant=%+v", commitChanges, want)
	}
}

func TestSkeletonCloneSafety(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := repo.commit(ctx, "", upsertFile("/acme/app/a.go", "package app\n", 0o100644))

	mgr, err := NewDefaultManager(Config{Objects: repo.objects, Commits: repo.commits})
	if err != nil {
		t.Fatal(err)
	}
	sm1, err := mgr.GetSkeletonManifest(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	sm1.Entries[0].Name = "mutated.go"

	sm2, err := mgr.GetSkeletonManifest(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	if sm2.Entries[0].Name != "a.go" {
		t.Fatalf("SkeletonManifest LRU cache aliased mutation: got %q, want a.go", sm2.Entries[0].Name)
	}
}
