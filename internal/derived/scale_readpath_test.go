package derived

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func commitFilesWithBlobs(t *testing.T, ctx context.Context, repo *testRepo, parentID string, files map[string]string) *corev1.Commit {
	t.Helper()
	edits := make([]treestore.FileEdit, 0, len(files))
	for p, body := range files {
		raw := []byte(body)
		hash := objectid.RawContentHash(raw)
		if err := repo.objects.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(raw)); err != nil {
			t.Fatalf("put blob %s: %v", p, err)
		}
		edits = append(edits, upsertFile(p, body, 0o100644))
	}
	return repo.commit(ctx, parentID, edits...)
}

func TestManagerByteBudgetedEviction(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	// Build 12 subdirectories each containing a sizeable Go file with many symbols
	// so their SymbolTreeManifests exceed a small MaxCacheBytes budget.
	files := make(map[string]string, 12)
	for i := 0; i < 12; i++ {
		var body strings.Builder
		fmt.Fprintf(&body, "package pkg%02d\n\n", i)
		for fn := 0; fn < 40; fn++ {
			fmt.Fprintf(&body, "func SymbolFunc_%02d_%02d(arg string) string { return arg }\n", i, fn)
		}
		files[fmt.Sprintf("/acme/pkg%02d/code.go", i)] = body.String()
	}
	c1 := commitFilesWithBlobs(t, ctx, repo, "", files)

	const maxBytes int64 = 16 << 10 // 16 KiB total across all Manager LRUs
	mgr, err := NewDefaultManager(Config{
		Objects:       repo.objects,
		Commits:       repo.commits,
		Trees:         treestore.New(repo.objects),
		MaxCacheBytes: maxBytes,
	})
	if err != nil {
		t.Fatalf("NewDefaultManager: %v", err)
	}

	if _, err := mgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:     c1.Id,
		PathPrefixes: []string{"/acme"},
		Query:        "SymbolFunc_11_39",
		MaxResults:   10,
	}); err != nil {
		t.Fatalf("QuerySymbols: %v", err)
	}

	if gotBytes := mgr.CacheBytes(); gotBytes > maxBytes {
		t.Fatalf("CacheBytes() = %d, exceeds MaxCacheBytes %d", gotBytes, maxBytes)
	}
}

func TestSymbolAndReferenceQueryColdDeriveBudget(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()

	files := make(map[string]string, 20)
	for i := 0; i < 20; i++ {
		files[fmt.Sprintf("/acme/mod_%02d/lib.go", i)] = fmt.Sprintf(
			"package mod%02d\n\nfunc SharedHelper_%02d() int { return TargetCall() }\nfunc TargetCall() int { return %d }\n",
			i, i, i,
		)
	}
	c1 := commitFilesWithBlobs(t, ctx, repo, "", files)

	// Cold manager with a strict cold derivation budget of 4 dirs must truncate
	// quickly without deriving all 20 subdirectories inline.
	coldMgr, err := NewDefaultManager(Config{
		Objects: repo.objects,
		Commits: repo.commits,
		Trees:   treestore.New(repo.objects),
	})
	if err != nil {
		t.Fatalf("NewDefaultManager: %v", err)
	}

	symRes, err := coldMgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:          c1.Id,
		PathPrefixes:      []string{"/acme"},
		Query:             "SharedHelper",
		MaxResults:        50,
		MaxColdDeriveDirs: 4,
	})
	if err != nil {
		t.Fatalf("cold QuerySymbols: %v", err)
	}
	if !symRes.Truncated {
		t.Fatalf("expected cold QuerySymbols with MaxColdDeriveDirs=4 to set Truncated=true, got %+v", symRes)
	}
	if derived := coldMgr.Stats().TreeDerivations; derived > 4 {
		t.Fatalf("cold QuerySymbols derived %d trees, want <= 4", derived)
	}

	// Same for cold FindReferences on a fresh object store.
	repo2 := newTestRepo()
	c2 := commitFilesWithBlobs(t, ctx, repo2, "", files)
	coldMgr2, err := NewDefaultManager(Config{
		Objects: repo2.objects,
		Commits: repo2.commits,
		Trees:   treestore.New(repo2.objects),
	})
	if err != nil {
		t.Fatalf("NewDefaultManager 2: %v", err)
	}
	refRes, err := coldMgr2.FindReferences(ctx, ReferenceQueryOptions{
		CommitID:          c2.Id,
		PathPrefixes:      []string{"/acme"},
		Symbol:            "TargetCall",
		MaxResults:        50,
		MaxColdDeriveDirs: 4,
	})
	if err != nil {
		t.Fatalf("cold FindReferences: %v", err)
	}
	if !refRes.Truncated {
		t.Fatalf("expected cold FindReferences with MaxColdDeriveDirs=4 to set Truncated=true, got %+v", refRes)
	}
	if derived := coldMgr2.Stats().TreeDerivations; derived > 4 {
		t.Fatalf("cold FindReferences derived %d trees, want <= 4", derived)
	}

	// Once warmed into ObjectStore, even MaxColdDeriveDirs=1 serves full results
	// from a brand-new cold-RAM Manager with zero cold derivations consumed!
	if err := coldMgr.Backfill(ctx, []string{c1.Id}, []string{SymbolsName}); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	warmRestartMgr, err := NewDefaultManager(Config{
		Objects: repo.objects,
		Commits: repo.commits,
		Trees:   treestore.New(repo.objects),
	})
	if err != nil {
		t.Fatalf("NewDefaultManager restart: %v", err)
	}
	warmRes, err := warmRestartMgr.QuerySymbols(ctx, SymbolQueryOptions{
		CommitID:          c1.Id,
		PathPrefixes:      []string{"/acme"},
		Query:             "SharedHelper",
		MaxResults:        50,
		MaxColdDeriveDirs: 1,
	})
	if err != nil {
		t.Fatalf("warm QuerySymbols: %v", err)
	}
	if warmRes.Truncated {
		t.Fatalf("warm QuerySymbols unexpectedly truncated: %+v", warmRes)
	}
	if len(warmRes.Symbols) != 20 {
		t.Fatalf("warm QuerySymbols found %d symbols, want 20", len(warmRes.Symbols))
	}
	if derived := warmRestartMgr.Stats().TreeDerivations; derived != 0 {
		t.Fatalf("warm QuerySymbols derived %d trees, want 0", derived)
	}
}

func TestGetFsnodeColdDoesNotDeriveUnrelatedAccounts(t *testing.T) {
	ctx := context.Background()
	repo := newTestRepo()
	c1 := commitFilesWithBlobs(t, ctx, repo, "", map[string]string{
		"/acme/app/main.go":        "package main\n",
		"/other/big/a/b/c/file.go": "package c\n",
	})

	mgr, err := NewDefaultManager(Config{
		Objects: repo.objects,
		Commits: repo.commits,
		Trees:   treestore.New(repo.objects),
	})
	if err != nil {
		t.Fatalf("NewDefaultManager: %v", err)
	}

	summary, err := mgr.GetFsnode(ctx, c1.Id, "/acme/app")
	if err != nil {
		t.Fatalf("GetFsnode(/acme/app): %v", err)
	}
	if summary.TotalFiles != 1 || summary.TotalDirs != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	// Only /acme/app (1 tree node) should be derived, not /, /acme, or /other/big/a/b/c!
	if got := mgr.Stats().TreeDerivations; got != 1 {
		t.Fatalf("GetFsnode(/acme/app) derived %d trees, want 1", got)
	}
}
