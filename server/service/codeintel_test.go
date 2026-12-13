package service

import (
	"bytes"
	"compress/gzip"
	"context"
	"testing"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func gzipPayload(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCodeIntelThreeTierAndAuthz(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	alice := asUser(t, handlers, "user_alice", "alice")
	bob := asUser(t, handlers, "user_bob", "bobby")

	if _, err := handlers.Auth.CreateOrganization(alice, &corev1.CreateOrganizationRequest{Slug: "labs"}); err != nil {
		t.Fatal(err)
	}

	// Seed commit_1 with a Go module and two files.
	goMod := "module example.com/labs\n\ngo 1.22\n"
	runnerGoV1 := "package pkg\n\ntype Runner interface {\n\tRun() error\n}\n\ntype LocalRunner struct{}\n\nfunc (LocalRunner) Run() error { return nil }\n"
	mainGoV1 := "package main\n\nimport p \"example.com/labs/pkg\"\n\nfunc Execute(r p.Runner) error {\n\treturn r.Run()\n}\n"

	putFile := func(commitID string, files map[string]string) {
		entries := make([]storage.FileEntry, 0, len(files))
		changed := make([]string, 0, len(files))
		for p, body := range files {
			raw := []byte(body)
			hash := objectid.RawContentHash(raw)
			if err := mem.Objects.Put(context.Background(), objectstore.BlobKey(hash), bytes.NewReader(raw)); err != nil {
				t.Fatalf("Put(%s): %v", p, err)
			}
			entries = append(entries, storage.FileEntry{
				Path:        p,
				BlobID:      "blob_" + hash[:12],
				ContentHash: hash,
				Size:        int64(len(raw)),
				Mode:        0o100644,
			})
			changed = append(changed, p)
		}
		mem.PutCommitWithFiles(commitID, entries, changed)
	}

	putFile("commit_1", map[string]string{
		"/labs/app/go.mod":        goMod,
		"/labs/app/pkg/runner.go": runnerGoV1,
		"/labs/app/cmd/main.go":   mainGoV1,
		"/labs/secret/keys.go":    "package secret\nconst Key = \"nope\"\n",
	})

	sliceRef := &corev1.SliceRef{Account: "labs", Slice: "app"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           sliceRef,
		IncludedPaths: []string{"/labs/app"},
		Visibility:    "public",
	}); err != nil {
		t.Fatal(err)
	}

	// --- Tier 1: Zero-config fallback before any SCIP index exists ---
	tier1Res, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
		Line:     5, // func Execute(r p.Runner) error {
		Col:      18,
	})
	if err != nil {
		t.Fatalf("Tier-1 ResolveSymbol: %v", err)
	}
	if tier1Res.GetPrecision() != codeIntelPrecisionHeuristic {
		t.Fatalf("expected heuristic precision, got %q", tier1Res.GetPrecision())
	}
	if len(tier1Res.GetDefinitions()) != 1 || tier1Res.GetDefinitions()[0].GetPath() != "/labs/app/pkg/runner.go" {
		t.Fatalf("expected Tier-1 Go import resolution to /labs/app/pkg/runner.go, got %+v", tier1Res.GetDefinitions())
	}

	// Out-of-slice path must be denied.
	if _, err := handlers.CodeIntel.GetFileCodeIntel(bob, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		Path:     "/labs/secret/keys.go",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for out-of-slice path, got %v", err)
	}

	// Build a SCIP index for commit_1.
	ifaceSym := "scip-go gomod example.com/labs v0.1.0 pkg/Runner#"
	implSym := "scip-go gomod example.com/labs v0.1.0 pkg/LocalRunner#"
	scipBytes := gzipPayload(t, codeintel.EncodeSCIPIndex(&codeintel.SCIPIndex{
		Metadata: codeintel.SCIPMetadata{
			ToolName:    "scip-go",
			ToolVersion: "0.1.25",
		},
		Documents: []codeintel.SCIPDocument{
			{
				RelativePath: "pkg/runner.go",
				Language:     "go",
				Symbols: []codeintel.SCIPSymbolInfo{
					{
						Symbol:        ifaceSym,
						Kind:          21,
						DisplayName:   "Runner",
						SignatureText: "type Runner interface",
						Documentation: []string{"Runner executes work."},
					},
					{
						Symbol:        implSym,
						Kind:          49,
						DisplayName:   "LocalRunner",
						Relationships: []codeintel.SCIPRelationship{{Symbol: ifaceSym, IsImplementation: true}},
					},
				},
				Occurrences: []codeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12, Symbol: ifaceSym, SymbolRoles: codeintel.RoleDefinition},
					{StartLine: 7, StartCol: 6, EndLine: 7, EndCol: 17, Symbol: implSym, SymbolRoles: codeintel.RoleDefinition},
				},
			},
			{
				RelativePath: "cmd/main.go",
				Language:     "go",
				Occurrences: []codeintel.SCIPOccurrence{
					{StartLine: 5, StartCol: 18, EndLine: 5, EndCol: 24, Symbol: ifaceSym, SymbolRoles: codeintel.RoleReadAccess},
				},
			},
		},
	}))

	// Non-writer Bob cannot upload.
	if _, err := handlers.CodeIntel.UploadCodeIntelIndex(bob, &corev1.UploadCodeIntelIndexRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		ScipData: scipBytes,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-writer upload, got %v", err)
	}

	// Anonymous user cannot upload.
	if _, err := handlers.CodeIntel.UploadCodeIntelIndex(context.Background(), &corev1.UploadCodeIntelIndexRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		ScipData: scipBytes,
	}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for anonymous upload, got %v", err)
	}

	// Writer Alice uploads SCIP index for commit_1.
	uploaded, err := handlers.CodeIntel.UploadCodeIntelIndex(alice, &corev1.UploadCodeIntelIndexRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		ScipData: scipBytes,
	})
	if err != nil {
		t.Fatalf("UploadCodeIntelIndex: %v", err)
	}
	if uploaded.GetDocumentCount() != 2 || uploaded.GetIndexerName() != "scip-go" || uploaded.GetUploadedByUsername() != "alice" {
		t.Fatalf("unexpected uploaded index: %+v", uploaded)
	}

	// Public reader Bob can list indexes.
	listed, err := handlers.CodeIntel.ListCodeIntelIndexes(bob, &corev1.ListCodeIntelIndexesRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
	})
	if err != nil || len(listed.GetIndexes()) != 1 {
		t.Fatalf("ListCodeIntelIndexes: err=%v len=%d", err, len(listed.GetIndexes()))
	}

	// --- Tier 2: Exact SCIP lookup on commit_1 ---
	fileCI, err := handlers.CodeIntel.GetFileCodeIntel(bob, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(commit_1): %v", err)
	}
	if fileCI.GetPrecision() != codeIntelPrecisionPrecise || fileCI.GetIndexedCommitId() != "commit_1" || len(fileCI.GetOccurrences()) != 1 {
		t.Fatalf("unexpected Tier-2 file codeintel: %+v", fileCI)
	}

	resolved, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
		Line:     5,
		Col:      19,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(Tier-2): %v", err)
	}
	if resolved.GetPrecision() != codeIntelPrecisionPrecise || resolved.GetDisplayName() != "Runner" || resolved.GetKind() != "interface" {
		t.Fatalf("unexpected Tier-2 resolve metadata: %+v", resolved)
	}
	if len(resolved.GetDefinitions()) != 1 || resolved.GetDefinitions()[0].GetLinePreview() == "" {
		t.Fatalf("expected definition with line_preview, got %+v", resolved.GetDefinitions())
	}
	if len(resolved.GetImplementations()) != 1 || resolved.GetImplementations()[0].GetStartLine() != 7 {
		t.Fatalf("expected LocalRunner implementation at line 7, got %+v", resolved.GetImplementations())
	}
	if len(resolved.GetReferences()) != 1 || resolved.GetTotalReferences() != 1 {
		t.Fatalf("expected 1 reference, got %+v (total=%d)", resolved.GetReferences(), resolved.GetTotalReferences())
	}

	// --- Tier 3: Ancestor Diff-Mapping on commit_2 (2 header lines inserted!) ---
	mainGoV2 := "// license line 1\n// license line 2\n" + mainGoV1
	putFile("commit_2", map[string]string{
		"/labs/app/go.mod":        goMod,
		"/labs/app/pkg/runner.go": runnerGoV1,
		"/labs/app/cmd/main.go":   mainGoV2,
	})

	fileMapped, err := handlers.CodeIntel.GetFileCodeIntel(bob, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceRef,
		CommitId: "commit_2",
		Path:     "/labs/app/cmd/main.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(commit_2): %v", err)
	}
	if fileMapped.GetPrecision() != codeIntelPrecisionPreciseMapped || fileMapped.GetIndexedCommitId() != "commit_1" {
		t.Fatalf("expected precise_mapped from commit_1, got %+v", fileMapped)
	}
	if len(fileMapped.GetOccurrences()) != 1 || fileMapped.GetOccurrences()[0].GetStartLine() != 7 {
		t.Fatalf("expected occurrence shifted from line 5 -> line 7, got %+v", fileMapped.GetOccurrences())
	}

	resolvedMapped, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:    sliceRef,
		CommitId: "commit_2",
		Path:     "/labs/app/cmd/main.go",
		Line:     7, // shifted line!
		Col:      19,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(Tier-3): %v", err)
	}
	if resolvedMapped.GetPrecision() != codeIntelPrecisionPreciseMapped || resolvedMapped.GetSymbol() != ifaceSym {
		t.Fatalf("unexpected Tier-3 resolve: %+v", resolvedMapped)
	}

	// Unchanged file at commit_2 (same content hash as commit_1) takes the zero-diff Tier-3 fast path.
	runnerUnchanged, err := handlers.CodeIntel.GetFileCodeIntel(bob, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceRef,
		CommitId: "commit_2",
		Path:     "/labs/app/pkg/runner.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(commit_2 unchanged runner.go): %v", err)
	}
	if runnerUnchanged.GetPrecision() != codeIntelPrecisionPreciseMapped || len(runnerUnchanged.GetOccurrences()) != 2 {
		t.Fatalf("expected Tier-3 unchanged fast path for runner.go, got %+v", runnerUnchanged)
	}
	resolvedUnchanged, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:    sliceRef,
		CommitId: "commit_2",
		Path:     "/labs/app/pkg/runner.go",
		Line:     3,
		Col:      6,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(commit_2 unchanged runner.go): %v", err)
	}
	if resolvedUnchanged.GetPrecision() != codeIntelPrecisionPreciseMapped || resolvedUnchanged.GetSymbol() != ifaceSym || len(resolvedUnchanged.GetDefinitions()) != 1 || resolvedUnchanged.GetDefinitions()[0].GetLinePreview() == "" {
		t.Fatalf("unexpected unchanged Tier-3 resolve: %+v", resolvedUnchanged)
	}

	// --- Draft changeset patchset: Tier-3 diff-mapped on unchanged lines + Tier-1 on newly added lines ---
	draftContent := "// draft header\n" + mainGoV1 + "\nfunc DraftHelper() error {\n\tvar localItem p.Runner\n\treturn Execute(localItem)\n}\n"
	cs, err := handlers.Changeset.CreateChangeset(alice, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   "commit_1",
		Title:          "draft codeintel check",
	})
	if err != nil {
		t.Fatalf("CreateChangeset: %v", err)
	}
	draftBlob, err := handlers.Blob.UploadBlob(alice, &corev1.UploadBlobRequest{
		Data:  []byte(draftContent),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatalf("UploadBlob(draft): %v", err)
	}
	draftPS, err := handlers.Changeset.UpdateChangeset(alice, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.GetId(),
		BaseCommitId: "commit_1",
		FileEdits: []*corev1.FileEdit{{
			Op:          "upsert",
			Path:        "/labs/app/cmd/main.go",
			BlobId:      draftBlob.GetBlobId(),
			ContentHash: draftBlob.GetContentHash(),
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatalf("UpdateChangeset: %v", err)
	}
	// Line 6 in draft is shifted from line 5 in commit_1 -> precise_mapped!
	draftMapped, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:       sliceRef,
		Path:        "/labs/app/cmd/main.go",
		Line:        6,
		Col:         19,
		ChangesetId: cs.GetId(),
		PatchsetId:  draftPS.GetId(),
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(draft Tier-3): %v", err)
	}
	if draftMapped.GetPrecision() != codeIntelPrecisionPreciseMapped || draftMapped.GetSymbol() != ifaceSym {
		t.Fatalf("expected precise_mapped on draft unchanged line, got %+v", draftMapped)
	}
	// Newly added line 12 (`\treturn Execute(localItem)`) falls back to Tier-1 local var declared on line 11!
	draftNewLine, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:       sliceRef,
		Path:        "/labs/app/cmd/main.go",
		Line:        12,
		Col:         18,
		ChangesetId: cs.GetId(),
		PatchsetId:  draftPS.GetId(),
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(draft Tier-1): %v", err)
	}
	if draftNewLine.GetPrecision() != codeIntelPrecisionHeuristic || draftNewLine.GetDisplayName() != "localItem" || len(draftNewLine.GetDefinitions()) != 1 || draftNewLine.GetDefinitions()[0].GetStartLine() != 11 {
		t.Fatalf("expected Tier-1 fallback for new draft local variable, got %+v", draftNewLine)
	}

	// Passing a foreign/unauthorized root_tree_id alongside a valid changeset_id must be denied.
	if _, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:       sliceRef,
		Path:        "/labs/app/cmd/main.go",
		Line:        6,
		Col:         19,
		ChangesetId: cs.GetId(),
		PatchsetId:  draftPS.GetId(),
		RootTreeId:  "tree_foreign_unauthorized",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for foreign root_tree_id with valid changeset_id, got %v", err)
	}

	// Overlapping authorized sub-slice (labs:cmd covering /labs/app/cmd) reuses
	// labs:app's SCIP index while strictly filtering returned locations to /labs/app/cmd.
	cmdSliceRef := &corev1.SliceRef{Account: "labs", Slice: "cmd"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           cmdSliceRef,
		IncludedPaths: []string{"/labs/app/cmd"},
		Visibility:    "public",
	}); err != nil {
		t.Fatalf("CreateSlice(labs:cmd): %v", err)
	}
	subResolved, err := handlers.CodeIntel.ResolveSymbol(bob, &corev1.ResolveSymbolRequest{
		Slice:    cmdSliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
		Line:     5,
		Col:      19,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(overlapping sub-slice): %v", err)
	}
	if subResolved.GetPrecision() != codeIntelPrecisionPrecise || subResolved.GetSymbol() != ifaceSym {
		t.Fatalf("expected overlapping sub-slice to reuse precise SCIP index, got %+v", subResolved)
	}
	// Definitions live in /labs/app/pkg/runner.go (outside labs:cmd) and must be filtered out;
	// references inside /labs/app/cmd/main.go remain visible.
	if len(subResolved.GetDefinitions()) != 0 {
		t.Fatalf("expected out-of-slice definitions filtered out, got %+v", subResolved.GetDefinitions())
	}
	if len(subResolved.GetReferences()) != 1 || subResolved.GetReferences()[0].GetPath() != "/labs/app/cmd/main.go" {
		t.Fatalf("expected in-slice reference in /labs/app/cmd/main.go, got %+v", subResolved.GetReferences())
	}

	// Private donor slice index must never be reused by an unauthorized viewer on a public slice.
	privSliceRef := &corev1.SliceRef{Account: "labs", Slice: "private_full"}
	if _, err := handlers.Slice.CreateSlice(alice, &corev1.CreateSliceRequest{
		Ref:           privSliceRef,
		IncludedPaths: []string{"/labs/app"},
		Visibility:    "private",
	}); err != nil {
		t.Fatalf("CreateSlice(labs:private_full): %v", err)
	}

	// Non-writer cannot delete; writer Alice can delete.
	if _, err := handlers.CodeIntel.DeleteCodeIntelIndex(bob, &corev1.DeleteCodeIntelIndexRequest{Id: uploaded.GetId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied on Bob delete, got %v", err)
	}
	if _, err := handlers.CodeIntel.DeleteCodeIntelIndex(alice, &corev1.DeleteCodeIntelIndexRequest{Id: uploaded.GetId()}); err != nil {
		t.Fatalf("DeleteCodeIntelIndex(alice): %v", err)
	}
	afterDel, err := handlers.CodeIntel.ListCodeIntelIndexes(bob, &corev1.ListCodeIntelIndexesRequest{Slice: sliceRef})
	if err != nil || len(afterDel.GetIndexes()) != 0 {
		t.Fatalf("expected 0 indexes after delete, got err=%v len=%d", err, len(afterDel.GetIndexes()))
	}
	// Deleting the index must immediately invalidate the in-memory recent-index cache.
	afterDelFileCI, err := handlers.CodeIntel.GetFileCodeIntel(bob, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(after delete): %v", err)
	}
	if afterDelFileCI.GetPrecision() != codeIntelPrecisionHeuristic {
		t.Fatalf("expected heuristic precision immediately after index deletion, got %+v", afterDelFileCI)
	}

	// Upload SCIP index ONLY to private_full: owner Alice can reuse it via labs:cmd,
	// while external viewer Bob must stay on heuristic (no cross-slice private leak).
	if _, err := handlers.CodeIntel.UploadCodeIntelIndex(alice, &corev1.UploadCodeIntelIndexRequest{
		Slice:    privSliceRef,
		CommitId: "commit_1",
		ScipData: scipBytes,
	}); err != nil {
		t.Fatalf("UploadCodeIntelIndex(private_full): %v", err)
	}
	bobOnCmd, err := handlers.CodeIntel.GetFileCodeIntel(bob, &corev1.GetFileCodeIntelRequest{
		Slice:    cmdSliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(bob on labs:cmd with private donor): %v", err)
	}
	if bobOnCmd.GetPrecision() != codeIntelPrecisionHeuristic {
		t.Fatalf("unauthorized viewer must not reuse private slice SCIP index, got %+v", bobOnCmd)
	}
	aliceOnCmd, err := handlers.CodeIntel.GetFileCodeIntel(alice, &corev1.GetFileCodeIntelRequest{
		Slice:    cmdSliceRef,
		CommitId: "commit_1",
		Path:     "/labs/app/cmd/main.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(alice on labs:cmd with private donor): %v", err)
	}
	if aliceOnCmd.GetPrecision() != codeIntelPrecisionPrecise {
		t.Fatalf("authorized member should reuse private donor SCIP index, got %+v", aliceOnCmd)
	}
}
