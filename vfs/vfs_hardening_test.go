package vfs_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/memory"
)

func TestOpenOptionsAndAccessors(t *testing.T) {
	ctx := context.Background()

	if _, err := vfs.Open(nil, memory.NewMetaStore()); err == nil {
		t.Fatal("expected error for nil object store")
	}
	if _, err := vfs.Open(memory.NewObjectStore(), nil); err == nil {
		t.Fatal("expected error for nil meta store")
	}

	fixedTime := time.Date(2026, 7, 4, 10, 30, 0, 0, time.UTC)
	objs := memory.NewObjectStore()
	meta := memory.NewMetaStore()
	snapStore := memory.NewMetaStore()

	fs, err := vfs.Open(
		objs,
		meta,
		vfs.WithClock(func() time.Time { return fixedTime }),
		vfs.WithUncachedTrees(),
		vfs.WithBlameSnapshots(snapStore),
		vfs.WithMaxLandingRetries(4),
	)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if fs.Objects() != objs || fs.Meta() != meta || fs.Trees() == nil {
		t.Fatal("accessors returned unexpected values")
	}

	res, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "clock-tester",
		Message: "deterministic commit",
		Edits:   []vfs.Edit{{Path: "/hello.txt", Content: []byte("hi\n")}},
	})
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if !res.Commit.CreatedAt.Equal(fixedTime) {
		t.Fatalf("CreatedAt = %v, want %v", res.Commit.CreatedAt, fixedTime)
	}

	ref, err := fs.GetRef(ctx, "")
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	if ref.Name != vfs.DefaultRef || ref.CommitID != res.Commit.ID || !ref.UpdatedAt.Equal(fixedTime) {
		t.Fatalf("unexpected ref: %+v", ref)
	}

	loaded, err := fs.GetCommit(ctx, res.Commit.ID)
	if err != nil || loaded.ID != res.Commit.ID {
		t.Fatalf("GetCommit = (%+v, %v)", loaded, err)
	}
	changes, err := fs.FileChanges(ctx, res.Commit.ID)
	if err != nil || len(changes) != 1 || changes[0].Kind != vfs.ChangeAdded {
		t.Fatalf("FileChanges = (%+v, %v)", changes, err)
	}

	// Blame writes snapshot into the explicit snapStore.
	if _, err := fs.Blame(ctx, vfs.DefaultRef, "/hello.txt"); err != nil {
		t.Fatalf("Blame: %v", err)
	}
	if snap, err := snapStore.GetBlameSnapshot(ctx, res.Commit.ID, "/hello.txt"); err != nil || snap == nil {
		t.Fatalf("expected snapshot in explicit BlameSnapshotStore, err=%v", err)
	}
}

func TestAdversarialPathsRejectedEverywhere(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "seed",
		Message: "seed",
		Edits:   []vfs.Edit{{Path: "/ok/file.txt", Content: []byte("ok\n")}},
	}); err != nil {
		t.Fatal(err)
	}

	badPaths := []string{
		"../secret",
		"/a/../../etc/passwd",
		"/a/\x00b",
		`a\..\b`,
	}

	for _, bad := range badPaths {
		if _, err := fs.Stat(ctx, vfs.DefaultRef, bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("Stat(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, _, err := fs.ReadFile(ctx, vfs.DefaultRef, bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("ReadFile(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.ListDir(ctx, vfs.DefaultRef, bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("ListDir(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.ListFiles(ctx, vfs.DefaultRef, bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("ListFiles(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.ListTree(ctx, vfs.DefaultRef, bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("ListTree(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.Blame(ctx, vfs.DefaultRef, bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("Blame(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.View(bad); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("View(%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.Commit(ctx, vfs.CommitRequest{
			Author: "eve",
			Edits:  []vfs.Edit{{Path: bad, Content: []byte("x")}},
		}); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("Commit(Path=%q) err = %v, want ErrInvalidPath", bad, err)
		}
		if _, err := fs.Commit(ctx, vfs.CommitRequest{
			Author: "eve",
			Edits:  []vfs.Edit{{Path: "/ok/dst.txt", MoveFrom: bad}},
		}); !errors.Is(err, vfs.ErrInvalidPath) {
			t.Errorf("Commit(MoveFrom=%q) err = %v, want ErrInvalidPath", bad, err)
		}
	}

	// Empty path rejected for ReadFile/Blame/Commit, empty View() rejected.
	if _, _, err := fs.ReadFile(ctx, vfs.DefaultRef, ""); !errors.Is(err, vfs.ErrInvalidPath) {
		t.Fatalf("ReadFile empty err = %v, want ErrInvalidPath", err)
	}
	if _, err := fs.View(); !errors.Is(err, vfs.ErrInvalidPath) {
		t.Fatalf("View() empty err = %v, want ErrInvalidPath", err)
	}
}

func TestMultiHopRenameHistoryAndBlameBoundary(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	// c1: create /a.go
	c1, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "add a.go",
		Edits:   []vfs.Edit{{Path: "/a.go", Content: []byte("line1\nline2\nline3\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// c2: move /a.go -> /b.go and edit line 2
	c2, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "bob",
		Message:      "rename a -> b",
		Edits: []vfs.Edit{{
			Path:     "/b.go",
			MoveFrom: "/a.go",
			Content:  []byte("line1\nline2-bob\nline3\n"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// c3: move /b.go -> /c.go and edit line 3
	c3, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c2.Commit.ID,
		Author:       "carol",
		Message:      "rename b -> c",
		Edits: []vfs.Edit{{
			Path:     "/c.go",
			MoveFrom: "/b.go",
			Content:  []byte("line1\nline2-bob\nline3-carol\n"),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Log with FollowMoves=true returns [c3, c2, c1].
	withFollow, err := fs.Log(ctx, vfs.LogQuery{Path: "/c.go", FollowMoves: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(withFollow.Commits) != 3 ||
		withFollow.Commits[0].ID != c3.Commit.ID ||
		withFollow.Commits[1].ID != c2.Commit.ID ||
		withFollow.Commits[2].ID != c1.Commit.ID {
		t.Fatalf("FollowMoves=true got %d commits: %+v", len(withFollow.Commits), withFollow.Commits)
	}

	// Log with FollowMoves=false only returns [c3].
	noFollow, err := fs.Log(ctx, vfs.LogQuery{Path: "/c.go", FollowMoves: false})
	if err != nil {
		t.Fatal(err)
	}
	if len(noFollow.Commits) != 1 || noFollow.Commits[0].ID != c3.Commit.ID {
		t.Fatalf("FollowMoves=false got %+v, want [c3]", noFollow.Commits)
	}

	// Blame on /c.go credits line 1 to alice, line 2 to bob, line 3 to carol.
	bl, err := fs.Blame(ctx, vfs.DefaultRef, "/c.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(bl.Ranges) != 3 ||
		bl.Commits[bl.Ranges[0].CommitID].Author != "alice" ||
		bl.Commits[bl.Ranges[1].CommitID].Author != "bob" ||
		bl.Commits[bl.Ranges[2].CommitID].Author != "carol" {
		t.Fatalf("multi-hop blame unexpected: %+v", bl)
	}

	// Recreate /a.go with brand-new content (same line1 text!) after it was moved away in c2.
	// Blame on the recreated /a.go MUST credit ALL lines to dave (c4), NOT leak back to alice (c1)!
	c4, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c3.Commit.ID,
		Author:       "dave",
		Message:      "recreate a.go from scratch",
		Edits:        []vfs.Edit{{Path: "/a.go", Content: []byte("line1\nfresh\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	blNew, err := fs.Blame(ctx, c4.Commit.ID, "/a.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(blNew.Ranges) != 1 || blNew.Ranges[0].CommitID != c4.Commit.ID || blNew.Commits[c4.Commit.ID].Author != "dave" {
		t.Fatalf("recreated file blame leaked past move-away boundary: %+v", blNew)
	}

	// Delete /a.go in c5 and recreate again in c6 -> blame must credit only c6.
	c5, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c4.Commit.ID,
		Author:       "erin",
		Message:      "delete a.go",
		Edits:        []vfs.Edit{{Path: "/a.go", Delete: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	c6, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c5.Commit.ID,
		Author:       "frank",
		Message:      "re-add a.go",
		Edits:        []vfs.Edit{{Path: "/a.go", Content: []byte("line1\nfresh\n")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	blRecreated, err := fs.Blame(ctx, c6.Commit.ID, "/a.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(blRecreated.Ranges) != 1 || blRecreated.Ranges[0].CommitID != c6.Commit.ID {
		t.Fatalf("delete+recreate blame leaked past deletion boundary: %+v", blRecreated)
	}
}

func TestLogPaginationAndFilters(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	// Empty / missing ref returns empty page without error.
	emptyPage, err := fs.Log(ctx, vfs.LogQuery{Ref: "refs/nonexistent"})
	if err != nil {
		t.Fatalf("Log on missing ref: %v", err)
	}
	if len(emptyPage.Commits) != 0 || emptyPage.NextCursor != "" {
		t.Fatalf("expected empty page, got %+v", emptyPage)
	}

	// Create 7 commits alternating between /dirA and /dirB.
	var wantIDs []string
	var base string
	for i := 1; i <= 7; i++ {
		dir := "/dirA"
		if i%2 == 0 {
			dir = "/dirB"
		}
		res, err := fs.Commit(ctx, vfs.CommitRequest{
			BaseCommitID: base,
			Author:       fmt.Sprintf("user-%d", i),
			Message:      fmt.Sprintf("commit %d", i),
			Edits: []vfs.Edit{{
				Path:    fmt.Sprintf("%s/file%d.txt", dir, i),
				Content: []byte(fmt.Sprintf("v%d\n", i)),
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		base = res.Commit.ID
		wantIDs = append([]string{res.Commit.ID}, wantIDs...) // reverse chronological
	}

	// Paginate with Limit=2 and collect every commit.
	var gotIDs []string
	cursor := ""
	pages := 0
	for {
		page, err := fs.Log(ctx, vfs.LogQuery{Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("Log page %d: %v", pages, err)
		}
		pages++
		for _, c := range page.Commits {
			gotIDs = append(gotIDs, c.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if pages != 4 {
		t.Fatalf("expected 4 pages for 7 commits with limit 2, got %d", pages)
	}
	if strings.Join(gotIDs, ",") != strings.Join(wantIDs, ",") {
		t.Fatalf("paginated IDs = %v, want %v", gotIDs, wantIDs)
	}

	// Directory prefix Path filter: /dirB should match commits 6, 4, 2.
	dirB, err := fs.Log(ctx, vfs.LogQuery{Path: "/dirB"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dirB.Commits) != 3 {
		t.Fatalf("expected 3 commits under /dirB, got %d", len(dirB.Commits))
	}

	// StartCommitID starts midway through history (commit 4 = wantIDs[3]).
	mid, err := fs.Log(ctx, vfs.LogQuery{StartCommitID: wantIDs[3]})
	if err != nil {
		t.Fatal(err)
	}
	if len(mid.Commits) != 4 || mid.Commits[0].ID != wantIDs[3] {
		t.Fatalf("StartCommitID returned %d commits, want 4 starting at %s", len(mid.Commits), wantIDs[3])
	}
}

func TestConflictScenariosAndRetryExhaustion(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	baseText := "a\nb\nc\nd\ne\n"
	c1, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "seed",
		Message: "seed",
		Edits: []vfs.Edit{
			{Path: "/f.txt", Content: []byte(baseText)},
			{Path: "/g.txt", Content: []byte("g0\n")},
			{Path: "/m.txt", Content: []byte("m0\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Advance head: edit /f.txt line 1, delete /g.txt, edit /m.txt.
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "remote",
		Message:      "remote updates",
		Edits: []vfs.Edit{
			{Path: "/f.txt", Content: []byte("a-remote\nb\nc\nd\ne\n")},
			{Path: "/g.txt", Delete: true},
			{Path: "/m.txt", Content: []byte("m1\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. AutoMerge=false concurrent edit -> ConflictError.
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "a",
		AutoMerge:    false,
		Edits:        []vfs.Edit{{Path: "/f.txt", Content: []byte("a\nb\nc\nd\ne-local\n")}},
	})
	var ce *vfs.ConflictError
	if !errors.Is(err, vfs.ErrConflict) || !errors.As(err, &ce) || !strings.Contains(ce.Error(), "/f.txt") {
		t.Fatalf("expected ConflictError for AutoMerge=false, got %v", err)
	}

	// 2. Concurrent delete vs edit -> ConflictError.
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "b",
		AutoMerge:    true,
		Edits:        []vfs.Edit{{Path: "/f.txt", Delete: true}},
	})
	if !errors.Is(err, vfs.ErrConflict) {
		t.Fatalf("expected conflict deleting concurrently modified file, got %v", err)
	}

	// 3. Concurrent edit vs remote delete -> ConflictError.
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "c",
		AutoMerge:    true,
		Edits:        []vfs.Edit{{Path: "/g.txt", Content: []byte("g-local\n")}},
	})
	if !errors.Is(err, vfs.ErrConflict) {
		t.Fatalf("expected conflict editing concurrently deleted file, got %v", err)
	}

	// 4. Concurrent move vs edit -> ConflictError.
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "d",
		AutoMerge:    true,
		Edits:        []vfs.Edit{{Path: "/m-moved.txt", MoveFrom: "/m.txt"}},
	})
	if !errors.Is(err, vfs.ErrConflict) {
		t.Fatalf("expected conflict moving concurrently modified file, got %v", err)
	}

	// 5. Identical concurrent write (idempotent) -> ErrEmptyCommit when no other changes.
	_, err = fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "e",
		AutoMerge:    true,
		Edits:        []vfs.Edit{{Path: "/m.txt", Content: []byte("m1\n")}},
	})
	if !errors.Is(err, vfs.ErrEmptyCommit) {
		t.Fatalf("expected ErrEmptyCommit for identical concurrent write, got %v", err)
	}

	// 6. Retry exhaustion via CAS-conflict wrapper.
	alwaysConflict := &conflictMetaWrapper{MetaStore: memory.NewMetaStore()}
	fsRetry, err := vfs.Open(memory.NewObjectStore(), alwaysConflict, vfs.WithMaxLandingRetries(2))
	if err != nil {
		t.Fatal(err)
	}
	_, err = fsRetry.Commit(ctx, vfs.CommitRequest{
		Author: "x",
		Edits:  []vfs.Edit{{Path: "/a.txt", Content: []byte("hi")}},
	})
	if !errors.Is(err, vfs.ErrConflict) {
		t.Fatalf("expected ErrConflict after retry exhaustion, got %v", err)
	}
	if alwaysConflict.casAttempts.Load() != 2 {
		t.Fatalf("expected 2 CAS attempts, got %d", alwaysConflict.casAttempts.Load())
	}
}

type conflictMetaWrapper struct {
	vfs.MetaStore
	casAttempts atomic.Int32
}

func (w *conflictMetaWrapper) CompareAndSwapRef(context.Context, string, string, vfs.Ref) error {
	w.casAttempts.Add(1)
	return vfs.ErrConflict
}

func TestModeOnlyEditPreStoredHashEmptyAndViewMethods(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	// Empty edits slice -> ErrEmptyCommit.
	if _, err := fs.Commit(ctx, vfs.CommitRequest{Author: "a"}); !errors.Is(err, vfs.ErrEmptyCommit) {
		t.Fatalf("empty edits err = %v, want ErrEmptyCommit", err)
	}

	// MoveFrom non-existent source -> ErrNotFound.
	if _, err := fs.Commit(ctx, vfs.CommitRequest{
		Author: "a",
		Edits:  []vfs.Edit{{Path: "/dst.txt", MoveFrom: "/does-not-exist.txt"}},
	}); !errors.Is(err, vfs.ErrNotFound) {
		t.Fatalf("missing move source err = %v, want ErrNotFound", err)
	}

	c1, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "alice",
		Message: "add script",
		Edits: []vfs.Edit{
			{Path: "/bin/run.sh", Content: []byte("#!/bin/sh\necho hi\n"), Mode: 0o100644},
			{Path: "/docs/readme.md", Content: []byte("# Docs\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Mode-only change (0644 -> 0755) using pre-stored ContentHash.
	_, entry, err := fs.ReadFile(ctx, c1.Commit.ID, "/bin/run.sh")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c1.Commit.ID,
		Author:       "alice",
		Message:      "chmod +x",
		Edits: []vfs.Edit{{
			Path:        "/bin/run.sh",
			ContentHash: entry.ContentHash,
			Size:        entry.Size,
			Mode:        0o100755,
		}},
	})
	if err != nil {
		t.Fatalf("mode-only commit: %v", err)
	}
	st, err := fs.Stat(ctx, c2.Commit.ID, "/bin/run.sh")
	if err != nil || st.Mode != 0o100755 {
		t.Fatalf("Stat after chmod = (%+v, %v), want mode 0100755", st, err)
	}

	// Deleting a non-existent file produces ErrEmptyCommit.
	if _, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c2.Commit.ID,
		Author:       "alice",
		Edits:        []vfs.Edit{{Path: "/bin/missing.sh", Delete: true}},
	}); !errors.Is(err, vfs.ErrEmptyCommit) {
		t.Fatalf("delete missing file err = %v, want ErrEmptyCommit", err)
	}

	// ListTree returns both files and directories.
	treeEntries, err := fs.ListTree(ctx, c2.Commit.ID, "/")
	if err != nil || len(treeEntries) < 4 {
		t.Fatalf("ListTree = (%d entries, %v)", len(treeEntries), err)
	}

	// Exercise View.Contains, View.Stat, View.ListFiles, View.Diff, and out-of-scope rejection.
	binView, err := fs.View("/bin", "/nonexistent-prefix")
	if err != nil {
		t.Fatal(err)
	}
	if !binView.Contains("/bin/run.sh") || binView.Contains("/docs/readme.md") || binView.Contains("../bad") {
		t.Fatal("View.Contains returned unexpected result")
	}
	if _, err := binView.Stat(ctx, vfs.DefaultRef, "/bin/run.sh"); err != nil {
		t.Fatalf("View.Stat in scope: %v", err)
	}
	if _, err := binView.Stat(ctx, vfs.DefaultRef, "/docs/readme.md"); !errors.Is(err, vfs.ErrScopeViolation) {
		t.Fatalf("View.Stat out of scope err = %v, want ErrScopeViolation", err)
	}
	files, err := binView.ListFiles(ctx, vfs.DefaultRef)
	if err != nil || len(files) != 1 || files[0].Path != "/bin/run.sh" {
		t.Fatalf("View.ListFiles = (%+v, %v)", files, err)
	}

	// Commit modifying both /bin and /docs; View.Diff should only include /bin.
	c3, err := fs.Commit(ctx, vfs.CommitRequest{
		BaseCommitID: c2.Commit.ID,
		Author:       "bob",
		Edits: []vfs.Edit{
			{Path: "/bin/run.sh", Content: []byte("#!/bin/sh\necho v2\n")},
			{Path: "/docs/readme.md", Content: []byte("# Docs v2\n")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	vdiff, err := binView.Diff(ctx, c2.Commit.ID, c3.Commit.ID)
	if err != nil {
		t.Fatalf("View.Diff: %v", err)
	}
	if len(vdiff.Changes) != 1 || vdiff.Changes[0].Path != "/bin/run.sh" {
		t.Fatalf("View.Diff leaked out-of-scope changes: %+v", vdiff.Changes)
	}
	if _, err := binView.Log(ctx, vfs.LogQuery{Path: "/docs/readme.md"}); !errors.Is(err, vfs.ErrScopeViolation) {
		t.Fatalf("View.Log out of scope err = %v, want ErrScopeViolation", err)
	}
	if _, err := binView.Blame(ctx, vfs.DefaultRef, "/docs/readme.md"); !errors.Is(err, vfs.ErrScopeViolation) {
		t.Fatalf("View.Blame out of scope err = %v, want ErrScopeViolation", err)
	}
}

func TestParallelLandingMixedAutoMergeAndDisjointStress(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open(vfs.WithMaxLandingRetries(64))
	if err != nil {
		t.Fatal(err)
	}

	// Build a 32-line shared file where 8 goroutines each edit their own separated line
	// concurrently with 8 other goroutines adding disjoint files.
	var lines []string
	for i := 0; i < 32; i++ {
		lines = append(lines, fmt.Sprintf("slot-%02d: original", i))
	}
	baseContent := strings.Join(lines, "\n") + "\n"
	seed, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "seed",
		Message: "seed shared file",
		Edits:   []vfs.Edit{{Path: "/shared.txt", Content: []byte(baseContent)}},
	})
	if err != nil {
		t.Fatal(err)
	}

	const total = 16
	var wg sync.WaitGroup
	errs := make([]error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id < 8 {
				// Non-adjacent lines (0, 4, 8, ..., 28) merge cleanly under Myers 3-way merge.
				lineIdx := id * 4
				target := fmt.Sprintf("slot-%02d: original", lineIdx)
				repl := fmt.Sprintf("slot-%02d: worker-%d", lineIdx, id)
				updated := strings.Replace(baseContent, target, repl, 1)
				_, errs[id] = fs.Commit(ctx, vfs.CommitRequest{
					BaseCommitID: seed.Commit.ID,
					Author:       fmt.Sprintf("merger-%d", id),
					Message:      fmt.Sprintf("edit slot %d", lineIdx),
					AutoMerge:    true,
					Edits:        []vfs.Edit{{Path: "/shared.txt", Content: []byte(updated)}},
				})
				return
			}
			_, errs[id] = fs.Commit(ctx, vfs.CommitRequest{
				BaseCommitID: seed.Commit.ID,
				Author:       fmt.Sprintf("disjoint-%d", id),
				Message:      fmt.Sprintf("add file %d", id),
				Edits: []vfs.Edit{{
					Path:    fmt.Sprintf("/isolated/f-%d.txt", id),
					Content: []byte(fmt.Sprintf("hello %d\n", id)),
				}},
			})
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}

	finalData, _, err := fs.ReadFile(ctx, vfs.DefaultRef, "/shared.txt")
	if err != nil {
		t.Fatal(err)
	}
	for id := 0; id < 8; id++ {
		want := fmt.Sprintf("slot-%02d: worker-%d", id*4, id)
		if !strings.Contains(string(finalData), want) {
			t.Fatalf("merged /shared.txt missing %q:\n%s", want, finalData)
		}
	}
	// Verify stored hash matches content integrity.
	_, entry, err := fs.ReadFile(ctx, vfs.DefaultRef, "/shared.txt")
	if err != nil {
		t.Fatal(err)
	}
	if entry.ContentHash != objectid.RawContentHash(finalData) {
		t.Fatalf("content hash mismatch: %s vs %s", entry.ContentHash, objectid.RawContentHash(finalData))
	}
}
