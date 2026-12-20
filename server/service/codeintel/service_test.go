package codeintel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"testing"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var _ Ingester = (*Service)(nil)

func TestServiceValidationAndListEmpty(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	if _, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice: slice.GetRef(),
		Path:  "/acme/app/main.go",
		Line:  0,
		Col:   1,
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("ResolveSymbol invalid line = %v, want InvalidArgument", err)
	}

	listed, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{
		Slice: slice.GetRef(),
	})
	if err != nil {
		t.Fatalf("ListCodeIntelIndexes: %v", err)
	}
	if len(listed.GetIndexes()) != 0 {
		t.Fatalf("expected 0 indexes, got %d", len(listed.GetIndexes()))
	}

	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", nil, "user_alice", nil); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("IngestSCIPIndex empty data = %v, want InvalidArgument", err)
	}
}

func TestDeleteCodeIntelIndexDeletesR2Objects(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	sym := "scip-go gomod example.com/app v0.1.0 pkg/Run()."
	scipBytes := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "pkg/run.go",
				Language:     "go",
				Symbols: []internalcodeintel.SCIPSymbolInfo{
					{Symbol: sym, Kind: 17, DisplayName: "Run"},
				},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 9, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})

	idx1, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", scipBytes, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex idx1: %v", err)
	}
	idx2, err := svc.IngestSCIPIndex(ctx, slice, "commit_2", "", "", "", scipBytes, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex idx2: %v", err)
	}

	root1 := internalcodeintel.RootObjectKey(slice.GetId(), idx1.GetId())
	root2 := internalcodeintel.RootObjectKey(slice.GetId(), idx2.GetId())

	assertObjectExists := func(key string, wantExists bool) {
		t.Helper()
		rc, err := mem.Objects.Get(ctx, key, 0, 0)
		if wantExists {
			if err != nil {
				t.Fatalf("expected object %s to exist, got err=%v", key, err)
			}
			_ = rc.Close()
			return
		}
		if err == nil {
			_ = rc.Close()
			t.Fatalf("expected object %s to be deleted, but it still exists", key)
		}
		if !errors.Is(err, storage.ErrNotFound) && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("expected not-found for %s, got %v", key, err)
		}
	}

	assertObjectExists(root1+"/index.pack", true)
	assertObjectExists(root1+"/manifest.json.gz", true)
	assertObjectExists(root2+"/index.pack", true)
	assertObjectExists(root2+"/manifest.json.gz", true)

	if _, err := svc.DeleteCodeIntelIndex(ctx, &corev1.DeleteCodeIntelIndexRequest{Id: idx1.GetId()}); err != nil {
		t.Fatalf("DeleteCodeIntelIndex: %v", err)
	}

	assertObjectExists(root1+"/index.pack", false)
	assertObjectExists(root1+"/manifest.json.gz", false)
	assertObjectExists(root2+"/index.pack", true)
	assertObjectExists(root2+"/manifest.json.gz", true)
}

func TestIngestSCIPIndexPrunesSupersededPerIndexer(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	makeSCIP := func(tool, file string) []byte {
		sym := tool + " pkg/Run()."
		return internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
			Metadata: internalcodeintel.SCIPMetadata{ToolName: tool, ToolVersion: "0.1.0"},
			Documents: []internalcodeintel.SCIPDocument{{
				RelativePath: file,
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: sym, Kind: 17, DisplayName: "Run"}},
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition}},
			}},
		})
	}

	// Upload 1 TypeScript index and 5 Go indexes; only the newest 3 Go indexes +
	// the 1 TypeScript index should remain.
	tsIdx, err := svc.IngestSCIPIndex(ctx, slice, "commit_ts", "", "", "", makeSCIP("scip-typescript", "web/app.ts"), "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex ts: %v", err)
	}
	goIDs := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		idx, err := svc.IngestSCIPIndex(ctx, slice, "commit_go_"+string(rune('a'+i)), "", "", "", makeSCIP("scip-go", "pkg/run.go"), "user_alice", nil)
		if err != nil {
			t.Fatalf("IngestSCIPIndex go[%d]: %v", i, err)
		}
		goIDs = append(goIDs, idx.GetId())
	}

	listed, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{Slice: slice.GetRef()})
	if err != nil {
		t.Fatalf("ListCodeIntelIndexes: %v", err)
	}
	gotIDs := map[string]bool{}
	for _, idx := range listed.GetIndexes() {
		gotIDs[idx.GetId()] = true
	}
	if len(gotIDs) != maxRetainedIndexesPerSliceIndexer+1 {
		t.Fatalf("retained index count = %d, want %d (%v)", len(gotIDs), maxRetainedIndexesPerSliceIndexer+1, gotIDs)
	}
	if !gotIDs[tsIdx.GetId()] {
		t.Fatalf("expected scip-typescript index %s to be preserved", tsIdx.GetId())
	}
	for i, id := range goIDs {
		root := internalcodeintel.RootObjectKey(slice.GetId(), id)
		rc, getErr := mem.Objects.Get(ctx, root+"/index.pack", 0, 0)
		if getErr == nil {
			_ = rc.Close()
		}
		shouldKeep := i >= len(goIDs)-maxRetainedIndexesPerSliceIndexer
		if shouldKeep {
			if !gotIDs[id] || getErr != nil {
				t.Fatalf("expected recent go index[%d] %s to be retained (listed=%v, getErr=%v)", i, id, gotIDs[id], getErr)
			}
		} else {
			if gotIDs[id] || getErr == nil {
				t.Fatalf("expected superseded go index[%d] %s to be pruned (listed=%v, getErr=%v)", i, id, gotIDs[id], getErr)
			}
		}
	}
}

func TestMultiIndexPerSliceCoexistenceAndAncestry(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "okou")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "okou", Slice: "okou"}, []string{"/okou/okou"}, "public")

	putFile := func(p, content string) storage.FileEntry {
		sum := sha256.Sum256([]byte(content))
		h := "sha256:" + hex.EncodeToString(sum[:])
		mem.PutObject(objectstore.BlobKey(h), []byte(content))
		return storage.FileEntry{Path: p, BlobID: h, ContentHash: h, Mode: 0o644, Size: int64(len(content))}
	}

	tsContent := "export function startServer() {}\nstartServer();\n"
	rsContentV1 := "pub fn run_sandbox() {}\nfn main() { run_sandbox(); }\n"
	rsContentV2 := "// updated\npub fn run_sandbox() {}\nfn main() { run_sandbox(); }\n"

	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putFile("/okou/okou/turbo/apps/api/src/server.ts", tsContent),
		putFile("/okou/okou/crates/runner/src/main.rs", rsContentV1),
	}, []string{"/okou/okou/turbo/apps/api/src/server.ts", "/okou/okou/crates/runner/src/main.rs"})
	mem.PutCommitWithFiles("commit_2", []storage.FileEntry{
		putFile("/okou/okou/turbo/apps/api/src/server.ts", tsContent),
		putFile("/okou/okou/crates/runner/src/main.rs", rsContentV2),
	}, []string{"/okou/okou/crates/runner/src/main.rs"})

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	tsSym := "scip-typescript npm @okouai/api 1.0.0 src/`server.ts`/startServer()."
	tsSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "apps/api/src/server.ts",
			Language:     "typescript",
			Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: tsSym, Kind: 17, DisplayName: "startServer"}},
			Occurrences: []internalcodeintel.SCIPOccurrence{
				{StartLine: 1, StartCol: 17, EndLine: 1, EndCol: 28, Symbol: tsSym, SymbolRoles: internalcodeintel.RoleDefinition},
				{StartLine: 2, StartCol: 1, EndLine: 2, EndCol: 12, Symbol: tsSym, SymbolRoles: internalcodeintel.RoleReadAccess},
			},
		}},
	})
	rsSym := "rust-analyzer cargo runner 0.1.0 run_sandbox()."
	makeRustSCIP := func(defLine, refLine int32) []byte {
		return internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
			Metadata: internalcodeintel.SCIPMetadata{ToolName: "rust-analyzer", ToolVersion: "0.3.0"},
			Documents: []internalcodeintel.SCIPDocument{{
				RelativePath: "runner/src/main.rs",
				Language:     "rust",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: rsSym, Kind: 17, DisplayName: "run_sandbox"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: defLine, StartCol: 8, EndLine: defLine, EndCol: 19, Symbol: rsSym, SymbolRoles: internalcodeintel.RoleDefinition},
					{StartLine: refLine, StartCol: 13, EndLine: refLine, EndCol: 24, Symbol: rsSym, SymbolRoles: internalcodeintel.RoleReadAccess},
				},
			}},
		})
	}

	// Upload both TypeScript (turbo) and Rust (crates) indexes for commit_1.
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "turbo", "", "", tsSCIP, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex ts commit_1: %v", err)
	}
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "crates", "", "", makeRustSCIP(1, 2), "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex rs commit_1: %v", err)
	}

	// Both languages resolve precisely at commit_1 without shadowing each other.
	tsResp, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:    slice.GetRef(),
		CommitId: "commit_1",
		Path:     "/okou/okou/turbo/apps/api/src/server.ts",
		Line:     2,
		Col:      3,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol ts commit_1: %v", err)
	}
	if tsResp.GetPrecision() != PrecisionPrecise || tsResp.GetIndexerName() != "scip-typescript" || tsResp.GetDisplayName() != "startServer" {
		t.Fatalf("ts commit_1 resp = precision=%q indexer=%q display=%q", tsResp.GetPrecision(), tsResp.GetIndexerName(), tsResp.GetDisplayName())
	}

	rsResp, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:    slice.GetRef(),
		CommitId: "commit_1",
		Path:     "/okou/okou/crates/runner/src/main.rs",
		Line:     2,
		Col:      15,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol rs commit_1: %v", err)
	}
	if rsResp.GetPrecision() != PrecisionPrecise || rsResp.GetIndexerName() != "rust-analyzer" || rsResp.GetDisplayName() != "run_sandbox" {
		t.Fatalf("rs commit_1 resp = precision=%q indexer=%q display=%q", rsResp.GetPrecision(), rsResp.GetIndexerName(), rsResp.GetDisplayName())
	}

	// Upload only a newer Rust index for commit_2 (simulating a crates-only landing).
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_2", "crates", "", "", makeRustSCIP(2, 3), "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex rs commit_2: %v", err)
	}

	// Rust at commit_2 resolves precisely from commit_2; TypeScript at commit_2
	// walks ancestry to commit_1's TS index instead of getting shadowed by Rust.
	rsResp2, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:    slice.GetRef(),
		CommitId: "commit_2",
		Path:     "/okou/okou/crates/runner/src/main.rs",
		Line:     3,
		Col:      15,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol rs commit_2: %v", err)
	}
	if rsResp2.GetPrecision() != PrecisionPrecise || rsResp2.GetIndexedCommitId() != "commit_2" {
		t.Fatalf("rs commit_2 resp = precision=%q indexed_commit=%q", rsResp2.GetPrecision(), rsResp2.GetIndexedCommitId())
	}

	tsResp2, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:    slice.GetRef(),
		CommitId: "commit_2",
		Path:     "/okou/okou/turbo/apps/api/src/server.ts",
		Line:     2,
		Col:      3,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol ts commit_2: %v", err)
	}
	if tsResp2.GetPrecision() != PrecisionPreciseMapped || tsResp2.GetIndexedCommitId() != "commit_1" || tsResp2.GetIndexerName() != "scip-typescript" {
		t.Fatalf("ts commit_2 resp = precision=%q indexed_commit=%q indexer=%q", tsResp2.GetPrecision(), tsResp2.GetIndexedCommitId(), tsResp2.GetIndexerName())
	}
}

func TestIngestSCIPIndexPrunesPerIndexerAndPathPrefix(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "okou")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "okou", Slice: "okou"}, []string{"/okou/okou"}, "public")

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	makeTS := func(file string) []byte {
		sym := "scip-typescript npm pkg 1.0.0 " + file + "/Run()."
		return internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
			Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
			Documents: []internalcodeintel.SCIPDocument{{
				RelativePath: file,
				Language:     "typescript",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: sym, Kind: 17, DisplayName: "Run"}},
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition}},
			}},
		})
	}

	// Same indexer ("scip-typescript") on two distinct subtrees ("e2e" and "turbo"):
	// uploading 5 turbo indexes must not prune the e2e index.
	e2eIdx, err := svc.IngestSCIPIndex(ctx, slice, "commit_e2e", "e2e", "", "", makeTS("playwright/smoke.ts"), "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex e2e: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_turbo_"+string(rune('a'+i)), "turbo", "", "", makeTS("apps/api/src/index.ts"), "user_alice", nil); err != nil {
			t.Fatalf("IngestSCIPIndex turbo[%d]: %v", i, err)
		}
	}

	listed, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{Slice: slice.GetRef()})
	if err != nil {
		t.Fatalf("ListCodeIntelIndexes: %v", err)
	}
	gotIDs := map[string]bool{}
	for _, idx := range listed.GetIndexes() {
		gotIDs[idx.GetId()] = true
	}
	if len(gotIDs) != maxRetainedIndexesPerSliceIndexer+1 {
		t.Fatalf("retained index count = %d, want %d", len(gotIDs), maxRetainedIndexesPerSliceIndexer+1)
	}
	if !gotIDs[e2eIdx.GetId()] {
		t.Fatalf("expected e2e scip-typescript index %s to be preserved across turbo uploads", e2eIdx.GetId())
	}
}

func TestIngestSCIPDeltaAndLatestSCIPIndex(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "okou")
	sliceA := mem.PutSlice(&corev1.SliceRef{Account: "okou", Slice: "okou"}, []string{"/okou/okou"}, "public")
	sliceB := mem.PutSlice(&corev1.SliceRef{Account: "okou", Slice: "secret"}, []string{"/okou/secret"}, "private")

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	const (
		tsSymA = "scip-typescript npm @okou/core 1.0.0 a.ts/Alpha()."
		tsSymB = "scip-typescript npm @okou/core 1.0.0 b.ts/Beta()."
		rsSym  = "scip-rust cargo engine 0.1.0 lib/Run()."
	)

	baseTS := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "packages/core/a.ts",
				Language:     "typescript",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: tsSymA, Kind: 17, DisplayName: "Alpha"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 6, Symbol: tsSymA, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
			{
				RelativePath: "packages/core/b.ts",
				Language:     "typescript",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: tsSymB, Kind: 17, DisplayName: "Beta"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: tsSymB, SymbolRoles: internalcodeintel.RoleDefinition},
					{StartLine: 2, StartCol: 1, EndLine: 2, EndCol: 6, Symbol: tsSymA},
				},
			},
		},
	})
	baseRS := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "rust-analyzer", ToolVersion: "0.3.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "engine/src/lib.rs",
				Language:     "rust",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: rsSym, Kind: 17, DisplayName: "Run"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: rsSym, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})

	tsIdx1, err := svc.IngestSCIPIndex(ctx, sliceA, "commit_1", "turbo", "", "", baseTS, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex(ts): %v", err)
	}
	rsIdx1, err := svc.IngestSCIPIndex(ctx, sliceA, "commit_1", "crates", "", "", baseRS, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex(rs): %v", err)
	}
	secretIdx, err := svc.IngestSCIPIndex(ctx, sliceB, "commit_1", "", "", "", internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "keys.ts",
			Language:     "typescript",
			Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: "secret-sym", SymbolRoles: internalcodeintel.RoleDefinition}},
		}},
	}), "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex(secret): %v", err)
	}

	// LatestSCIPIndex returns distinct latest indexes per (indexer, pathPrefix).
	latestTS, err := svc.LatestSCIPIndex(ctx, sliceA, "scip-typescript", "turbo", nil)
	if err != nil || latestTS == nil || latestTS.Index.GetId() != tsIdx1.GetId() || latestTS.PathPrefix != "turbo" {
		t.Fatalf("LatestSCIPIndex(ts, turbo) = %+v, err=%v", latestTS, err)
	}
	latestRS, err := svc.LatestSCIPIndex(ctx, sliceA, "rust-analyzer", "crates", nil)
	if err != nil || latestRS == nil || latestRS.Index.GetId() != rsIdx1.GetId() || latestRS.PathPrefix != "crates" {
		t.Fatalf("LatestSCIPIndex(rs, crates) = %+v, err=%v", latestRS, err)
	}
	if none, err := svc.LatestSCIPIndex(ctx, sliceA, "scip-python", "py", nil); err != nil || none != nil {
		t.Fatalf("LatestSCIPIndex(missing) = %+v, err=%v; want nil", none, err)
	}

	// Delta upload with BaseIndexID="latest" (without specifying indexerName; auto-peeks scip-typescript).
	deltaTS := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "packages/core/a.ts",
				Language:     "typescript",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: tsSymA, Kind: 17, DisplayName: "Alpha", Documentation: []string{"Updated Alpha"}}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 4, StartCol: 1, EndLine: 4, EndCol: 6, Symbol: tsSymA, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})
	tsIdx2, err := svc.IngestSCIPDelta(ctx, sliceA, "commit_2", "turbo", "", "", deltaTS, DeltaIngestOptions{
		BaseIndexID:  "latest",
		DeletedPaths: []string{"packages/core/b.ts"},
	}, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPDelta(latest): %v", err)
	}
	if tsIdx2.GetDocumentCount() != 1 || tsIdx2.GetOccurrenceCount() != 1 {
		t.Fatalf("delta index counts = docs=%d occ=%d, want 1/1", tsIdx2.GetDocumentCount(), tsIdx2.GetOccurrenceCount())
	}

	// Verify commit_2 resolves updated Alpha at line 4, b.ts is gone, and crates Rust index is untouched.
	respA, err := svc.GetFileCodeIntel(ctx, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceA.GetRef(),
		CommitId: "commit_2",
		Path:     "/okou/okou/turbo/packages/core/a.ts",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(a.ts): %v", err)
	}
	if respA.GetPrecision() != PrecisionPrecise || len(respA.GetOccurrences()) != 1 || respA.GetOccurrences()[0].GetStartLine() != 4 {
		t.Fatalf("GetFileCodeIntel(a.ts) = %+v, want precise line 4", respA)
	}
	respRS, err := svc.GetFileCodeIntel(ctx, &corev1.GetFileCodeIntelRequest{
		Slice:    sliceA.GetRef(),
		CommitId: "commit_1",
		Path:     "/okou/okou/crates/engine/src/lib.rs",
	})
	if err != nil || respRS.GetPrecision() != PrecisionPrecise {
		t.Fatalf("GetFileCodeIntel(lib.rs) = %+v, err=%v; want precise", respRS, err)
	}

	// Delta by BaseCommitID works.
	tsIdx3, err := svc.IngestSCIPDelta(ctx, sliceA, "commit_3", "turbo", "scip-typescript", "", deltaTS, DeltaIngestOptions{
		BaseCommitID: "commit_2",
	}, "user_alice", nil)
	if err != nil || tsIdx3.GetDocumentCount() != 1 {
		t.Fatalf("IngestSCIPDelta(base_commit_id) = %+v, err=%v", tsIdx3, err)
	}

	// Security: cross-slice BaseIndexID must return NotFound (never leak or clone another slice's index).
	if _, err := svc.IngestSCIPDelta(ctx, sliceA, "commit_4", "", "", "", deltaTS, DeltaIngestOptions{
		BaseIndexID: secretIdx.GetId(),
	}, "user_alice", nil); status.Code(err) != codes.NotFound {
		t.Fatalf("cross-slice BaseIndexID err = %v, want NotFound", err)
	}

	// Missing base must return NotFound (never silently overwrite full index with partial delta).
	if _, err := svc.IngestSCIPDelta(ctx, sliceA, "commit_4", "nonexistent", "", "", deltaTS, DeltaIngestOptions{
		BaseIndexID: "latest",
	}, "user_alice", nil); status.Code(err) != codes.NotFound {
		t.Fatalf("missing base err = %v, want NotFound", err)
	}
}
