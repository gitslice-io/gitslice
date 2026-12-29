package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type fakeChangesetMCP struct {
	includedPaths []string
	headCommit    string
	commitFiles   map[string]map[string][]byte // commitID -> path -> data
	treeFiles     map[string]map[string][]byte // rootTreeID -> path -> data
	changesets    map[string]*corev1.Changeset
	openList      []*corev1.Changeset
	checkVerdicts map[string][]*corev1.CheckVerdict // changesetID -> verdicts

	createCalls   []*corev1.CreateChangesetRequest
	updateCalls   []*corev1.UpdateChangesetRequest
	submitCalls   []*corev1.SubmitChangesetRequest
	uploadedBlobs map[string][]byte // contentHash -> data
	submitResp    *corev1.SubmitChangesetResponse
	submitErr     error
	nextPSNum     int64
}

func newFakeChangesetMCP() *fakeChangesetMCP {
	return &fakeChangesetMCP{
		includedPaths: []string{"/acme/app"},
		headCommit:    "commit-head",
		commitFiles:   map[string]map[string][]byte{},
		treeFiles:     map[string]map[string][]byte{},
		changesets:    map[string]*corev1.Changeset{},
		checkVerdicts: map[string][]*corev1.CheckVerdict{},
		uploadedBlobs: map[string][]byte{},
		nextPSNum:     2,
	}
}

func (f *fakeChangesetMCP) backend() *Backend {
	return NewBackend(BackendDeps{
		Slices:       f,
		Repo:         f,
		Changesets:   f,
		Checks:       f,
		DefaultSlice: "acme/app",
		ResolveSliceRef: func(_ context.Context, value string) (*corev1.SliceRef, error) {
			acct, sl, ok := strings.Cut(strings.TrimSpace(value), "/")
			if !ok {
				return nil, newUserError("invalid_slice", "bad slice "+value, "")
			}
			return &corev1.SliceRef{Account: acct, Slice: sl}, nil
		},
		FetchSingle: func(_ context.Context, _ *corev1.SliceRef, commitID, p string) ([]byte, bool, error) {
			if m, ok := f.commitFiles[commitID]; ok {
				if data, exists := m[p]; exists {
					return append([]byte(nil), data...), true, nil
				}
			}
			return nil, false, nil
		},
		FetchSingleAtTree: func(_ context.Context, _ *corev1.SliceRef, commitID, rootTreeID, p string) ([]byte, bool, error) {
			if rootTreeID != "" {
				if m, ok := f.treeFiles[rootTreeID]; ok {
					if data, exists := m[p]; exists {
						return append([]byte(nil), data...), true, nil
					}
					return nil, false, nil
				}
			}
			if m, ok := f.commitFiles[commitID]; ok {
				if data, exists := m[p]; exists {
					return append([]byte(nil), data...), true, nil
				}
			}
			return nil, false, nil
		},
		UploadEdits: func(_ context.Context, _ *corev1.SliceRef, edits []*corev1.FileEdit, byHash map[string][]byte) error {
			for h, data := range byHash {
				f.uploadedBlobs[h] = append([]byte(nil), data...)
			}
			for _, e := range edits {
				if e.GetContentHash() != "" && e.GetBlobId() == "" {
					e.BlobId = "blob-" + e.GetContentHash()[:8]
				}
			}
			return nil
		},
		WebResourceURL: func(p string) string {
			return "https://gitslice.io/" + strings.TrimLeft(p, "/")
		},
	})
}

func (f *fakeChangesetMCP) ResolveSlice(_ context.Context, req *corev1.ResolveSliceRequest) (*corev1.Slice, error) {
	return &corev1.Slice{
		Ref: req.GetRef(),
		Definition: &corev1.SliceDefinition{
			IncludedPaths: f.includedPaths,
		},
	}, nil
}

func (f *fakeChangesetMCP) GetRef(_ context.Context, _ *corev1.GetRefRequest) (*corev1.Ref, error) {
	return &corev1.Ref{CommitId: f.headCommit}, nil
}
func (f *fakeChangesetMCP) ListDirectory(_ context.Context, _ *corev1.ListDirectoryRequest) (*corev1.ListDirectoryResponse, error) {
	return &corev1.ListDirectoryResponse{}, nil
}
func (f *fakeChangesetMCP) ReadTrees(_ context.Context, _ *corev1.ReadTreesRequest) (*corev1.ReadTreesResponse, error) {
	return &corev1.ReadTreesResponse{}, nil
}
func (f *fakeChangesetMCP) ListCommits(_ context.Context, _ *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error) {
	return &corev1.ListCommitsResponse{}, nil
}
func (f *fakeChangesetMCP) BlameFile(_ context.Context, _ *corev1.BlameFileRequest) (*corev1.BlameFileResponse, error) {
	return &corev1.BlameFileResponse{}, nil
}

func (f *fakeChangesetMCP) CreateChangeset(_ context.Context, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	f.createCalls = append(f.createCalls, req)
	cs := &corev1.Changeset{
		Id:                "cs_created12345",
		AuthoringSlice:    req.GetAuthoringSlice(),
		BaseCommitId:      req.GetBaseCommitId(),
		Title:             req.GetTitle(),
		Description:       req.GetDescription(),
		StackId:           req.GetStackId(),
		ParentChangesetId: req.GetParentChangesetId(),
		Status:            "draft",
	}
	f.changesets[cs.Id] = cs
	return cs, nil
}

func (f *fakeChangesetMCP) UpdateChangeset(_ context.Context, req *corev1.UpdateChangesetRequest) (*corev1.Patchset, error) {
	f.updateCalls = append(f.updateCalls, req)
	changed := make([]string, 0, len(req.GetFileEdits()))
	seen := map[string]bool{}
	for _, e := range req.GetFileEdits() {
		if e.GetPath() != "" && !seen[e.GetPath()] {
			seen[e.GetPath()] = true
			changed = append(changed, e.GetPath())
		}
		if e.GetOldPath() != "" && e.GetOp() == "rename" && !seen[e.GetOldPath()] {
			seen[e.GetOldPath()] = true
			changed = append(changed, e.GetOldPath())
		}
	}
	num := f.nextPSNum
	if len(f.createCalls) > 0 && req.GetExpectedCurrentPatchsetId() == "" {
		num = 1
	} else {
		f.nextPSNum++
	}
	return &corev1.Patchset{
		Id:           "ps_new",
		Number:       num,
		BaseCommitId: req.GetBaseCommitId(),
		ChangedPaths: changed,
		FileEdits:    req.GetFileEdits(),
	}, nil
}

func (f *fakeChangesetMCP) AbandonChangeset(_ context.Context, _ *corev1.AbandonChangesetRequest) (*corev1.Empty, error) {
	return &corev1.Empty{}, nil
}

func (f *fakeChangesetMCP) GetChangeset(_ context.Context, req *corev1.GetChangesetRequest) (*corev1.Changeset, error) {
	if cs, ok := f.changesets[req.GetChangesetId()]; ok {
		return cs, nil
	}
	return nil, grpcstatus.Errorf(codes.NotFound, "changeset %s not found", req.GetChangesetId())
}

func (f *fakeChangesetMCP) ListChangesets(_ context.Context, _ *corev1.ListChangesetsRequest) (*corev1.ListChangesetsResponse, error) {
	return &corev1.ListChangesetsResponse{Changesets: f.openList}, nil
}

func (f *fakeChangesetMCP) SubmitChangeset(_ context.Context, req *corev1.SubmitChangesetRequest) (*corev1.SubmitChangesetResponse, error) {
	f.submitCalls = append(f.submitCalls, req)
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	if f.submitResp != nil {
		return f.submitResp, nil
	}
	return &corev1.SubmitChangesetResponse{Status: "submitted", CommitId: "commit-landed"}, nil
}

func (f *fakeChangesetMCP) ListChecks(_ context.Context, req *corev1.ListChecksRequest) (*corev1.ListChecksResponse, error) {
	return &corev1.ListChecksResponse{Checks: f.checkVerdicts[req.GetChangesetId()]}, nil
}
func (f *fakeChangesetMCP) GetCheckEvidenceLog(_ context.Context, _ *corev1.GetCheckEvidenceLogRequest) (*corev1.GetCheckEvidenceLogResponse, error) {
	return &corev1.GetCheckEvidenceLogResponse{}, nil
}

func mustMarshalArgs(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return b
}

func requireUserErrCode(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error code %q, got nil", wantCode)
	}
	var uerr *UserError
	if !errors.As(err, &uerr) {
		t.Fatalf("expected *UserError(%q), got %T: %v", wantCode, err, err)
	}
	if uerr.Code != wantCode {
		t.Fatalf("error code = %q, want %q (message: %s)", uerr.Code, wantCode, uerr.Message)
	}
}

func TestCreateChangesetPatch_UniqueAndOrderedReplacements(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-head"] = map[string][]byte{
		"/acme/app/main.go": []byte("package main\n\nconst version = \"v1\"\nfunc main() { println(version) }\n"),
	}
	b := f.backend()

	raw := mustMarshalArgs(t, map[string]any{
		"title": "Bump version with patch",
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": "main.go",
				"replacements": []map[string]any{
					{"old_text": `const version = "v1"`, "new_text": `const version = "v2"`},
					{"old_text": `"v2"` + "\nfunc main()", "new_text": `"v2.1"` + "\nfunc main()"},
				},
			},
		},
	})
	res, err := b.createChangeset(context.Background(), raw)
	if err != nil {
		t.Fatalf("createChangeset patch failed: %v", err)
	}
	out := res.(map[string]any)
	if out["patchset"] != int64(1) || out["patchset_id"] != "ps_new" {
		t.Fatalf("unexpected create output: %+v", out)
	}
	if len(f.updateCalls) != 1 || len(f.updateCalls[0].GetFileEdits()) != 1 {
		t.Fatalf("expected 1 update call with 1 edit, got %+v", f.updateCalls)
	}
	edit := f.updateCalls[0].GetFileEdits()[0]
	if edit.GetOp() != "upsert" || edit.GetPath() != "/acme/app/main.go" {
		t.Fatalf("unexpected edit: %+v", edit)
	}
	gotContent := string(f.uploadedBlobs[edit.GetContentHash()])
	wantContent := "package main\n\nconst version = \"v2.1\"\nfunc main() { println(version) }\n"
	if gotContent != wantContent {
		t.Fatalf("patched content =\n%q\nwant\n%q", gotContent, wantContent)
	}
}

func TestCreateChangesetPatch_MultiMatchAndReplaceAll(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-head"] = map[string][]byte{
		"/acme/app/notes.txt": []byte("foo bar\nfoo baz\n"),
	}
	b := f.backend()

	// Without replace_all: fails closed with patch_ambiguous and zero server calls.
	ambigRaw := mustMarshalArgs(t, map[string]any{
		"title": "Ambiguous patch",
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": "notes.txt",
				"replacements": []map[string]any{
					{"old_text": "foo", "new_text": "qux"},
				},
			},
		},
	})
	_, err := b.createChangeset(context.Background(), ambigRaw)
	requireUserErrCode(t, err, "patch_ambiguous")
	if len(f.createCalls) != 0 || len(f.uploadedBlobs) != 0 {
		t.Fatalf("ambiguous patch must not mutate server state: creates=%d blobs=%d", len(f.createCalls), len(f.uploadedBlobs))
	}

	// With replace_all: succeeds and replaces every occurrence.
	allRaw := mustMarshalArgs(t, map[string]any{
		"title": "Replace all patch",
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": "notes.txt",
				"replacements": []map[string]any{
					{"old_text": "foo", "new_text": "qux", "replace_all": true},
				},
			},
		},
	})
	if _, err := b.createChangeset(context.Background(), allRaw); err != nil {
		t.Fatalf("replace_all patch failed: %v", err)
	}
	edit := f.updateCalls[0].GetFileEdits()[0]
	if got := string(f.uploadedBlobs[edit.GetContentHash()]); got != "qux bar\nqux baz\n" {
		t.Fatalf("replace_all result = %q, want %q", got, "qux bar\nqux baz\n")
	}
}

func TestCreateChangesetPatch_FailClosedErrors(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-head"] = map[string][]byte{
		"/acme/app/a.txt":  []byte("hello world\n"),
		"/acme/app/bin.so": {0x7f, 'E', 'L', 'F', 0x00, 0x02},
	}
	b := f.backend()

	cases := []struct {
		name     string
		edit     map[string]any
		wantCode string
	}{
		{
			name:     "not found substring",
			edit:     map[string]any{"op": "patch", "path": "a.txt", "replacements": []map[string]any{{"old_text": "missing", "new_text": "x"}}},
			wantCode: "patch_not_found",
		},
		{
			name:     "empty replacements",
			edit:     map[string]any{"op": "patch", "path": "a.txt", "replacements": []map[string]any{}},
			wantCode: "replacements_required",
		},
		{
			name:     "empty old_text",
			edit:     map[string]any{"op": "patch", "path": "a.txt", "replacements": []map[string]any{{"old_text": "", "new_text": "x"}}},
			wantCode: "invalid_replacement",
		},
		{
			name:     "missing file",
			edit:     map[string]any{"op": "patch", "path": "nope.txt", "replacements": []map[string]any{{"old_text": "a", "new_text": "b"}}},
			wantCode: "file_not_found",
		},
		{
			name:     "binary file",
			edit:     map[string]any{"op": "patch", "path": "bin.so", "replacements": []map[string]any{{"old_text": "ELF", "new_text": "XXX"}}},
			wantCode: "binary_file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := mustMarshalArgs(t, map[string]any{
				"title": tc.name,
				"edits": []map[string]any{tc.edit},
			})
			_, err := b.createChangeset(context.Background(), raw)
			requireUserErrCode(t, err, tc.wantCode)
			if len(f.createCalls) != 0 || len(f.uploadedBlobs) != 0 {
				t.Fatalf("failed patch mutated state: creates=%d blobs=%d", len(f.createCalls), len(f.uploadedBlobs))
			}
		})
	}
}

func TestCreateChangesetPatch_ChainedEdits(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-head"] = map[string][]byte{
		"/acme/app/orig.txt": []byte("alpha\nbeta\n"),
		"/acme/app/mv.txt":   []byte("move-me\n"),
	}
	b := f.backend()

	// 1. write -> patch + patch -> patch + copy -> patch + move -> patch in one call.
	raw := mustMarshalArgs(t, map[string]any{
		"title": "Chained edits",
		"edits": []map[string]any{
			{"op": "write", "path": "fresh.txt", "content": "one\ntwo\n"},
			{"op": "patch", "path": "fresh.txt", "replacements": []map[string]any{{"old_text": "two", "new_text": "TWO"}}},
			{"op": "patch", "path": "orig.txt", "replacements": []map[string]any{{"old_text": "alpha", "new_text": "ALPHA"}}},
			{"op": "patch", "path": "orig.txt", "replacements": []map[string]any{{"old_text": "beta", "new_text": "BETA"}}},
			{"op": "copy", "from": "orig.txt", "path": "orig_copy.txt"},
			{"op": "patch", "path": "orig_copy.txt", "replacements": []map[string]any{{"old_text": "BETA", "new_text": "GAMMA"}}},
			{"op": "move", "from": "mv.txt", "path": "mv_dest.txt"},
			{"op": "patch", "path": "mv_dest.txt", "replacements": []map[string]any{{"old_text": "move-me", "new_text": "moved!"}}},
		},
	})
	if _, err := b.createChangeset(context.Background(), raw); err != nil {
		t.Fatalf("chained edits failed: %v", err)
	}
	edits := f.updateCalls[0].GetFileEdits()
	// fresh.txt coalesced (1), orig.txt coalesced (1), copy + upsert orig_copy.txt (2), rename + upsert mv_dest.txt (2) = 6 edits.
	if len(edits) != 6 {
		t.Fatalf("got %d edits, want 6: %+v", len(edits), edits)
	}
	contentByPath := map[string]string{}
	for _, e := range edits {
		if e.GetOp() == "upsert" {
			contentByPath[e.GetPath()] = string(f.uploadedBlobs[e.GetContentHash()])
		}
	}
	if contentByPath["/acme/app/fresh.txt"] != "one\nTWO\n" {
		t.Fatalf("fresh.txt = %q", contentByPath["/acme/app/fresh.txt"])
	}
	if contentByPath["/acme/app/orig.txt"] != "ALPHA\nBETA\n" {
		t.Fatalf("orig.txt = %q", contentByPath["/acme/app/orig.txt"])
	}
	if contentByPath["/acme/app/orig_copy.txt"] != "ALPHA\nGAMMA\n" {
		t.Fatalf("orig_copy.txt = %q", contentByPath["/acme/app/orig_copy.txt"])
	}
	if contentByPath["/acme/app/mv_dest.txt"] != "moved!\n" {
		t.Fatalf("mv_dest.txt = %q", contentByPath["/acme/app/mv_dest.txt"])
	}
	// Intermediate coalesced blobs (e.g. "one\ntwo\n" and "ALPHA\nbeta\n") should NOT be uploaded.
	if _, leaked := f.uploadedBlobs[objectid.RawContentHash([]byte("one\ntwo\n"))]; leaked {
		t.Fatalf("intermediate write blob should not have been uploaded")
	}

	// 2. delete -> patch fails closed.
	delPatch := mustMarshalArgs(t, map[string]any{
		"title": "Delete then patch",
		"edits": []map[string]any{
			{"op": "delete", "path": "orig.txt"},
			{"op": "patch", "path": "orig.txt", "replacements": []map[string]any{{"old_text": "alpha", "new_text": "x"}}},
		},
	})
	_, err := b.createChangeset(context.Background(), delPatch)
	requireUserErrCode(t, err, "file_not_found")

	// 3. move -> patch on old source path fails closed.
	mvOldPatch := mustMarshalArgs(t, map[string]any{
		"title": "Move then patch source",
		"edits": []map[string]any{
			{"op": "move", "from": "mv.txt", "path": "mv_dest.txt"},
			{"op": "patch", "path": "mv.txt", "replacements": []map[string]any{{"old_text": "move-me", "new_text": "x"}}},
		},
	})
	_, err = b.createChangeset(context.Background(), mvOldPatch)
	requireUserErrCode(t, err, "file_not_found")
}

func TestCreateChangesetPatch_StackedReadsParentResultTree(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-base"] = map[string][]byte{
		"/acme/app/api.go": []byte("func Hello() string { return \"base\" }\n"),
	}
	f.treeFiles["tree-parent-ps1"] = map[string][]byte{
		"/acme/app/api.go": []byte("func Hello() string { return \"parent\" }\n"),
	}
	f.changesets["cs_parent111111"] = &corev1.Changeset{
		Id:                "cs_parent111111",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-base",
		StackId:           "stk_1",
		Status:            "draft",
		CurrentPatchsetId: "ps_parent_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_parent_1",
			Number:       1,
			BaseCommitId: "commit-base",
			ResultTreeId: "tree-parent-ps1",
		}},
	}
	b := f.backend()

	raw := mustMarshalArgs(t, map[string]any{
		"title":            "Stack child patch",
		"parent_changeset": "cs_parent111111",
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": "api.go",
				"replacements": []map[string]any{
					{"old_text": `"parent"`, "new_text": `"child"`},
				},
			},
		},
	})
	if _, err := b.createChangeset(context.Background(), raw); err != nil {
		t.Fatalf("stacked patch failed: %v", err)
	}
	upd := f.updateCalls[0]
	if upd.GetBaseKind() != "patchset" || upd.GetBasePatchsetId() != "ps_parent_1" || upd.GetExpectedParentPatchsetId() != "ps_parent_1" {
		t.Fatalf("unexpected stack base on UpdateChangesetRequest: %+v", upd)
	}
	got := string(f.uploadedBlobs[upd.GetFileEdits()[0].GetContentHash()])
	if got != "func Hello() string { return \"child\" }\n" {
		t.Fatalf("stacked patched content = %q", got)
	}
}

func TestUpdateChangeset_OverlayPreservesUntouchedFilesAndPatchesPrior(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-base"] = map[string][]byte{
		"/acme/app/f1.go": []byte("package app\nconst f1 = 1\n"),
	}
	f.treeFiles["tree-ps1"] = map[string][]byte{
		"/acme/app/f1.go": []byte("package app\nconst f1 = 10 // modified in ps1\n"),
	}
	f.changesets["cs_draft123456"] = &corev1.Changeset{
		Id:                "cs_draft123456",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-base",
		Title:             "Five file draft",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			Handle:       "h_ps1",
			Number:       1,
			BaseCommitId: "commit-base",
			ResultTreeId: "tree-ps1",
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/app/f1.go", BlobId: "blob-f1-ps1", ContentHash: "hash-f1-ps1", Mode: 0o100644},
				{Op: "upsert", Path: "/acme/app/f2.go", BlobId: "blob-f2-ps1", ContentHash: "hash-f2-ps1", Mode: 0o100644},
				{Op: "upsert", Path: "/acme/app/f3.go", BlobId: "blob-f3-ps1", ContentHash: "hash-f3-ps1", Mode: 0o100644},
				{Op: "upsert", Path: "/acme/app/f4.go", BlobId: "blob-f4-ps1", ContentHash: "hash-f4-ps1", Mode: 0o100644},
				{Op: "delete", Path: "/acme/app/f5.go"},
			},
		}},
	}
	b := f.backend()

	raw := mustMarshalArgs(t, map[string]any{
		"changeset": "cs_draft123456",
		"edits": []map[string]any{
			{
				"op":   "patch",
				"path": "f1.go",
				"replacements": []map[string]any{
					{"old_text": "const f1 = 10 // modified in ps1", "new_text": "const f1 = 20 // fixed in ps2"},
				},
			},
			{"op": "write", "path": "f6.go", "content": "package app\nconst f6 = 6\n"},
		},
	})
	res, err := b.updateChangeset(context.Background(), raw)
	if err != nil {
		t.Fatalf("updateChangeset overlay failed: %v", err)
	}
	out := res.(map[string]any)
	if out["mode"] != "overlay" || out["patchset"] != int64(2) {
		t.Fatalf("unexpected update output: %+v", out)
	}
	upd := f.updateCalls[0]
	if upd.GetExpectedCurrentPatchsetId() != "ps_1" || upd.GetBaseCommitId() != "commit-base" {
		t.Fatalf("unexpected update req metadata: %+v", upd)
	}
	// Expect f2, f3, f4, delete f5, updated f1, new f6 = 6 edits (no duplicate old f1!).
	if len(upd.GetFileEdits()) != 6 {
		t.Fatalf("got %d merged edits, want 6: %+v", len(upd.GetFileEdits()), upd.GetFileEdits())
	}
	seenPaths := map[string]int{}
	for _, e := range upd.GetFileEdits() {
		seenPaths[e.GetPath()]++
	}
	if seenPaths["/acme/app/f1.go"] != 1 || seenPaths["/acme/app/f2.go"] != 1 || seenPaths["/acme/app/f3.go"] != 1 ||
		seenPaths["/acme/app/f4.go"] != 1 || seenPaths["/acme/app/f5.go"] != 1 || seenPaths["/acme/app/f6.go"] != 1 {
		t.Fatalf("unexpected path counts: %+v", seenPaths)
	}
	// Verify f1.go got patched from PS1's result tree content.
	for _, e := range upd.GetFileEdits() {
		if e.GetPath() == "/acme/app/f1.go" {
			got := string(f.uploadedBlobs[e.GetContentHash()])
			if got != "package app\nconst f1 = 20 // fixed in ps2\n" {
				t.Fatalf("f1.go patched content = %q", got)
			}
		}
	}
}

func TestUpdateChangeset_OverlayDeleteAddedVsExistingAndCopyDeps(t *testing.T) {
	// 1. Deleting a file added in PS1 (PathBase.Exists == false) cancels out;
	// deleting a file modified from base (PathBase.Exists == true) keeps delete edit.
	prior := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/added.go", BlobId: "b1"},
		{Op: "upsert", Path: "/acme/app/existing.go", BlobId: "b2"},
		{Op: "upsert", Path: "/acme/app/keep.go", BlobId: "b3"},
	}
	bases := []*corev1.PathBase{
		{Path: "/acme/app/added.go", Exists: false},
		{Path: "/acme/app/existing.go", Exists: true},
		{Path: "/acme/app/keep.go", Exists: true},
	}
	incoming := []*corev1.FileEdit{
		{Op: "delete", Path: "/acme/app/added.go"},
		{Op: "delete", Path: "/acme/app/existing.go"},
	}
	merged := mergeOverlayEdits(prior, bases, incoming)
	if len(merged) != 2 {
		t.Fatalf("got %d edits, want 2: %+v", len(merged), merged)
	}
	if merged[0].GetPath() != "/acme/app/keep.go" || merged[0].GetOp() != "upsert" {
		t.Fatalf("merged[0] = %+v, want keep.go upsert", merged[0])
	}
	if merged[1].GetPath() != "/acme/app/existing.go" || merged[1].GetOp() != "delete" {
		t.Fatalf("merged[1] = %+v, want existing.go delete", merged[1])
	}

	// 2. Prior copy depending on prior upsert preserves prior upsert.
	priorCopy := []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/a.go", BlobId: "b1"},
		{Op: "copy", OldPath: "/acme/app/a.go", Path: "/acme/app/b.go"},
	}
	mergedCopy := mergeOverlayEdits(priorCopy, nil, []*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/a.go", BlobId: "b2"},
	})
	if len(mergedCopy) != 3 {
		t.Fatalf("copy dep merge got %d edits, want 3: %+v", len(mergedCopy), mergedCopy)
	}

	// 3. Incoming rename reading prior upsert preserves prior upsert.
	mergedRename := mergeOverlayEdits([]*corev1.FileEdit{
		{Op: "upsert", Path: "/acme/app/a.go", BlobId: "b1"},
	}, nil, []*corev1.FileEdit{
		{Op: "rename", OldPath: "/acme/app/a.go", Path: "/acme/app/c.go"},
	})
	if len(mergedRename) != 2 || mergedRename[0].GetOp() != "upsert" || mergedRename[1].GetOp() != "rename" {
		t.Fatalf("rename dep merge = %+v", mergedRename)
	}
}

func TestUpdateChangeset_ReplaceModeDropsPriorEdits(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-base"] = map[string][]byte{
		"/acme/app/f1.go": []byte("base version\n"),
	}
	f.treeFiles["tree-ps1"] = map[string][]byte{
		"/acme/app/f1.go": []byte("ps1 version\n"),
	}
	f.changesets["cs_draft123456"] = &corev1.Changeset{
		Id:                "cs_draft123456",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-base",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			Number:       1,
			BaseCommitId: "commit-base",
			ResultTreeId: "tree-ps1",
			FileEdits: []*corev1.FileEdit{
				{Op: "upsert", Path: "/acme/app/f1.go", BlobId: "b1"},
				{Op: "upsert", Path: "/acme/app/f2.go", BlobId: "b2"},
			},
		}},
	}
	b := f.backend()

	raw := mustMarshalArgs(t, map[string]any{
		"changeset": "cs_draft123456",
		"mode":      "replace",
		"edits": []map[string]any{
			{"op": "patch", "path": "f1.go", "replacements": []map[string]any{{"old_text": "base version", "new_text": "replaced version"}}},
		},
	})
	res, err := b.updateChangeset(context.Background(), raw)
	if err != nil {
		t.Fatalf("replace mode failed: %v", err)
	}
	if res.(map[string]any)["mode"] != "replace" {
		t.Fatalf("unexpected mode: %+v", res)
	}
	edits := f.updateCalls[0].GetFileEdits()
	if len(edits) != 1 || edits[0].GetPath() != "/acme/app/f1.go" {
		t.Fatalf("replace mode must drop untouched f2.go, got %+v", edits)
	}
	if got := string(f.uploadedBlobs[edits[0].GetContentHash()]); got != "replaced version\n" {
		t.Fatalf("replace mode content = %q", got)
	}
}

func TestUpdateChangeset_ExpectedPatchsetAndStatusGuards(t *testing.T) {
	f := newFakeChangesetMCP()
	f.changesets["cs_open"] = &corev1.Changeset{
		Id:                "cs_open",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-base",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_1",
			Handle:       "h_ps1",
			Number:       1,
			BaseCommitId: "commit-base",
		}},
	}
	f.changesets["cs_done"] = &corev1.Changeset{
		Id:             "cs_done",
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "app"},
		Status:         "submitted",
	}
	b := f.backend()

	// Mismatched expected_patchset fails closed.
	_, err := b.updateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset":         "cs_open",
		"expected_patchset": "2",
		"edits":             []map[string]any{{"op": "write", "path": "a.go", "content": "x"}},
	}))
	requireUserErrCode(t, err, "patchset_mismatch")

	// Non-draft status fails closed.
	_, err = b.updateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": "cs_done",
		"edits":     []map[string]any{{"op": "write", "path": "a.go", "content": "x"}},
	}))
	requireUserErrCode(t, err, "changeset_not_open")
	if len(f.updateCalls) != 0 {
		t.Fatalf("expected zero UpdateChangeset calls on rejected guards")
	}

	// Matching expected_patchset by int, string number, id, and handle all succeed.
	for _, exp := range []any{1, "1", "ps_1", "h_ps1"} {
		if _, err := b.updateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
			"changeset":         "cs_open",
			"expected_patchset": exp,
			"edits":             []map[string]any{{"op": "write", "path": "a.go", "content": "ok"}},
		})); err != nil {
			t.Fatalf("expected_patchset %v failed: %v", exp, err)
		}
	}
}

func TestUpdateChangeset_StackedAndStaleParentAndSubmit(t *testing.T) {
	f := newFakeChangesetMCP()
	f.commitFiles["commit-base"] = map[string][]byte{
		"/acme/app/a.go": []byte("base\n"),
	}
	f.treeFiles["tree-parent-ps2"] = map[string][]byte{
		"/acme/app/a.go": []byte("parent-v2\n"),
	}
	f.treeFiles["tree-child-ps1"] = map[string][]byte{
		"/acme/app/a.go": []byte("child-v1\n"),
	}
	parentCS := &corev1.Changeset{
		Id:                "cs_parent111111",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-base",
		StackId:           "stk_1",
		Status:            "draft",
		CurrentPatchsetId: "ps_parent_1",
		Patchsets: []*corev1.Patchset{{
			Id:           "ps_parent_1",
			Number:       1,
			BaseCommitId: "commit-base",
			ResultTreeId: "tree-parent-ps1",
		}},
	}
	childCS := &corev1.Changeset{
		Id:                "cs_child2222222",
		AuthoringSlice:    &corev1.SliceRef{Account: "acme", Slice: "app"},
		BaseCommitId:      "commit-base",
		StackId:           "stk_1",
		ParentChangesetId: "cs_parent111111",
		Status:            "draft",
		CurrentPatchsetId: "ps_child_1",
		Patchsets: []*corev1.Patchset{{
			Id:             "ps_child_1",
			Number:         1,
			BaseCommitId:   "commit-base",
			BaseKind:       "patchset",
			BasePatchsetId: "ps_parent_1",
			ResultTreeId:   "tree-child-ps1",
			FileEdits:      []*corev1.FileEdit{{Op: "upsert", Path: "/acme/app/a.go", BlobId: "b-child-1"}},
		}},
	}
	f.changesets[parentCS.Id] = parentCS
	f.changesets[childCS.Id] = childCS
	b := f.backend()

	// 1. Stacked update with submit: true succeeds when parent patchset matches.
	res, err := b.updateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": childCS.Id,
		"submit":    true,
		"edits":     []map[string]any{{"op": "patch", "path": "a.go", "replacements": []map[string]any{{"old_text": "child-v1", "new_text": "child-v2"}}}},
	}))
	if err != nil {
		t.Fatalf("stacked update failed: %v", err)
	}
	out := res.(map[string]any)
	if out["status"] != "submitted" || out["commit_id"] != "commit-landed" {
		t.Fatalf("unexpected submit output: %+v", out)
	}
	if upd := f.updateCalls[0]; upd.GetBaseKind() != "patchset" || upd.GetBasePatchsetId() != "ps_parent_1" {
		t.Fatalf("unexpected stacked update req: %+v", upd)
	}

	// 2. When parent advances to ps_parent_2, overlay mode fails closed with parent_patchset_stale.
	parentCS.CurrentPatchsetId = "ps_parent_2"
	parentCS.Patchsets = append(parentCS.Patchsets, &corev1.Patchset{
		Id:           "ps_parent_2",
		Number:       2,
		BaseCommitId: "commit-base",
		ResultTreeId: "tree-parent-ps2",
	})
	_, err = b.updateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": childCS.Id,
		"edits":     []map[string]any{{"op": "write", "path": "b.go", "content": "hi"}},
	}))
	requireUserErrCode(t, err, "parent_patchset_stale")

	// 3. Replace mode against stale parent succeeds using ps_parent_2's result tree, and blocked submit returns structured reason.
	f.submitErr = grpcstatus.Error(codes.FailedPrecondition, `required check "unit" has no result`)
	res, err = b.updateChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": childCS.Id,
		"mode":      "replace",
		"submit":    true,
		"edits":     []map[string]any{{"op": "patch", "path": "a.go", "replacements": []map[string]any{{"old_text": "parent-v2", "new_text": "child-v3"}}}},
	}))
	if err != nil {
		t.Fatalf("replace mode against new parent failed: %v", err)
	}
	out = res.(map[string]any)
	if out["status"] != "blocked" || out["waiting_for_check"] != "unit" {
		t.Fatalf("expected blocked submit with waiting_for_check=unit, got %+v", out)
	}
	lastUpd := f.updateCalls[len(f.updateCalls)-1]
	if lastUpd.GetBasePatchsetId() != "ps_parent_2" {
		t.Fatalf("expected BasePatchsetId=ps_parent_2, got %q", lastUpd.GetBasePatchsetId())
	}
}

type fakeLandQueueMCP struct {
	enqueueCalls []*corev1.EnqueueLandRequest
	statusCalls  []*corev1.GetLandStatusRequest
	cancelCalls  []*corev1.CancelLandRequest
	enqueueResp  *corev1.LandQueueEntry
	enqueueErr   error
	statusResp   *corev1.LandQueueEntry
	cancelResp   *corev1.LandQueueEntry
}

func (f *fakeLandQueueMCP) EnqueueLand(_ context.Context, req *corev1.EnqueueLandRequest) (*corev1.LandQueueEntry, error) {
	f.enqueueCalls = append(f.enqueueCalls, req)
	if f.enqueueErr != nil {
		return nil, f.enqueueErr
	}
	return f.enqueueResp, nil
}

func (f *fakeLandQueueMCP) GetLandStatus(_ context.Context, req *corev1.GetLandStatusRequest) (*corev1.LandQueueEntry, error) {
	f.statusCalls = append(f.statusCalls, req)
	return f.statusResp, nil
}

func (f *fakeLandQueueMCP) ListLandQueue(_ context.Context, _ *corev1.ListLandQueueRequest) (*corev1.ListLandQueueResponse, error) {
	return &corev1.ListLandQueueResponse{}, nil
}

func (f *fakeLandQueueMCP) CancelLand(_ context.Context, req *corev1.CancelLandRequest) (*corev1.LandQueueEntry, error) {
	f.cancelCalls = append(f.cancelCalls, req)
	return f.cancelResp, nil
}

func TestLandChangeset_QueueAndFallback(t *testing.T) {
	f := newFakeChangesetMCP()
	f.changesets["cs_land123456"] = &corev1.Changeset{
		Id:                "cs_land123456",
		Title:             "Queue me",
		Status:            "draft",
		CurrentPatchsetId: "ps_1",
	}
	lq := &fakeLandQueueMCP{
		enqueueResp: &corev1.LandQueueEntry{
			Id:            "lq_1",
			ChangesetId:   "cs_land123456",
			State:         "queued",
			Position:      2,
			AutoMerge:     true,
			WaitForChecks: true,
		},
		statusResp: &corev1.LandQueueEntry{
			Id:          "lq_1",
			ChangesetId: "cs_land123456",
			State:       "landed",
			CommitId:    "commit-q-landed",
		},
		cancelResp: &corev1.LandQueueEntry{
			Id:          "lq_1",
			ChangesetId: "cs_land123456",
			State:       "canceled",
		},
	}

	b := f.backend()
	b.deps.LandQueue = lq

	// 1. Enqueue defaults auto_merge=true, wait_for_checks=true.
	res, err := b.landChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": "cs_land123456",
	}))
	if err != nil {
		t.Fatalf("landChangeset enqueue failed: %v", err)
	}
	out := res.(map[string]any)
	if out["status"] != "queued" || out["land_entry_id"] != "lq_1" || out["position"] != int32(2) {
		t.Fatalf("unexpected enqueue output: %+v", out)
	}
	if len(lq.enqueueCalls) != 1 || !lq.enqueueCalls[0].GetAutoMerge() || !lq.enqueueCalls[0].GetWaitForChecks() {
		t.Fatalf("unexpected enqueue req: %+v", lq.enqueueCalls)
	}

	// 2. Status query.
	res, err = b.landChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": "cs_land123456",
		"status":    true,
	}))
	if err != nil {
		t.Fatalf("landChangeset status failed: %v", err)
	}
	out = res.(map[string]any)
	if out["status"] != "landed" || out["commit_id"] != "commit-q-landed" {
		t.Fatalf("unexpected status output: %+v", out)
	}

	// 3. Cancel.
	res, err = b.landChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": "cs_land123456",
		"cancel":    true,
	}))
	if err != nil {
		t.Fatalf("landChangeset cancel failed: %v", err)
	}
	out = res.(map[string]any)
	if out["status"] != "canceled" {
		t.Fatalf("unexpected cancel output: %+v", out)
	}

	// 4. Graceful fallback to SubmitChangeset when EnqueueLand returns Unimplemented.
	lq.enqueueErr = grpcstatus.Error(codes.Unimplemented, "not implemented")
	res, err = b.landChangeset(context.Background(), mustMarshalArgs(t, map[string]any{
		"changeset": "cs_land123456",
	}))
	if err != nil {
		t.Fatalf("landChangeset fallback failed: %v", err)
	}
	out = res.(map[string]any)
	if out["status"] != "submitted" || out["commit_id"] != "commit-landed" {
		t.Fatalf("unexpected fallback output: %+v", out)
	}
	if len(f.submitCalls) != 1 {
		t.Fatalf("expected 1 SubmitChangeset fallback call, got %d", len(f.submitCalls))
	}
}
