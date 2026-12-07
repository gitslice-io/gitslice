package workspace_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gitslice.io/gitslice/client"
	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/workspace"
)

func TestWorkspaceValidationAndOpenReload(t *testing.T) {
	ctx := context.Background()
	remote := newFakeRemote(map[string]string{
		"/README.md": "# Hello\n",
		"/bin/run":   "#!/bin/sh\necho ok\n",
	})
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := workspace.Init(ctx, t.TempDir(), nil, objCache, client.ViewRef{}); err == nil {
		t.Fatal("expected Init error with nil remote")
	}
	if _, err := workspace.Init(ctx, t.TempDir(), remote, nil, client.ViewRef{}); err == nil {
		t.Fatal("expected Init error with nil cache")
	}
	if _, err := workspace.Open(t.TempDir(), nil, objCache); err == nil {
		t.Fatal("expected Open error with nil remote")
	}
	if _, err := workspace.Open(t.TempDir(), remote, objCache); err == nil {
		t.Fatal("expected Open error on uninitialized directory")
	}

	dir := filepath.Join(t.TempDir(), "ws")
	view := client.ViewRef{Name: "acme/app", Ref: "refs/main", Prefixes: []string{"/README.md", "/bin"}}
	ws, err := workspace.Init(ctx, dir, remote, objCache, view)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Reopen from disk and verify metadata survived intact.
	reopened, err := workspace.Open(dir, remote, objCache)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if reopened.Root() != ws.Root() || reopened.BaseCommitID() != ws.BaseCommitID() || reopened.View().Name != view.Name {
		t.Fatalf("reopened metadata mismatch: root=%q commit=%q view=%+v", reopened.Root(), reopened.BaseCommitID(), reopened.View())
	}
	changes, err := reopened.Status()
	if err != nil || len(changes) != 0 {
		t.Fatalf("expected clean reopened status, got %+v, %v", changes, err)
	}
}

func TestWorkspaceCommitAddModifyDeleteAndExecutableMode(t *testing.T) {
	ctx := context.Background()
	remote := newFakeRemote(map[string]string{
		"/app/keep.txt":   "old\n",
		"/app/remove.txt": "bye\n",
	})
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "ws")
	ws, err := workspace.Init(ctx, dir, remote, objCache, client.ViewRef{Name: "acme/app"})
	if err != nil {
		t.Fatal(err)
	}

	// Commit with no local changes fails cleanly.
	if _, err := ws.Commit(ctx, "alice", "nothing", true); err == nil {
		t.Fatal("expected error committing with no changes")
	}

	// Add executable script, modify keep.txt, delete remove.txt.
	scriptPath := filepath.Join(dir, "app", "deploy.sh")
	if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\necho deploy\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app", "keep.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "app", "remove.txt")); err != nil {
		t.Fatal(err)
	}

	// Check Status detects all 3 kinds and executable mode.
	changes, err := ws.Status()
	if err != nil || len(changes) != 3 {
		t.Fatalf("Status = %+v, %v", changes, err)
	}
	byPath := map[string]workspace.Change{}
	for _, ch := range changes {
		byPath[ch.Path] = ch
	}
	wantMode := uint32(0o100755)
	if runtime.GOOS == "windows" {
		wantMode = 0o100644
	}
	if byPath["/app/deploy.sh"].Kind != workspace.ChangeAdded || byPath["/app/deploy.sh"].Mode != wantMode {
		t.Fatalf("deploy.sh status = %+v", byPath["/app/deploy.sh"])
	}
	if byPath["/app/keep.txt"].Kind != workspace.ChangeModified {
		t.Fatalf("keep.txt status = %+v", byPath["/app/keep.txt"])
	}
	if byPath["/app/remove.txt"].Kind != workspace.ChangeDeleted {
		t.Fatalf("remove.txt status = %+v", byPath["/app/remove.txt"])
	}

	// Commit advances base commit and leaves workspace completely clean.
	oldBase := ws.BaseCommitID()
	res, err := ws.Commit(ctx, "alice", "add deploy, update keep, delete remove", true)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if res.CommitID == "" || res.CommitID == oldBase || ws.BaseCommitID() != res.CommitID {
		t.Fatalf("Commit did not advance BaseCommitID: old=%q res=%q ws=%q", oldBase, res.CommitID, ws.BaseCommitID())
	}

	after, err := ws.Status()
	if err != nil || len(after) != 0 {
		t.Fatalf("expected clean Status after Commit, got %+v, %v", after, err)
	}

	// Executable bit persisted on disk after hydrateManifest (POSIX only).
	info, err := os.Stat(scriptPath)
	if err != nil {
		t.Fatalf("stat deploy.sh after Commit: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("expected deploy.sh executable after Commit, mode=%v err=%v", info.Mode(), err)
	}
}

func TestWorkspaceSyncConflictsRemoteDeletesAndNoOp(t *testing.T) {
	ctx := context.Background()
	remote := newFakeRemote(map[string]string{
		"/a.txt": "line1\nline2\n",
		"/b.txt": "clean-delete-me\n",
		"/c.txt": "dirty-delete-me\n",
		"/d.txt": "both-delete-me\n",
	})
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "ws")
	ws, err := workspace.Init(ctx, dir, remote, objCache, client.ViewRef{Name: "acme/sync"})
	if err != nil {
		t.Fatal(err)
	}

	// No-op Sync when already at remote head.
	noop, err := ws.Sync(ctx, true)
	if err != nil {
		t.Fatalf("noop Sync: %v", err)
	}
	if noop.OldCommitID != noop.NewCommitID || len(noop.Updated)+len(noop.Removed)+len(noop.Merged)+len(noop.Conflicts) != 0 {
		t.Fatalf("expected empty noop SyncResult, got %+v", noop)
	}

	// Local edits:
	// - /a.txt: conflicting edit on line1
	// - /c.txt: local modification while remote deletes it -> conflict (keep local file)
	// - /d.txt: local delete while remote also deletes it -> clean removal (no conflict)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("line1-local\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.txt"), []byte("local-edit-on-c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "d.txt")); err != nil {
		t.Fatal(err)
	}

	// Remote modifies /a.txt line1, adds /e.txt, and deletes /b.txt, /c.txt, /d.txt.
	remote.putCommit(map[string]string{
		"/a.txt": "line1-remote\nline2\n",
		"/e.txt": "brand-new-remote\n",
	})

	// First test Sync with autoMerge=false on a separate workspace to ensure local file is preserved verbatim.
	dirNoMerge := filepath.Join(t.TempDir(), "ws-nomerge")
	remote2 := newFakeRemote(map[string]string{"/a.txt": "line1\nline2\n"})
	wsNoMerge, err := workspace.Init(ctx, dirNoMerge, remote2, objCache, client.ViewRef{Name: "acme/nm"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirNoMerge, "a.txt"), []byte("line1-local\nline2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	remote2.putCommit(map[string]string{"/a.txt": "line1-remote\nline2\n"})
	nmRes, err := wsNoMerge.Sync(ctx, false)
	if err != nil {
		t.Fatalf("Sync(autoMerge=false): %v", err)
	}
	if len(nmRes.Conflicts) != 1 || nmRes.Conflicts[0] != "/a.txt" {
		t.Fatalf("expected /a.txt conflict with autoMerge=false, got %+v", nmRes)
	}
	nmData, _ := os.ReadFile(filepath.Join(dirNoMerge, "a.txt"))
	if string(nmData) != "line1-local\nline2\n" {
		t.Fatalf("autoMerge=false should preserve local file, got %q", nmData)
	}

	// Now run Sync with autoMerge=true on the primary workspace.
	res, err := ws.Sync(ctx, true)
	if err != nil {
		t.Fatalf("Sync(autoMerge=true): %v", err)
	}
	if strings.Join(res.Updated, ",") != "/e.txt" {
		t.Fatalf("Updated = %v, want [/e.txt]", res.Updated)
	}
	if strings.Join(res.Removed, ",") != "/b.txt,/d.txt" {
		t.Fatalf("Removed = %v, want [/b.txt, /d.txt]", res.Removed)
	}
	if strings.Join(res.Conflicts, ",") != "/a.txt,/c.txt" {
		t.Fatalf("Conflicts = %v, want [/a.txt, /c.txt]", res.Conflicts)
	}

	// /a.txt contains 3-way conflict markers; /b.txt removed; /c.txt local edit preserved; /e.txt materialized.
	aData, _ := os.ReadFile(filepath.Join(dir, "a.txt"))
	if !strings.Contains(string(aData), "<<<<<<<") || !strings.Contains(string(aData), "line1-local") || !strings.Contains(string(aData), "line1-remote") {
		t.Fatalf("expected conflict markers in /a.txt, got:\n%s", aData)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected /b.txt removed, err=%v", err)
	}
	cData, _ := os.ReadFile(filepath.Join(dir, "c.txt"))
	if string(cData) != "local-edit-on-c\n" {
		t.Fatalf("expected /c.txt preserved on delete conflict, got %q", cData)
	}
	eData, _ := os.ReadFile(filepath.Join(dir, "e.txt"))
	if string(eData) != "brand-new-remote\n" {
		t.Fatalf("expected /e.txt written, got %q", eData)
	}
}

func TestWorkspaceRestoreAllAndRelativePath(t *testing.T) {
	ctx := context.Background()
	remote := newFakeRemote(map[string]string{
		"/dir/one.txt": "original-one\n",
		"/dir/two.txt": "original-two\n",
	})
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "ws")
	ws, err := workspace.Init(ctx, dir, remote, objCache, client.ViewRef{Name: "acme/restore"})
	if err != nil {
		t.Fatal(err)
	}

	// Modify one.txt, delete two.txt, add extra.txt.
	if err := os.WriteFile(filepath.Join(dir, "dir", "one.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "dir", "two.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dir", "extra.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Restore using relative path without leading slash restores only one.txt.
	if err := ws.Restore("dir/one.txt"); err != nil {
		t.Fatalf("Restore relative: %v", err)
	}
	oneData, _ := os.ReadFile(filepath.Join(dir, "dir", "one.txt"))
	if string(oneData) != "original-one\n" {
		t.Fatalf("one.txt after Restore = %q", oneData)
	}
	changes, err := ws.Status()
	if err != nil || len(changes) != 2 {
		t.Fatalf("expected 2 remaining changes (extra added, two deleted), got %+v", changes)
	}

	// Restore() with no arguments restores deleted two.txt AND removes locally added extra.txt.
	if err := ws.Restore(); err != nil {
		t.Fatalf("Restore all: %v", err)
	}
	after, err := ws.Status()
	if err != nil || len(after) != 0 {
		t.Fatalf("expected completely clean workspace after Restore(), got %+v, %v", after, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dir", "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected extra.txt deleted by Restore(), err=%v", err)
	}
	twoData, _ := os.ReadFile(filepath.Join(dir, "dir", "two.txt"))
	if string(twoData) != "original-two\n" {
		t.Fatalf("two.txt after Restore() = %q", twoData)
	}
}
