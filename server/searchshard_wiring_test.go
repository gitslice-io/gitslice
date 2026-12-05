package server

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/mcpserver"
	"gitslice.io/gitslice/internal/metrics"
	"gitslice.io/gitslice/internal/searchshard"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/service"
)

type memCommitLookup struct {
	commits map[string]*corev1.Commit
}

func (m *memCommitLookup) GetCommit(_ context.Context, commitID string) (*corev1.Commit, error) {
	c, ok := m.commits[commitID]
	if !ok {
		return nil, context.Canceled
	}
	return c, nil
}

func TestSearchShardMCPAdaptersAndPrometheusMetrics(t *testing.T) {
	ctx := context.Background()
	objStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}
	trees := treestore.New(objStore)
	commits := &memCommitLookup{commits: make(map[string]*corev1.Commit)}

	makeCommit := func(parentID string, files map[string]string) *corev1.Commit {
		t.Helper()
		baseTree := treestore.EmptyRootID()
		var parents []string
		if parentID != "" {
			baseTree = commits.commits[parentID].RootTreeId
			parents = []string{parentID}
		}
		edits := make([]treestore.FileEdit, 0, len(files))
		for p, body := range files {
			raw := []byte(body)
			hash := objectid.RawContentHash(raw)
			if err := objStore.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(raw)); err != nil {
				t.Fatalf("put blob %s: %v", p, err)
			}
			edits = append(edits, treestore.FileEdit{
				Op:   "upsert",
				Path: p,
				File: &treestore.FileEntry{
					Path:        p,
					BlobID:      objectid.BlobID(raw),
					ContentHash: hash,
					Mode:        0o100644,
					Size:        int64(len(raw)),
				},
			})
		}
		rootID, err := trees.ApplyEdits(ctx, baseTree, edits)
		if err != nil {
			t.Fatalf("ApplyEdits: %v", err)
		}
		cid := objectid.CommitID(objectid.CommitObject{
			ParentIDs:  parents,
			RootTreeID: rootID,
			Author:     "server-test",
			Message:    "wiring",
			CreatedAt:  time.Now().UTC(),
		})
		c := &corev1.Commit{Id: cid, ParentIds: parents, RootTreeId: rootID}
		commits.commits[cid] = c
		return c
	}

	c1 := makeCommit("", map[string]string{
		"/acme/api/auth.go": "package api\n\nfunc VerifySessionToken(tok string) bool {\n\treturn tok != \"\"\n}\n",
	})
	c2 := makeCommit(c1.Id, map[string]string{
		"/acme/api/caller.go": "package api\n\nfunc HandleLogin(tok string) bool {\n\treturn VerifySessionToken(tok)\n}\n",
	})

	searchSvc, err := searchshard.NewService(searchshard.ServiceConfig{
		Objects: objStore,
		Commits: commits,
		Trees:   trees,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	// Index only c1; when global is cold, searchIndexerAdapter indexes the
	// changed scope ("acme") first and then seeds the unified global manifest.
	if searchSvc.HasScopeManifest(ctx, "") || searchSvc.HasScopeManifest(ctx, "acme") {
		t.Fatalf("expected no manifests before IndexCommit")
	}
	if err := (searchIndexerAdapter{svc: searchSvc}).IndexCommit(ctx, c1.Id); err != nil {
		t.Fatalf("IndexCommit(c1): %v", err)
	}
	if !searchSvc.HasScopeManifest(ctx, "acme") {
		t.Fatalf("expected changed scope manifest 'acme' to be published during cold global seed")
	}
	if !searchSvc.HasScopeManifest(ctx, "") {
		t.Fatalf("expected unified global manifest to be published after IndexCommit")
	}

	deps := hostedMCPDeps(&service.Handlers{
		Repository: &service.RepositoryService{
			SearchIndex: searchSvc,
		},
	}, "https://gitslice.io")

	if deps.CodeSearchIndex == nil || deps.SymbolIndex == nil {
		t.Fatalf("expected CodeSearchIndex and SymbolIndex to be wired in hostedMCPDeps")
	}
	if !deps.CodeSearchIndex.SupportsCommit(c2.Id) || !deps.SymbolIndex.SupportsCommit(c2.Id) {
		t.Fatalf("expected adapters to support sha256 commit %s", c2.Id)
	}

	// SearchCode at unindexed c2 finds both base shard auth.go and delta caller.go!
	codeRes, used, err := deps.CodeSearchIndex.SearchCode(ctx, mcpserver.CodeSearchIndexOptions{
		CommitID:      c2.Id,
		PathPrefixes:  []string{"/acme/api"},
		Query:         "VerifySessionToken",
		CaseSensitive: true,
		MaxResults:    20,
	})
	if err != nil || !used || len(codeRes.Matches) != 2 {
		t.Fatalf("SearchCode at c2: used=%v err=%v res=%+v", used, err, codeRes)
	}
	if codeRes.Matches[0].Path != "/acme/api/auth.go" || codeRes.Matches[1].Path != "/acme/api/caller.go" {
		t.Fatalf("unexpected match paths: %+v", codeRes.Matches)
	}

	// FindReferences at unindexed c2 finds both declaration in base shard and call in delta!
	refRes, err := deps.SymbolIndex.FindReferences(ctx, mcpserver.SymbolIndexRefOptions{
		CommitID:      c2.Id,
		PathPrefixes:  []string{"/acme/api"},
		Symbol:        "VerifySessionToken",
		CaseSensitive: true,
		MaxResults:    20,
	})
	if err != nil || len(refRes.References) != 2 {
		t.Fatalf("FindReferences at c2: err=%v res=%+v", err, refRes)
	}
	if refRes.IndexSource != "searchshard" {
		t.Fatalf("expected FindReferences IndexSource=searchshard, got %q", refRes.IndexSource)
	}

	// Confirm Prometheus registry exposes gitslice_searchshard_* metrics.
	var promBuf bytes.Buffer
	metrics.WritePrometheus(&promBuf)
	promOut := promBuf.String()
	for _, metricName := range []string{
		"gitslice_searchshard_queries_total",
		"gitslice_searchshard_range_reads_total",
		"gitslice_searchshard_index_commits_total",
	} {
		if !strings.Contains(promOut, metricName) {
			t.Fatalf("expected Prometheus output to contain %s", metricName)
		}
	}
}
