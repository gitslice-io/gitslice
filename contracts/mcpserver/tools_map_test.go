package mcpserver

import (
	"context"
	"encoding/json"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// fakeTreeRepo simulates a multi-commit repository supporting ReadTrees,
// ListDirectory, and ReadFile for deterministic MCP tool tests.
type fakeTreeRepo struct {
	headID          string
	commits         map[string]map[string][]byte // commitID -> repoPath -> content
	sizes           map[string]map[string]int64  // optional size override for large-file tests
	unimplReadTrees bool
	readTreesCalls  int
	readFileCalls   atomic.Int64
	includedPaths   []string
}

func (f *fakeTreeRepo) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	inc := f.includedPaths
	if len(inc) == 0 {
		inc = []string{"/acme/app"}
	}
	return &corev1.Slice{
		Ref:        req.GetRef(),
		Definition: &corev1.SliceDefinition{IncludedPaths: inc},
	}, nil
}

func (f *fakeTreeRepo) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{CommitId: f.headID}, nil
}

func (f *fakeTreeRepo) commitFiles(commitID string) (string, map[string][]byte, error) {
	if commitID == "" {
		commitID = f.headID
	}
	files, ok := f.commits[commitID]
	if !ok {
		return "", nil, grpcstatus.Errorf(codes.NotFound, "commit not found: %s", commitID)
	}
	return commitID, files, nil
}

func (f *fakeTreeRepo) directEntries(commitID string, files map[string][]byte, dir string) ([]*corev1.TreeEntry, bool) {
	dir = cleanRepoPath(dir)
	if _, isFile := files[dir]; isFile {
		return nil, false
	}
	dirs := make(map[string]struct{})
	var entries []*corev1.TreeEntry
	for p, data := range files {
		cp := cleanRepoPath(p)
		if !repoPathContains(dir, cp) || cp == dir {
			continue
		}
		rel := relativeToRoot(dir, cp)
		if idx := strings.Index(rel, "/"); idx >= 0 {
			childDir := path.Join(dir, rel[:idx])
			dirs[childDir] = struct{}{}
			continue
		}
		sz := int64(len(data))
		if f.sizes != nil && f.sizes[commitID] != nil {
			if override, ok := f.sizes[commitID][cp]; ok {
				sz = override
			}
		}
		entries = append(entries, &corev1.TreeEntry{
			Path: cp,
			Name: path.Base(cp),
			Kind: corev1.EntryKind_ENTRY_KIND_FILE,
			Size: sz,
		})
	}
	for d := range dirs {
		entries = append(entries, &corev1.TreeEntry{
			Path: d,
			Name: path.Base(d),
			Kind: corev1.EntryKind_ENTRY_KIND_DIRECTORY,
		})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].GetPath() < entries[j].GetPath() })
	return entries, true
}

func (f *fakeTreeRepo) ReadTrees(_ context.Context, req *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	f.readTreesCalls++
	if f.unimplReadTrees {
		return nil, grpcstatus.Error(codes.Unimplemented, "ReadTrees not implemented")
	}
	commitID, files, err := f.commitFiles(req.GetCommitId())
	if err != nil {
		return nil, err
	}
	root := cleanRepoPath(req.GetPath())
	if _, isFile := files[root]; isFile {
		return nil, grpcstatus.Error(codes.FailedPrecondition, "not a directory")
	}
	maxDepth := int(req.GetMaxDepth())
	maxNodes := int(req.GetMaxNodes())
	if maxNodes <= 0 {
		maxNodes = 256
	}
	type item struct {
		p string
		d int
	}
	queue := []item{{p: root, d: 0}}
	var snaps []*corev1.TreeSnapshot
	truncated := false
	for len(queue) > 0 {
		if len(snaps) >= maxNodes {
			truncated = true
			break
		}
		cur := queue[0]
		queue = queue[1:]
		entries, ok := f.directEntries(commitID, files, cur.p)
		if !ok {
			continue
		}
		snaps = append(snaps, &corev1.TreeSnapshot{
			Path:    cur.p,
			Entries: entries,
		})
		if cur.d < maxDepth {
			for _, e := range entries {
				if e.GetKind() == corev1.EntryKind_ENTRY_KIND_DIRECTORY {
					queue = append(queue, item{p: e.GetPath(), d: cur.d + 1})
				}
			}
		}
	}
	return &corev1.ReadTreesResponse{
		CommitId:  commitID,
		Trees:     snaps,
		Truncated: truncated,
	}, nil
}

func (f *fakeTreeRepo) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	commitID, files, err := f.commitFiles(req.GetCommitId())
	if err != nil {
		return nil, err
	}
	entries, ok := f.directEntries(commitID, files, req.GetPath())
	if !ok {
		return nil, grpcstatus.Error(codes.FailedPrecondition, "not a directory")
	}
	return &corev1.ListDirectoryResponse{Entries: entries}, nil
}

func (f *fakeTreeRepo) ListCommits(_ context.Context, _ *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error) {
	return &corev1.ListCommitsResponse{}, nil
}

func (f *fakeTreeRepo) BlameFile(_ context.Context, _ *corev1.BlameFileRequest) (*corev1.BlameFileResponse, error) {
	return &corev1.BlameFileResponse{}, nil
}

func (f *fakeTreeRepo) fetchSingle(_ context.Context, _ *corev1.SliceRef, commitID, p string) ([]byte, bool, error) {
	f.readFileCalls.Add(1)
	_, files, err := f.commitFiles(commitID)
	if err != nil {
		return nil, false, err
	}
	data, ok := files[cleanRepoPath(p)]
	return data, ok, nil
}

func newCodeIntelTestBackend(repo *fakeTreeRepo) *Backend {
	return NewBackend(BackendDeps{
		Slices:       repo,
		Repo:         repo,
		DefaultSlice: "acme/app",
		ResolveSliceRef: func(_ context.Context, _ string) (*corev1.SliceRef, error) {
			return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
		},
		FetchSingle: repo.fetchSingle,
	})
}

func TestCodebaseMap_StructuredStatsGuidesAndDepthBounds(t *testing.T) {
	repo := &fakeTreeRepo{
		headID: "c2",
		commits: map[string]map[string][]byte{
			"c1": {
				"/acme/app/README.md": []byte("# v1\n"),
				"/acme/app/main.go":   []byte("package main\n"),
			},
			"c2": {
				"/acme/app/AGENTS.md":                  []byte("# Agents\n"),
				"/acme/app/CLAUDE.md":                  []byte("# Claude\n"),
				"/acme/app/.gitslice/automations.yaml": []byte("version: 1\n"),
				"/acme/app/main.go":                    []byte("package main\nfunc main() {}\n"),
				"/acme/app/pkg/auth/auth.go":           []byte("package auth\n"),
				"/acme/app/pkg/auth/README.md":         []byte("# Auth\n"),
				"/acme/app/web/App.tsx":                []byte("export function App() {}\n"),
				"/acme/app/a/b/c/d/deep.py":            []byte("def deep(): pass\n"),
			},
		},
	}
	b := newCodeIntelTestBackend(repo)

	raw, err := b.codebaseMap(context.Background(), json.RawMessage(`{"max_depth":2}`))
	if err != nil {
		t.Fatalf("codebaseMap: %v", err)
	}
	out := raw.(map[string]any)
	if out["commit_id"] != "c2" {
		t.Fatalf("commit_id = %v, want c2", out["commit_id"])
	}
	if out["deeper_dirs"].(int) == 0 {
		t.Fatalf("expected deeper_dirs > 0 at max_depth=2, got %+v", out)
	}
	guides := out["guide_files"].([]string)
	wantGuides := map[string]bool{
		"/acme/app/AGENTS.md":                  true,
		"/acme/app/CLAUDE.md":                  true,
		"/acme/app/.gitslice/automations.yaml": true,
		"/acme/app/pkg/auth/README.md":         true,
	}
	for wg := range wantGuides {
		found := false
		for _, g := range guides {
			if g == wg {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing guide file %s in %v", wg, guides)
		}
	}
	langs := out["languages"].(map[string]int)
	if langs["Go"] != 2 || langs["TypeScript"] != 1 {
		t.Fatalf("languages = %+v, want Go=2 TypeScript=1", langs)
	}
	// Root directory summary should surface .gitslice/automations.yaml alongside AGENTS.md and CLAUDE.md.
	dirs := out["directories"].([]map[string]any)
	var rootGuides []string
	for _, d := range dirs {
		if d["path"] == "/acme/app" {
			rootGuides = d["guide_files"].([]string)
		}
	}
	if len(rootGuides) != 3 {
		t.Fatalf("root guide_files = %v, want AGENTS.md, CLAUDE.md, .gitslice/automations.yaml", rootGuides)
	}

	// Pinning an older commit returns exact c1 snapshot.
	oldRaw, err := b.codebaseMap(context.Background(), json.RawMessage(`{"commit":"c1"}`))
	if err != nil {
		t.Fatalf("codebaseMap(c1): %v", err)
	}
	oldOut := oldRaw.(map[string]any)
	if oldOut["commit_id"] != "c1" || oldOut["total_files"].(int) != 2 {
		t.Fatalf("c1 map = %+v, want commit_id=c1 total_files=2", oldOut)
	}

	// max_entries caps returned directories and marks truncated.
	cappedRaw, err := b.codebaseMap(context.Background(), json.RawMessage(`{"max_entries":2}`))
	if err != nil {
		t.Fatalf("codebaseMap(max_entries=2): %v", err)
	}
	cappedOut := cappedRaw.(map[string]any)
	if cappedOut["total_directories"].(int) != 2 || cappedOut["truncated"] != true {
		t.Fatalf("capped map = %+v, want total_directories=2 truncated=true", cappedOut)
	}

	// Path traversal escaping slice is rejected.
	if _, err := b.codebaseMap(context.Background(), json.RawMessage(`{"path":"../../etc"}`)); err == nil {
		t.Fatal("expected path traversal error")
	}

	// Fallback to ListDirectory when ReadTrees is Unimplemented.
	repo.unimplReadTrees = true
	fbRaw, err := b.codebaseMap(context.Background(), json.RawMessage(`{"commit":"c1"}`))
	if err != nil {
		t.Fatalf("codebaseMap fallback: %v", err)
	}
	if fbRaw.(map[string]any)["total_files"].(int) != 2 {
		t.Fatalf("fallback map = %+v", fbRaw)
	}
}

type fakeDirectoryStatsIndex struct {
	stats map[string]*DirectoryStatsSummary
	calls atomic.Int64
}

func (f *fakeDirectoryStatsIndex) SupportsCommit(commitID string) bool {
	return commitID != ""
}

func (f *fakeDirectoryStatsIndex) GetDirectoryStats(_ context.Context, _ *corev1.SliceRef, _ string, dirPath string) (*DirectoryStatsSummary, error) {
	f.calls.Add(1)
	return f.stats[cleanRepoPath(dirPath)], nil
}

func TestCodebaseMap_DirectoryStatsO1ExactTotals(t *testing.T) {
	repo := &fakeTreeRepo{
		headID: "c2",
		commits: map[string]map[string][]byte{
			"c2": {
				"/acme/app/README.md":         []byte("# Root\n"),
				"/acme/app/a/b/c/d/deep.go":   []byte("package d\n"),
				"/acme/app/a/b/c/d/deep2.go":  []byte("package d\n"),
				"/acme/app/pkg/auth/token.go": []byte("package auth\n"),
			},
		},
	}
	statsIdx := &fakeDirectoryStatsIndex{
		stats: map[string]*DirectoryStatsSummary{
			"/acme/app": {
				DirectFiles: 1,
				DirectDirs:  2,
				TotalFiles:  1000000,
				TotalDirs:   50000,
				TotalBytes:  9876543210,
			},
		},
	}
	b := NewBackend(BackendDeps{
		Slices:         repo,
		Repo:           repo,
		DirectoryStats: statsIdx,
		DefaultSlice:   "acme/app",
		ResolveSliceRef: func(_ context.Context, _ string) (*corev1.SliceRef, error) {
			return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
		},
		FetchSingle: repo.fetchSingle,
	})

	// max_depth=0 walks only /acme/app itself, yet DirectoryStats supplies exact O(1) recursive totals.
	raw, err := b.codebaseMap(context.Background(), json.RawMessage(`{"max_depth":0}`))
	if err != nil {
		t.Fatalf("codebaseMap: %v", err)
	}
	out := raw.(map[string]any)
	if out["stats_source"] != "fsnodes" {
		t.Fatalf("stats_source = %v, want fsnodes", out["stats_source"])
	}
	if out["total_files"].(int) != 1000000 {
		t.Fatalf("total_files = %v, want 1000000", out["total_files"])
	}
	if out["total_directories"].(int) != 50001 {
		t.Fatalf("total_directories = %v, want 50001 (root + 50000 subdirs)", out["total_directories"])
	}
	if out["total_bytes"].(int64) != 9876543210 {
		t.Fatalf("total_bytes = %v, want 9876543210", out["total_bytes"])
	}
	if out["returned_directories"].(int) != 1 {
		t.Fatalf("returned_directories = %v, want 1", out["returned_directories"])
	}
	dirs := out["directories"].([]map[string]any)
	if len(dirs) != 1 || dirs[0]["recursive_files"].(int64) != 1000000 || dirs[0]["recursive_dirs"].(int64) != 50000 || dirs[0]["recursive_bytes"].(int64) != 9876543210 {
		t.Fatalf("unexpected directory item: %+v", dirs)
	}
	if statsIdx.calls.Load() != 1 {
		t.Fatalf("DirectoryStats calls = %d, want 1", statsIdx.calls.Load())
	}
}
