package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type sliceAwareRefMCP struct {
	*fakeChangesetMCP
	globalCommit  string
	accountCommit string
	getRefReqs    []*corev1.GetRefRequest
	dirEntries    map[string]map[string][]*corev1.TreeEntry // commitID -> path -> entries
}

func (f *sliceAwareRefMCP) GetRef(_ context.Context, req *corev1.GetRefRequest) (*corev1.Ref, error) {
	f.getRefReqs = append(f.getRefReqs, req)
	if req.GetSlice().GetAccount() == "arvoredo" && req.GetSlice().GetSlice() == "showcase" {
		return &corev1.Ref{
			Name:     "refs/accounts/arvoredo/main",
			CommitId: f.accountCommit,
		}, nil
	}
	return &corev1.Ref{
		Name:     "refs/global/main",
		CommitId: f.globalCommit,
	}, nil
}

func (f *sliceAwareRefMCP) ListDirectory(_ context.Context, req *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	if byPath, ok := f.dirEntries[req.GetCommitId()]; ok {
		return &corev1.ListDirectoryResponse{Entries: byPath[req.GetPath()]}, nil
	}
	return &corev1.ListDirectoryResponse{}, nil
}

func TestMCPToolsPassSliceToGetRefForPerAccountRefs(t *testing.T) {
	base := newFakeChangesetMCP()
	base.includedPaths = []string{"/arvoredo/showcase"}
	base.commitFiles["commit-arvoredo"] = map[string][]byte{
		"/arvoredo/showcase/README.md": []byte("# Arvoredo Showcase\n"),
	}
	f := &sliceAwareRefMCP{
		fakeChangesetMCP: base,
		globalCommit:     "commit-global-empty",
		accountCommit:    "commit-arvoredo",
		dirEntries: map[string]map[string][]*corev1.TreeEntry{
			"commit-arvoredo": {
				"/arvoredo/showcase": {
					{Name: "README.md", Path: "/arvoredo/showcase/README.md", Kind: corev1.EntryKind_ENTRY_KIND_FILE, Size: 20},
				},
			},
		},
	}

	b := NewBackend(BackendDeps{
		Slices:            f,
		Repo:              f,
		Changesets:        f,
		Checks:            f,
		DefaultSlice:      "arvoredo/showcase",
		ResolveSliceRef:   base.backend().deps.ResolveSliceRef,
		FetchSingle:       base.backend().deps.FetchSingle,
		FetchSingleAtTree: base.backend().deps.FetchSingleAtTree,
		UploadEdits:       base.backend().deps.UploadEdits,
		WebResourceURL:    base.backend().deps.WebResourceURL,
	})

	ctx := context.Background()

	// 1. read_file resolves commit from per-account ref, not refs/global/main.
	readRaw, err := json.Marshal(map[string]any{
		"slice": "arvoredo/showcase",
		"path":  "README.md",
	})
	if err != nil {
		t.Fatal(err)
	}
	readOut, err := b.readFile(ctx, readRaw)
	if err != nil {
		t.Fatalf("readFile: %v", err)
	}
	readMap, ok := readOut.(map[string]any)
	if !ok {
		t.Fatalf("readFile output = %T", readOut)
	}
	if readMap["commit"] != "commit-arvoredo" {
		t.Fatalf("readFile commit = %v, want commit-arvoredo", readMap["commit"])
	}
	if readMap["content"] != "# Arvoredo Showcase\n" {
		t.Fatalf("readFile content = %q, want Arvoredo Showcase", readMap["content"])
	}

	// 2. list_directory resolves commit from per-account ref and lists files.
	listRaw, err := json.Marshal(map[string]any{
		"slice": "arvoredo/showcase",
	})
	if err != nil {
		t.Fatal(err)
	}
	listOut, err := b.listDirectory(ctx, listRaw)
	if err != nil {
		t.Fatalf("listDirectory: %v", err)
	}
	listMap := listOut.(map[string]any)
	entries, ok := listMap["entries"].([]map[string]any)
	if !ok || len(entries) != 1 || entries[0]["path"] != "/arvoredo/showcase/README.md" {
		t.Fatalf("listDirectory entries = %#v, want [/arvoredo/showcase/README.md]", listMap["entries"])
	}

	// 3. create_changeset bases on per-account ref head and leaves TargetRef unset for server resolution.
	createRaw, err := json.Marshal(map[string]any{
		"slice": "arvoredo/showcase",
		"title": "update readme",
		"edits": []map[string]any{
			{"op": "write", "path": "README.md", "content": "# Updated\n"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.createChangeset(ctx, createRaw); err != nil {
		t.Fatalf("createChangeset: %v", err)
	}
	if len(base.createCalls) != 1 {
		t.Fatalf("createCalls = %d, want 1", len(base.createCalls))
	}
	if got := base.createCalls[0].GetBaseCommitId(); got != "commit-arvoredo" {
		t.Fatalf("CreateChangeset BaseCommitId = %q, want commit-arvoredo", got)
	}
	if got := base.createCalls[0].GetTargetRef(); got != "" {
		t.Fatalf("CreateChangeset TargetRef = %q, want empty (server-resolved)", got)
	}

	// Verify every GetRef call carried the target slice.
	if len(f.getRefReqs) < 3 {
		t.Fatalf("expected at least 3 GetRef calls, got %d", len(f.getRefReqs))
	}
	for i, req := range f.getRefReqs {
		if req.GetSlice().GetAccount() != "arvoredo" || req.GetSlice().GetSlice() != "showcase" {
			t.Fatalf("GetRef call #%d missing slice ref: %+v", i, req)
		}
	}
}
