package workspace_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/client"
	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/fetcher"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/client/workspace"
	"gitslice.io/gitslice/core/objectid"
)

type fakeRemote struct {
	mu      sync.Mutex
	head    string
	seq     int
	trees   map[string]map[string]lazyfs.BaseEntry
	blobs   map[string][]byte
	fetches int
}

func newFakeRemote(initial map[string]string) *fakeRemote {
	r := &fakeRemote{
		trees: map[string]map[string]lazyfs.BaseEntry{},
		blobs: map[string][]byte{},
	}
	r.putCommit(initial)
	return r
}

func (r *fakeRemote) putCommit(files map[string]string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := fmt.Sprintf("commit-%d", r.seq)
	tree := make(map[string]lazyfs.BaseEntry, len(files))
	for p, content := range files {
		data := []byte(content)
		hash := objectid.RawContentHash(data)
		r.blobs[hash] = data
		tree[p] = lazyfs.BaseEntry{
			Path:        p,
			Kind:        lazyfs.KindFile,
			Mode:        lazyfs.ModeFile,
			Size:        int64(len(data)),
			ContentHash: hash,
		}
	}
	r.trees[id] = tree
	r.head = id
	return id
}

func (r *fakeRemote) Head(_ context.Context, _ client.ViewRef) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.head, nil
}

func (r *fakeRemote) ListManifest(_ context.Context, _ client.ViewRef, commitID string) (*lazyfs.Manifest, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tree := r.trees[commitID]
	entries := make([]lazyfs.BaseEntry, 0, len(tree))
	for _, e := range tree {
		entries = append(entries, e)
	}
	return lazyfs.NewManifest(commitID, entries)
}

func (r *fakeRemote) FetchBlobs(_ context.Context, _ client.ViewRef, _ string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetches++
	var totalBytes int64
	for _, e := range entries {
		data, ok := r.blobs[e.ContentHash]
		if !ok {
			return 0, 0, client.ErrNotFound
		}
		if _, err := dst.PutBytes(data); err != nil {
			return 0, 0, err
		}
		totalBytes += int64(len(data))
	}
	return len(entries), totalBytes, nil
}

func (r *fakeRemote) Commit(_ context.Context, req client.CommitRequest) (client.CommitResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := make(map[string]lazyfs.BaseEntry, len(r.trees[r.head]))
	for k, v := range r.trees[r.head] {
		next[k] = v
	}
	for _, edit := range req.Edits {
		if edit.Delete {
			delete(next, edit.Path)
			continue
		}
		next[edit.Path] = lazyfs.BaseEntry{
			Path:        edit.Path,
			Kind:        lazyfs.KindFile,
			Mode:        edit.Mode,
			Size:        edit.Size,
			ContentHash: edit.ContentHash,
		}
	}
	r.seq++
	id := fmt.Sprintf("commit-%d", r.seq)
	r.trees[id] = next
	r.head = id
	return client.CommitResult{CommitID: id}, nil
}

func TestWorkspaceInitStatusDiffSyncAndRestore(t *testing.T) {
	ctx := context.Background()
	remote := newFakeRemote(map[string]string{
		"/svc/main.go": "line 1\nline 2\nline 3\nline 4\nline 5\n",
		"/svc/util.go": "package svc\n",
	})
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "ws")
	ws, err := workspace.Init(ctx, dir, remote, objCache, client.ViewRef{Name: "acme/svc"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}

	// Local edit on line 1.
	mainPath := filepath.Join(dir, "svc", "main.go")
	if err := os.WriteFile(mainPath, []byte("line 1 (local)\nline 2\nline 3\nline 4\nline 5\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	changes, err := ws.Status()
	if err != nil || len(changes) != 1 || changes[0].Kind != workspace.ChangeModified {
		t.Fatalf("Status = %+v, %v", changes, err)
	}
	diffText, err := ws.Diff()
	if err != nil || !strings.Contains(diffText, "+line 1 (local)") {
		t.Fatalf("Diff = %q, err=%v", diffText, err)
	}

	// Remote updates line 5 concurrently -> Sync with autoMerge merges both!
	remote.putCommit(map[string]string{
		"/svc/main.go": "line 1\nline 2\nline 3\nline 4\nline 5 (remote)\n",
		"/svc/util.go": "package svc\n",
	})
	syncRes, err := ws.Sync(ctx, true)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(syncRes.Merged) != 1 || len(syncRes.Conflicts) != 0 {
		t.Fatalf("expected clean merge, got %+v", syncRes)
	}
	got, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "line 1 (local)") || !strings.Contains(string(got), "line 5 (remote)") {
		t.Fatalf("merged content:\n%s", got)
	}

	// Restore resets back to the new synced remote base.
	if err := ws.Restore("/svc/main.go"); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != "line 1\nline 2\nline 3\nline 4\nline 5 (remote)\n" {
		t.Fatalf("restored = %q", restored)
	}
}

func TestFetcherSiblingBatchAndLazyFSIntegration(t *testing.T) {
	ctx := context.Background()
	remote := newFakeRemote(map[string]string{
		"/pkg/a.go": "package pkg // a\n",
		"/pkg/b.go": "package pkg // b\n",
	})
	objCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	head, _ := remote.Head(ctx, client.ViewRef{})
	manifest, err := remote.ListManifest(ctx, client.ViewRef{}, head)
	if err != nil {
		t.Fatal(err)
	}

	f := fetcher.New(objCache, manifest, func(ctx context.Context, commitID string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
		return remote.FetchBlobs(ctx, client.ViewRef{}, commitID, entries, dst)
	})

	lfs, err := lazyfs.Open(t.TempDir(), manifest, f, lazyfs.Options{})
	if err != nil {
		t.Fatalf("lazyfs.Open: %v", err)
	}
	defer lfs.Close()

	// Reading a.go fetches both a.go and its sibling b.go in a single batch.
	dataA, err := lfs.ReadFile(ctx, "/pkg/a.go")
	if err != nil || string(dataA) != "package pkg // a\n" {
		t.Fatalf("ReadFile(a.go) = %q, %v", dataA, err)
	}
	dataB, err := lfs.ReadFile(ctx, "/pkg/b.go")
	if err != nil || string(dataB) != "package pkg // b\n" {
		t.Fatalf("ReadFile(b.go) = %q, %v", dataB, err)
	}
	if remote.fetches != 1 {
		t.Fatalf("expected 1 batched fetch for sibling files, got %d", remote.fetches)
	}

	// Local CoW write stays in lazyfs's edit layer without mutating remote.
	if err := lfs.WriteFile("/pkg/c.go", []byte("package pkg // local\n"), lazyfs.ModeFile); err != nil {
		t.Fatal(err)
	}
	edits, err := lfs.Edits()
	if err != nil || len(edits) != 1 || edits[0].Path != "/pkg/c.go" {
		t.Fatalf("Edits = %+v, %v", edits, err)
	}
}
