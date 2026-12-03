package modules_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gitslice.io/gitslice/client"
	"gitslice.io/gitslice/client/cache"
	"gitslice.io/gitslice/client/lazyfs"
	"gitslice.io/gitslice/client/workspace"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/vfs"
	"gitslice.io/gitslice/vfs/memory"
)

// vfsRemote bridges an in-process *vfs.FS directly to client.Remote with zero
// network, Postgres, or Protobuf dependencies.
type vfsRemote struct {
	fs    *vfs.FS
	cache *cache.ObjectCache
}

func (r *vfsRemote) Head(ctx context.Context, view client.ViewRef) (string, error) {
	ref, err := r.fs.GetRef(ctx, view.Ref)
	if err != nil {
		return "", err
	}
	return ref.CommitID, nil
}

func (r *vfsRemote) ListManifest(ctx context.Context, view client.ViewRef, commitID string) (*lazyfs.Manifest, error) {
	var files []lazyfs.BaseEntry
	if len(view.Prefixes) > 0 {
		v, err := r.fs.View(view.Prefixes...)
		if err != nil {
			return nil, err
		}
		listed, err := v.ListFiles(ctx, commitID)
		if err != nil {
			return nil, err
		}
		for _, f := range listed {
			files = append(files, lazyfs.BaseEntry{
				Path:        f.Path,
				Kind:        lazyfs.KindFile,
				Mode:        f.Mode,
				Size:        f.Size,
				ContentHash: f.ContentHash,
			})
		}
	} else {
		listed, err := r.fs.ListFiles(ctx, commitID, "/")
		if err != nil {
			return nil, err
		}
		for _, f := range listed {
			files = append(files, lazyfs.BaseEntry{
				Path:        f.Path,
				Kind:        lazyfs.KindFile,
				Mode:        f.Mode,
				Size:        f.Size,
				ContentHash: f.ContentHash,
			})
		}
	}
	return lazyfs.NewManifest(commitID, files)
}

func (r *vfsRemote) FetchBlobs(ctx context.Context, _ client.ViewRef, _ string, entries []lazyfs.BaseEntry, dst *cache.ObjectCache) (int, int64, error) {
	var totalBytes int64
	for _, entry := range entries {
		rc, err := r.fs.Objects().Get(ctx, objectstore.BlobKey(entry.ContentHash), 0, 0)
		if err != nil {
			return 0, 0, err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return 0, 0, err
		}
		if _, err := dst.PutBytes(data); err != nil {
			return 0, 0, err
		}
		totalBytes += int64(len(data))
	}
	return len(entries), totalBytes, nil
}

func (r *vfsRemote) Commit(ctx context.Context, req client.CommitRequest) (client.CommitResult, error) {
	edits := make([]vfs.Edit, 0, len(req.Edits))
	for _, e := range req.Edits {
		ve := vfs.Edit{
			Path:     e.Path,
			Mode:     e.Mode,
			Delete:   e.Delete,
			MoveFrom: e.MoveFrom,
		}
		if !e.Delete {
			p, err := r.cache.Path(e.ContentHash)
			if err != nil {
				return client.CommitResult{}, err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return client.CommitResult{}, err
			}
			ve.Content = data
		}
		edits = append(edits, ve)
	}
	res, err := r.fs.Commit(ctx, vfs.CommitRequest{
		Ref:             req.View.Ref,
		BaseCommitID:    req.BaseCommitID,
		Edits:           edits,
		Author:          req.Author,
		Message:         req.Message,
		AutoMerge:       req.AutoMerge,
		AllowedPrefixes: req.View.Prefixes,
	})
	if err != nil {
		return client.CommitResult{}, err
	}
	return client.CommitResult{
		CommitID:    res.Commit.ID,
		Rebased:     res.Rebased,
		AutoMerged:  res.AutoMerged,
		MergedPaths: res.MergedPaths,
	}, nil
}

// TestCoreVFSAndClientEndToEnd verifies the full 3-module stack (core + vfs +
// client) working together in-process with zero Postgres, gRPC, or Protobuf.
func TestCoreVFSAndClientEndToEnd(t *testing.T) {
	ctx := context.Background()
	fs, err := memory.Open()
	if err != nil {
		t.Fatal(err)
	}

	// Seed the versioned filesystem with a shared file.
	if _, err := fs.Commit(ctx, vfs.CommitRequest{
		Author:  "seed",
		Message: "initial monorepo seed",
		Edits: []vfs.Edit{
			{Path: "/svc/app/config.txt", Content: []byte("alpha\nbeta\ngamma\ndelta\nepsilon\n")},
			{Path: "/svc/app/readme.md", Content: []byte("# App\n")},
		},
	}); err != nil {
		t.Fatal(err)
	}

	sharedCache, err := cache.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	remote := &vfsRemote{fs: fs, cache: sharedCache}
	view := client.ViewRef{Name: "svc/app", Prefixes: []string{"/svc/app"}}

	// Two independent agent workspaces check out the same slice from the shared cache.
	wsA, err := workspace.Init(ctx, filepath.Join(t.TempDir(), "agent-a"), remote, sharedCache, view)
	if err != nil {
		t.Fatalf("Init agent-a: %v", err)
	}
	wsB, err := workspace.Init(ctx, filepath.Join(t.TempDir(), "agent-b"), remote, sharedCache, view)
	if err != nil {
		t.Fatalf("Init agent-b: %v", err)
	}

	// Agent A edits line 1 and lands.
	if err := os.WriteFile(filepath.Join(wsA.Root(), "svc", "app", "config.txt"),
		[]byte("alpha-from-a\nbeta\ngamma\ndelta\nepsilon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := wsA.Commit(ctx, "agent-a", "update alpha", true); err != nil {
		t.Fatalf("agent-a commit: %v", err)
	}

	// Agent B edits line 5 against the stale base and lands in parallel (3-way auto-merge!).
	if err := os.WriteFile(filepath.Join(wsB.Root(), "svc", "app", "config.txt"),
		[]byte("alpha\nbeta\ngamma\ndelta\nepsilon-from-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	resB, err := wsB.Commit(ctx, "agent-b", "update epsilon", true)
	if err != nil {
		t.Fatalf("agent-b parallel commit: %v", err)
	}
	if !resB.AutoMerged {
		t.Fatalf("expected agent-b commit to auto-merge, got %+v", resB)
	}

	// Verify VFS history and per-line Blame credit both agents accurately!
	blameRes, err := fs.Blame(ctx, vfs.DefaultRef, "/svc/app/config.txt")
	if err != nil {
		t.Fatalf("Blame: %v", err)
	}
	if blameRes.LineCount != 5 {
		t.Fatalf("Blame LineCount = %d, want 5", blameRes.LineCount)
	}
	ownerAt := func(line int) string {
		for _, rg := range blameRes.Ranges {
			if line >= rg.StartLine && line < rg.StartLine+rg.LineCount {
				return blameRes.Commits[rg.CommitID].Author
			}
		}
		return ""
	}
	if got := ownerAt(1); got != "agent-a" {
		t.Fatalf("line 1 owner = %q, want agent-a", got)
	}
	if got := ownerAt(3); got != "seed" {
		t.Fatalf("line 3 owner = %q, want seed", got)
	}
	if got := ownerAt(5); got != "agent-b" {
		t.Fatalf("line 5 owner = %q, want agent-b", got)
	}

	// Also attach a lazy CoW workspace directly to the same Remote!
	head, _ := remote.Head(ctx, view)
	manifest, err := remote.ListManifest(ctx, view, head)
	if err != nil {
		t.Fatal(err)
	}
	provider := client.NewContentProvider(remote, sharedCache, view, manifest)
	lfs, err := lazyfs.Open(t.TempDir(), manifest, provider, lazyfs.Options{})
	if err != nil {
		t.Fatalf("lazyfs.Open: %v", err)
	}
	defer lfs.Close()
	data, err := lfs.ReadFile(ctx, "/svc/app/config.txt")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "alpha-from-a") || !strings.Contains(string(data), "epsilon-from-b") {
		t.Fatalf("lazyfs read merged file:\n%s", data)
	}
}
