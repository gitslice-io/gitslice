package codeintel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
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

	symShared := "scip-go gomod example.com/app v0.1.0 pkg/Run()."
	symOnly1 := "scip-go gomod example.com/app v0.1.0 pkg/OnlyOne()."
	symOnly2 := "scip-go gomod example.com/app v0.1.0 pkg/OnlyTwo()."
	sharedDoc := internalcodeintel.SCIPDocument{
		RelativePath: "pkg/run.go",
		Language:     "go",
		Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symShared, Kind: 17, DisplayName: "Run"}},
		Occurrences: []internalcodeintel.SCIPOccurrence{
			{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 9, Symbol: symShared, SymbolRoles: internalcodeintel.RoleDefinition},
		},
	}
	scip1 := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			sharedDoc,
			{
				RelativePath: "pkg/only1.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symOnly1, Kind: 17, DisplayName: "OnlyOne"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 13, Symbol: symOnly1, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})
	scip2 := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			sharedDoc,
			{
				RelativePath: "pkg/only2.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symOnly2, Kind: 17, DisplayName: "OnlyTwo"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 2, StartCol: 6, EndLine: 2, EndCol: 13, Symbol: symOnly2, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})

	idx1, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", scip1, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex idx1: %v", err)
	}
	idx2, err := svc.IngestSCIPIndex(ctx, slice, "commit_2", "", "", "", scip2, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex idx2: %v", err)
	}

	root1 := internalcodeintel.RootObjectKey(slice.GetId(), idx1.GetId())
	root2 := internalcodeintel.RootObjectKey(slice.GetId(), idx2.GetId())

	m1, err := svc.shards().GetManifest(ctx, root1)
	if err != nil || m1 == nil || !m1.IsSupported() {
		t.Fatalf("GetManifest(root1) = %+v, err=%v; want supported manifest", m1, err)
	}
	m2, err := svc.shards().GetManifest(ctx, root2)
	if err != nil || m2 == nil || !m2.IsSupported() {
		t.Fatalf("GetManifest(root2) = %+v, err=%v; want supported manifest", m2, err)
	}
	sharedDocKey := m1.FileBlobs["/acme/app/pkg/run.go"].Key
	if sharedDocKey == "" || sharedDocKey != m2.FileBlobs["/acme/app/pkg/run.go"].Key {
		t.Fatalf("expected shared CAS doc key for pkg/run.go across idx1 and idx2, got %q vs %q", sharedDocKey, m2.FileBlobs["/acme/app/pkg/run.go"].Key)
	}
	only1DocKey := m1.FileBlobs["/acme/app/pkg/only1.go"].Key
	only2DocKey := m2.FileBlobs["/acme/app/pkg/only2.go"].Key
	if only1DocKey == "" || only2DocKey == "" {
		t.Fatalf("expected unique CAS doc keys, got only1=%q only2=%q", only1DocKey, only2DocKey)
	}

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

	assertObjectExists(root1+"/manifest.json.gz", true)
	assertObjectExists(root2+"/manifest.json.gz", true)
	assertObjectExists(sharedDocKey, true)
	assertObjectExists(only1DocKey, true)
	assertObjectExists(only2DocKey, true)

	// Deleting idx1 removes its manifest and unreferenced unique CAS blob while
	// preserving shared CAS blobs still referenced by idx2.
	if _, err := svc.DeleteCodeIntelIndex(ctx, &corev1.DeleteCodeIntelIndexRequest{Id: idx1.GetId()}); err != nil {
		t.Fatalf("DeleteCodeIntelIndex(idx1): %v", err)
	}

	assertObjectExists(root1+"/manifest.json.gz", false)
	assertObjectExists(only1DocKey, false)
	assertObjectExists(sharedDocKey, true)
	assertObjectExists(only2DocKey, true)
	assertObjectExists(root2+"/manifest.json.gz", true)

	// Deleting idx2 now cleans up the shared CAS blob, only2 blob, and all symbol buckets.
	if _, err := svc.DeleteCodeIntelIndex(ctx, &corev1.DeleteCodeIntelIndexRequest{Id: idx2.GetId()}); err != nil {
		t.Fatalf("DeleteCodeIntelIndex(idx2): %v", err)
	}

	assertObjectExists(root2+"/manifest.json.gz", false)
	assertObjectExists(sharedDocKey, false)
	assertObjectExists(only2DocKey, false)
	for _, bKey := range m2.SymbolBucketKeys {
		assertObjectExists(bKey, false)
	}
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

	makeSCIP := func(tool, file string, line int32) []byte {
		sym := tool + " pkg/Run()."
		commonSym := tool + " pkg/Common()."
		return internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
			Metadata: internalcodeintel.SCIPMetadata{ToolName: tool, ToolVersion: "0.1.0"},
			Documents: []internalcodeintel.SCIPDocument{
				{
					RelativePath: file,
					Language:     "go",
					Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: sym, Kind: 17, DisplayName: "Run"}},
					Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: line, StartCol: 1, EndLine: line, EndCol: 4, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition}},
				},
				{
					RelativePath: "pkg/common_" + tool + ".go",
					Language:     "go",
					Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: commonSym, Kind: 17, DisplayName: "Common"}},
					Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 7, Symbol: commonSym, SymbolRoles: internalcodeintel.RoleDefinition}},
				},
			},
		})
	}

	// Upload 1 TypeScript index and 5 Go indexes; only the newest 3 Go indexes +
	// the 1 TypeScript index should remain.
	tsIdx, err := svc.IngestSCIPIndex(ctx, slice, "commit_ts", "", "", "", makeSCIP("scip-typescript", "web/app.ts", 1), "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex ts: %v", err)
	}
	goIDs := make([]string, 0, 5)
	uniqueDocKeys := make([]string, 0, 5)
	var sharedGoDocKey string
	for i := 0; i < 5; i++ {
		idx, err := svc.IngestSCIPIndex(ctx, slice, "commit_go_"+string(rune('a'+i)), "", "", "", makeSCIP("scip-go", "pkg/run.go", int32(i+1)), "user_alice", nil)
		if err != nil {
			t.Fatalf("IngestSCIPIndex go[%d]: %v", i, err)
		}
		goIDs = append(goIDs, idx.GetId())
		m, merr := svc.shards().GetManifest(ctx, internalcodeintel.RootObjectKey(slice.GetId(), idx.GetId()))
		if merr != nil || m == nil {
			t.Fatalf("GetManifest go[%d]: %v", i, merr)
		}
		uniqueDocKeys = append(uniqueDocKeys, m.FileBlobs["/acme/app/pkg/run.go"].Key)
		sharedGoDocKey = m.FileBlobs["/acme/app/pkg/common_scip-go.go"].Key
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
	// Shared CAS blob referenced by retained Go indexes must still exist.
	if rc, err := mem.Objects.Get(ctx, sharedGoDocKey, 0, 0); err != nil {
		t.Fatalf("expected shared CAS blob %s to be preserved across pruning, got err=%v", sharedGoDocKey, err)
	} else {
		_ = rc.Close()
	}
	for i, id := range goIDs {
		root := internalcodeintel.RootObjectKey(slice.GetId(), id)
		rc, getErr := mem.Objects.Get(ctx, root+"/manifest.json.gz", 0, 0)
		if getErr == nil {
			_ = rc.Close()
		}
		docRC, docErr := mem.Objects.Get(ctx, uniqueDocKeys[i], 0, 0)
		if docErr == nil {
			_ = docRC.Close()
		}
		shouldKeep := i >= len(goIDs)-maxRetainedIndexesPerSliceIndexer
		if shouldKeep {
			if !gotIDs[id] || getErr != nil || docErr != nil {
				t.Fatalf("expected recent go index[%d] %s to be retained (listed=%v, manifestErr=%v, docErr=%v)", i, id, gotIDs[id], getErr, docErr)
			}
		} else {
			if gotIDs[id] || getErr == nil || docErr == nil {
				t.Fatalf("expected superseded go index[%d] %s and its unreferenced CAS doc blob to be pruned (listed=%v, manifestErr=%v, docErr=%v)", i, id, gotIDs[id], getErr, docErr)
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

func putTestFile(mem *memory.Stores, p, content string) storage.FileEntry {
	sum := sha256.Sum256([]byte(content))
	h := "sha256:" + hex.EncodeToString(sum[:])
	mem.PutObject(objectstore.BlobKey(h), []byte(content))
	return storage.FileEntry{Path: p, BlobID: h, ContentHash: h, Mode: 0o644, Size: int64(len(content))}
}

func putTestFileEdit(mem *memory.Stores, p, content string) *corev1.FileEdit {
	fe := putTestFile(mem, p, content)
	return &corev1.FileEdit{
		Op:          "upsert",
		Path:        fe.Path,
		ContentHash: fe.ContentHash,
		Mode:        fe.Mode,
	}
}

func TestManifestWithinAllowPath(t *testing.T) {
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
	scip := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "pkg/run.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: sym, Kind: 17, DisplayName: "Run"}},
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition}},
			},
			{
				RelativePath: "secret/keys.go",
				Language:     "go",
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: sym}},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", scip, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex: %v", err)
	}

	// Restrict allowPath to exclude /acme/app/secret/*: LatestSCIPIndex must not return the index.
	latest, err := svc.LatestSCIPIndex(ctx, slice, "scip-go", "", func(p string) bool {
		return !strings.HasPrefix(p, "/acme/app/secret/")
	})
	if err != nil {
		t.Fatalf("LatestSCIPIndex: %v", err)
	}
	if latest != nil {
		t.Fatalf("expected nil LatestSCIPIndex when manifest FileBlobs violates allowPath, got %+v", latest)
	}
}

func TestConcurrentIngestSCIPDeltaSerialization(t *testing.T) {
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
		Leases:      mem.Coordinator,
		NodeID:      "node-test",
	}

	baseSym := "scip-go gomod example.com/app v0.1.0 pkg/Base()."
	baseSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "pkg/base.go",
			Language:     "go",
			Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: baseSym, Kind: 17, DisplayName: "Base"}},
			Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: baseSym, SymbolRoles: internalcodeintel.RoleDefinition}},
		}},
	})
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_base", "", "", "", baseSCIP, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			sym := fmt.Sprintf("scip-go gomod example.com/app v0.1.0 pkg/Func%d().", i)
			delta := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
				Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
				Documents: []internalcodeintel.SCIPDocument{{
					RelativePath: fmt.Sprintf("pkg/f%d.go", i),
					Language:     "go",
					Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: sym, Kind: 17, DisplayName: fmt.Sprintf("Func%d", i)}},
					Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 6, Symbol: sym, SymbolRoles: internalcodeintel.RoleDefinition}},
				}},
			})
			_, err := svc.IngestSCIPDelta(ctx, slice, fmt.Sprintf("commit_d%d", i), "", "", "", delta, DeltaIngestOptions{
				BaseIndexID: "latest",
			}, "user_alice", nil)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent IngestSCIPDelta failed: %v", err)
	}

	latest, err := svc.LatestSCIPIndex(ctx, slice, "scip-go", "", nil)
	if err != nil || latest == nil {
		t.Fatalf("LatestSCIPIndex = %+v, err=%v", latest, err)
	}
	if latest.Index.GetDocumentCount() != workers+1 {
		t.Fatalf("latest document_count = %d, want %d (lost update detected)", latest.Index.GetDocumentCount(), workers+1)
	}
	manifest, err := svc.shards().GetManifest(ctx, internalcodeintel.RootObjectKey(slice.GetId(), latest.Index.GetId()))
	if err != nil || manifest == nil {
		t.Fatalf("GetManifest(latest): %v", err)
	}
	if !manifest.HasFilePath("/acme/app/pkg/base.go") {
		t.Fatalf("missing /acme/app/pkg/base.go in latest manifest")
	}
	for i := 0; i < workers; i++ {
		p := fmt.Sprintf("/acme/app/pkg/f%d.go", i)
		if !manifest.HasFilePath(p) {
			t.Fatalf("missing %s in latest manifest after concurrent delta uploads", p)
		}
	}
}

func TestHybridEditedFileGetFileCodeIntel(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	v1 := "package pkg\n\nfunc Existing() {}\n"
	v2 := "package pkg\n\nfunc NewHelper() {}\n\nfunc Existing() {}\n"
	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/app.go", v1),
	}, []string{"/acme/app/pkg/app.go"})
	mem.PutCommitWithFiles("commit_2", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/app.go", v2),
	}, []string{"/acme/app/pkg/app.go"})

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	symExisting := "scip-go gomod example.com/app v0.1.0 pkg/Existing()."
	scip := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "pkg/app.go",
			Language:     "go",
			Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symExisting, Kind: 17, DisplayName: "Existing"}},
			Occurrences: []internalcodeintel.SCIPOccurrence{
				{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 14, Symbol: symExisting, SymbolRoles: internalcodeintel.RoleDefinition},
			},
		}},
	})
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", scip, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex: %v", err)
	}

	resp, err := svc.GetFileCodeIntel(ctx, &corev1.GetFileCodeIntelRequest{
		Slice:    slice.GetRef(),
		CommitId: "commit_2",
		Path:     "/acme/app/pkg/app.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(commit_2): %v", err)
	}
	if resp.GetPrecision() != PrecisionPreciseMapped {
		t.Fatalf("resp.Precision = %q, want %q", resp.GetPrecision(), PrecisionPreciseMapped)
	}

	var sawPreciseExisting, sawHeuristicNew bool
	for _, occ := range resp.GetOccurrences() {
		if occ.GetStartLine() == 5 && occ.GetSymbol() == symExisting && occ.GetPrecision() == PrecisionPreciseMapped {
			sawPreciseExisting = true
		}
		if occ.GetStartLine() == 3 && occ.GetPrecision() == PrecisionHeuristic {
			sawHeuristicNew = true
		}
		if occ.GetStartLine() == 5 && occ.GetPrecision() == PrecisionHeuristic {
			t.Fatalf("unexpected heuristic occurrence on precise-mapped line 5: %+v", occ)
		}
	}
	if !sawPreciseExisting {
		t.Fatalf("expected precise_mapped occurrence for Existing at shifted line 5; got %+v", resp.GetOccurrences())
	}
	if !sawHeuristicNew {
		t.Fatalf("expected heuristic occurrence for NewHelper at newly added line 3; got %+v", resp.GetOccurrences())
	}
}

func TestCrossFileDraftDiffMapping(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	fileA := "package pkg\n\nfunc Caller() { TargetFunc() }\n"
	fileBV1 := "package pkg\n\nfunc TargetFunc() {}\n"
	fileBV2 := "package pkg\n\n// comment 1\n// comment 2\n// comment 3\nfunc TargetFunc() {}\n"
	fileCV1 := "package pkg\n\nfunc Other() { TargetFunc() }\n"

	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/a.go", fileA),
		putTestFile(mem, "/acme/app/pkg/b.go", fileBV1),
		putTestFile(mem, "/acme/app/pkg/c.go", fileCV1),
	}, []string{"/acme/app/pkg/a.go", "/acme/app/pkg/b.go", "/acme/app/pkg/c.go"})

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		BaseCommitId:   "commit_1",
		Title:          "Shift b.go and delete c.go",
	})
	if err != nil {
		t.Fatalf("Changesets.Create: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: "commit_1",
		FileEdits: []*corev1.FileEdit{
			putTestFileEdit(mem, "/acme/app/pkg/b.go", fileBV2),
			{Op: "delete", Path: "/acme/app/pkg/c.go"},
		},
	})
	if err != nil {
		t.Fatalf("Changesets.AddPatchset: %v", err)
	}

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	symTarget := "scip-go gomod example.com/app v0.1.0 pkg/TargetFunc()."
	scip := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "pkg/a.go",
				Language:     "go",
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 17, EndLine: 3, EndCol: 27, Symbol: symTarget, SymbolRoles: internalcodeintel.RoleReadAccess},
				},
			},
			{
				RelativePath: "pkg/b.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symTarget, Kind: 17, DisplayName: "TargetFunc"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 16, Symbol: symTarget, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
			{
				RelativePath: "pkg/c.go",
				Language:     "go",
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 16, EndLine: 3, EndCol: 26, Symbol: symTarget, SymbolRoles: internalcodeintel.RoleReadAccess},
				},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", scip, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex: %v", err)
	}

	resp, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:       slice.GetRef(),
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/pkg/a.go",
		Line:        3,
		Col:         19,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol: %v", err)
	}
	if resp.GetPrecision() != PrecisionPreciseMapped {
		t.Fatalf("Precision = %q, want %q", resp.GetPrecision(), PrecisionPreciseMapped)
	}
	if len(resp.GetDefinitions()) != 1 {
		t.Fatalf("Definitions count = %d, want 1 (%+v)", len(resp.GetDefinitions()), resp.GetDefinitions())
	}
	def := resp.GetDefinitions()[0]
	if def.GetPath() != "/acme/app/pkg/b.go" || def.GetStartLine() != 6 {
		t.Fatalf("projected def = %s:%d, want /acme/app/pkg/b.go:6", def.GetPath(), def.GetStartLine())
	}
	if !strings.Contains(def.GetLinePreview(), "func TargetFunc()") {
		t.Fatalf("projected def LinePreview = %q, want live TargetFunc line", def.GetLinePreview())
	}
	for _, ref := range resp.GetReferences() {
		if ref.GetPath() == "/acme/app/pkg/c.go" {
			t.Fatalf("expected reference in deleted pkg/c.go to be dropped, got %+v", ref)
		}
	}
	if len(resp.GetReferences()) != 1 || resp.GetReferences()[0].GetPath() != "/acme/app/pkg/a.go" {
		t.Fatalf("References = %+v, want only /acme/app/pkg/a.go", resp.GetReferences())
	}
}

func TestDraftAwareTier1Fallback(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	existing := "package pkg\n\nfunc Existing() {}\n"
	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/existing.go", existing),
	}, []string{"/acme/app/pkg/existing.go"})

	newUtil := "package util\n\nfunc DraftMagicValue(x int) int {\n\treturn x + 1\n}\n"
	caller := "package app\n\nimport \"example.com/acme/app/util\"\n\nfunc Main() int {\n\treturn util.DraftMagicValue(41)\n}\n"

	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		BaseCommitId:   "commit_1",
		Title:          "Add DraftMagicValue across packages",
	})
	if err != nil {
		t.Fatalf("Changesets.Create: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: "commit_1",
		FileEdits: []*corev1.FileEdit{
			putTestFileEdit(mem, "/acme/app/util/newutil.go", newUtil),
			putTestFileEdit(mem, "/acme/app/app/caller.go", caller),
		},
	})
	if err != nil {
		t.Fatalf("Changesets.AddPatchset: %v", err)
	}

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	resp, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:       slice.GetRef(),
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/app/caller.go",
		Line:        6,
		Col:         16, // on DraftMagicValue
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(draft Tier-1): %v", err)
	}
	if resp.GetPrecision() != PrecisionHeuristic {
		t.Fatalf("Precision = %q, want %q", resp.GetPrecision(), PrecisionHeuristic)
	}
	if len(resp.GetDefinitions()) == 0 {
		t.Fatalf("expected DraftMagicValue definition from draft patchset, got none (%+v)", resp)
	}
	def := resp.GetDefinitions()[0]
	if def.GetPath() != "/acme/app/util/newutil.go" || def.GetStartLine() != 3 {
		t.Fatalf("definition = %s:%d, want /acme/app/util/newutil.go:3", def.GetPath(), def.GetStartLine())
	}
}

func TestIngestSCIPOverlayAndPreciseDraftResolution(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")
	otherSlice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "secret"}, []string{"/acme/secret"}, "private")

	fileA := "package pkg\n\nfunc Alpha() { Beta() }\n"
	fileBV1 := "package pkg\n\nfunc Beta() {}\n"
	fileBV2 := "package pkg\n\n// draft edit\n// line 4\n// line 5\n// line 6\n// line 7\n// line 8\n// line 9\nfunc Beta() { Gamma() }\nfunc Gamma() {}\n"
	fileGone := "package pkg\n\nfunc Gone() {}\n"

	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/a.go", fileA),
		putTestFile(mem, "/acme/app/pkg/b.go", fileBV1),
		putTestFile(mem, "/acme/app/pkg/gone.go", fileGone),
	}, []string{"/acme/app/pkg/a.go", "/acme/app/pkg/b.go", "/acme/app/pkg/gone.go"})
	cs, err := mem.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.GetRef(),
		BaseCommitId:   "commit_1",
		Title:          "Precise draft overlay",
	})
	if err != nil {
		t.Fatalf("Changesets.Create: %v", err)
	}
	ps, err := mem.Changesets.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: "commit_1",
		FileEdits: []*corev1.FileEdit{
			putTestFileEdit(mem, "/acme/app/pkg/b.go", fileBV2),
			{Op: "delete", Path: "/acme/app/pkg/gone.go"},
		},
	})
	if err != nil {
		t.Fatalf("Changesets.AddPatchset: %v", err)
	}
	draftTree := ps.GetResultTreeId()

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	const (
		symAlpha = "scip-go gomod example.com/app v0.1.0 pkg/Alpha()."
		symBeta  = "scip-go gomod example.com/app v0.1.0 pkg/Beta()."
		symGamma = "scip-go gomod example.com/app v0.1.0 pkg/Gamma()."
		symGone  = "scip-go gomod example.com/app v0.1.0 pkg/Gone()."
	)
	baseSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "pkg/a.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symAlpha, Kind: 17, DisplayName: "Alpha"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 11, Symbol: symAlpha, SymbolRoles: internalcodeintel.RoleDefinition},
					{StartLine: 3, StartCol: 16, EndLine: 3, EndCol: 20, Symbol: symBeta, SymbolRoles: internalcodeintel.RoleReadAccess},
				},
			},
			{
				RelativePath: "pkg/b.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symBeta, Kind: 17, DisplayName: "Beta"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 10, Symbol: symBeta, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
			{
				RelativePath: "pkg/gone.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symGone, Kind: 17, DisplayName: "Gone"}},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 10, Symbol: symGone, SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", baseSCIP, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex(base): %v", err)
	}
	secretIdx, err := svc.IngestSCIPIndex(ctx, otherSlice, "commit_1", "", "", "", internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "secret.go",
			Language:     "go",
			Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: "secret-sym", SymbolRoles: internalcodeintel.RoleDefinition}},
		}},
	}), "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex(secret): %v", err)
	}

	overlaySCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "pkg/b.go",
			Language:     "go",
			Symbols: []internalcodeintel.SCIPSymbolInfo{
				{Symbol: symBeta, Kind: 17, DisplayName: "Beta", Documentation: []string{"Updated Beta doc"}},
				{Symbol: symGamma, Kind: 17, DisplayName: "Gamma"},
			},
			Occurrences: []internalcodeintel.SCIPOccurrence{
				{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 10, Symbol: symBeta, SymbolRoles: internalcodeintel.RoleDefinition},
				{StartLine: 10, StartCol: 15, EndLine: 10, EndCol: 20, Symbol: symGamma, SymbolRoles: internalcodeintel.RoleReadAccess},
				{StartLine: 11, StartCol: 6, EndLine: 11, EndCol: 11, Symbol: symGamma, SymbolRoles: internalcodeintel.RoleDefinition},
			},
		}},
	})

	// Security: cross-slice BaseIndexID must fail with NotFound.
	if _, err := svc.IngestSCIPOverlay(ctx, slice, "", "", "", overlaySCIP, OverlayIngestOptions{
		RootTreeID:  draftTree,
		BaseIndexID: secretIdx.GetId(),
	}, "user_alice", nil); status.Code(err) != codes.NotFound {
		t.Fatalf("cross-slice overlay BaseIndexID err = %v, want NotFound", err)
	}

	ovInfo, err := svc.IngestSCIPOverlay(ctx, slice, "", "", "", overlaySCIP, OverlayIngestOptions{
		RootTreeID:   draftTree,
		BaseIndexID:  "latest",
		DeletedPaths: []string{"pkg/gone.go"},
	}, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPOverlay: %v", err)
	}
	if ovInfo.DocumentCount != 1 || ovInfo.OccurrenceCount != 3 || ovInfo.BaseCommitID != "commit_1" {
		t.Fatalf("OverlayInfo = %+v", ovInfo)
	}

	// 1. GetFileCodeIntel on overlay-indexed draft file returns PrecisionPrecise.
	fileResp, err := svc.GetFileCodeIntel(ctx, &corev1.GetFileCodeIntelRequest{
		Slice:       slice.GetRef(),
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/pkg/b.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(draft b.go): %v", err)
	}
	if fileResp.GetPrecision() != PrecisionPrecise || len(fileResp.GetOccurrences()) != 3 {
		t.Fatalf("GetFileCodeIntel(draft b.go) = precision=%q occs=%d, want precise/3", fileResp.GetPrecision(), len(fileResp.GetOccurrences()))
	}

	// 2. ResolveSymbol on Beta in draft b.go returns PrecisionPrecise with merged base ref in a.go!
	betaResp, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:       slice.GetRef(),
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/pkg/b.go",
		Line:        10,
		Col:         7,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(draft b.go Beta): %v", err)
	}
	if betaResp.GetPrecision() != PrecisionPrecise || len(betaResp.GetDefinitions()) != 1 || betaResp.GetDefinitions()[0].GetStartLine() != 10 {
		t.Fatalf("Beta resolve = precision=%q defs=%+v, want precise line 10", betaResp.GetPrecision(), betaResp.GetDefinitions())
	}
	if len(betaResp.GetReferences()) != 1 || betaResp.GetReferences()[0].GetPath() != "/acme/app/pkg/a.go" {
		t.Fatalf("Beta refs = %+v, want preserved ref in /acme/app/pkg/a.go", betaResp.GetReferences())
	}

	// 3. ResolveSymbol on Beta from UNCHANGED pkg/a.go in draft merges the overlay's new line 10!
	fromAResp, err := svc.ResolveSymbol(ctx, &corev1.ResolveSymbolRequest{
		Slice:       slice.GetRef(),
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/pkg/a.go",
		Line:        3,
		Col:         17,
	})
	if err != nil {
		t.Fatalf("ResolveSymbol(draft a.go -> Beta): %v", err)
	}
	if len(fromAResp.GetDefinitions()) != 1 || fromAResp.GetDefinitions()[0].GetPath() != "/acme/app/pkg/b.go" || fromAResp.GetDefinitions()[0].GetStartLine() != 10 {
		t.Fatalf("Beta def from unchanged a.go = %+v, want /acme/app/pkg/b.go:10", fromAResp.GetDefinitions())
	}
	if !strings.Contains(fromAResp.GetDefinitions()[0].GetLinePreview(), "Gamma()") {
		t.Fatalf("Beta def preview = %q, want live draft preview", fromAResp.GetDefinitions()[0].GetLinePreview())
	}

	// 4. File deleted in overlay must not serve stale base SCIP.
	goneResp, err := svc.GetFileCodeIntel(ctx, &corev1.GetFileCodeIntelRequest{
		Slice:       slice.GetRef(),
		ChangesetId: cs.GetId(),
		PatchsetId:  ps.GetId(),
		Path:        "/acme/app/pkg/gone.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(gone.go): %v", err)
	}
	if len(goneResp.GetOccurrences()) != 0 {
		t.Fatalf("expected 0 occurrences for overlay-deleted file, got %+v", goneResp.GetOccurrences())
	}
}

func TestFastForwardCommitNonCodeDeleteAndOverlayPromotion(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "public")

	fileAV1 := "package pkg\n\nfunc Alpha() {}\n"
	fileAV2 := "package pkg\n\n// updated\n// line 4\n// line 5\n// line 6\n// line 7\nfunc Alpha() {}\n"
	fileB := "package pkg\n\nfunc Beta() {}\n"

	// Commit 1: base code files + README.
	mem.PutCommitWithFiles("commit_1", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/a.go", fileAV1),
		putTestFile(mem, "/acme/app/pkg/b.go", fileB),
		putTestFile(mem, "/acme/app/README.md", "# v1\n"),
	}, []string{"/acme/app/pkg/a.go", "/acme/app/pkg/b.go", "/acme/app/README.md"})

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
		Leases:      mem.Coordinator,
		NodeID:      "node-ff",
	}

	const (
		symAlpha = "scip-go gomod example.com/app v0.1.0 pkg/Alpha()."
		symBeta  = "scip-go gomod example.com/app v0.1.0 pkg/Beta()."
	)
	baseSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "pkg/a.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symAlpha, Kind: 17, DisplayName: "Alpha"}},
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 11, Symbol: symAlpha, SymbolRoles: internalcodeintel.RoleDefinition}},
			},
			{
				RelativePath: "pkg/b.go",
				Language:     "go",
				Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symBeta, Kind: 17, DisplayName: "Beta"}},
				Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 10, Symbol: symBeta, SymbolRoles: internalcodeintel.RoleDefinition}},
			},
		},
	})
	idx1, err := svc.IngestSCIPIndex(ctx, slice, "commit_1", "", "", "", baseSCIP, "user_alice", nil)
	if err != nil {
		t.Fatalf("IngestSCIPIndex(commit_1): %v", err)
	}
	m1, err := svc.shards().GetManifest(ctx, internalcodeintel.RootObjectKey(slice.GetId(), idx1.GetId()))
	if err != nil || m1 == nil {
		t.Fatalf("GetManifest(idx1): %v", err)
	}

	// Case A1: Docs-only commit (README.md changed) -> zero-I/O manifest fast-forward!
	mem.PutCommitWithFiles("commit_2", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/a.go", fileAV1),
		putTestFile(mem, "/acme/app/pkg/b.go", fileB),
		putTestFile(mem, "/acme/app/README.md", "# v2 docs\n"),
	}, []string{"/acme/app/README.md"})
	if err := svc.FastForwardCommit(ctx, "refs/heads/main", "commit_2"); err != nil {
		t.Fatalf("FastForwardCommit(commit_2): %v", err)
	}
	listed2, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{Slice: slice.GetRef(), CommitId: "commit_2"})
	if err != nil || len(listed2.GetIndexes()) != 1 {
		t.Fatalf("expected 1 fast-forwarded index at commit_2, got %+v, err=%v", listed2.GetIndexes(), err)
	}
	idx2 := listed2.GetIndexes()[0]
	if idx2.GetUploadedBySubjectId() != fastForwardSubjectID || idx2.GetDocumentCount() != 2 {
		t.Fatalf("commit_2 fast-forward index = %+v", idx2)
	}
	m2, err := svc.shards().GetManifest(ctx, internalcodeintel.RootObjectKey(slice.GetId(), idx2.GetId()))
	if err != nil || m2.FileBlobs["/acme/app/pkg/a.go"].Key != m1.FileBlobs["/acme/app/pkg/a.go"].Key {
		t.Fatalf("expected commit_2 fast-forward to share CAS blob key with commit_1")
	}

	// Case A2: Delete-only commit (pkg/b.go deleted) -> O(deleted) fast-forward!
	mem.PutCommitWithFiles("commit_3", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/a.go", fileAV1),
		putTestFile(mem, "/acme/app/README.md", "# v2 docs\n"),
	}, []string{"/acme/app/pkg/b.go"})
	if err := svc.FastForwardCommit(ctx, "refs/heads/main", "commit_3"); err != nil {
		t.Fatalf("FastForwardCommit(commit_3): %v", err)
	}
	listed3, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{Slice: slice.GetRef(), CommitId: "commit_3"})
	if err != nil || len(listed3.GetIndexes()) != 1 {
		t.Fatalf("expected 1 delete fast-forward index at commit_3, got %+v, err=%v", listed3.GetIndexes(), err)
	}
	if listed3.GetIndexes()[0].GetDocumentCount() != 1 {
		t.Fatalf("commit_3 document_count = %d, want 1", listed3.GetIndexes()[0].GetDocumentCount())
	}

	// Case B: Landed code commit with pre-indexed draft overlay -> instant overlay promotion!
	mem.PutCommitWithFiles("commit_4", []storage.FileEntry{
		putTestFile(mem, "/acme/app/pkg/a.go", fileAV2),
		putTestFile(mem, "/acme/app/README.md", "# v2 docs\n"),
	}, []string{"/acme/app/pkg/a.go"})
	landedTree4, err := mem.Repository.RootTreeForCommit(ctx, "commit_4")
	if err != nil {
		t.Fatalf("RootTreeForCommit(commit_4): %v", err)
	}
	overlaySCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []internalcodeintel.SCIPDocument{{
			RelativePath: "pkg/a.go",
			Language:     "go",
			Symbols:      []internalcodeintel.SCIPSymbolInfo{{Symbol: symAlpha, Kind: 17, DisplayName: "Alpha", Documentation: []string{"Promoted Alpha"}}},
			Occurrences:  []internalcodeintel.SCIPOccurrence{{StartLine: 8, StartCol: 6, EndLine: 8, EndCol: 11, Symbol: symAlpha, SymbolRoles: internalcodeintel.RoleDefinition}},
		}},
	})
	if _, err := svc.IngestSCIPOverlay(ctx, slice, "", "", "", overlaySCIP, OverlayIngestOptions{
		RootTreeID:   landedTree4,
		BaseCommitID: "commit_3",
	}, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPOverlay(commit_4): %v", err)
	}

	if err := svc.FastForwardCommit(ctx, "refs/heads/main", "commit_4"); err != nil {
		t.Fatalf("FastForwardCommit(commit_4): %v", err)
	}
	listed4, err := svc.ListCodeIntelIndexes(ctx, &corev1.ListCodeIntelIndexesRequest{Slice: slice.GetRef(), CommitId: "commit_4"})
	if err != nil || len(listed4.GetIndexes()) != 1 {
		t.Fatalf("expected 1 promoted index at commit_4, got %+v, err=%v", listed4.GetIndexes(), err)
	}
	resp4, err := svc.GetFileCodeIntel(ctx, &corev1.GetFileCodeIntelRequest{
		Slice:    slice.GetRef(),
		CommitId: "commit_4",
		Path:     "/acme/app/pkg/a.go",
	})
	if err != nil {
		t.Fatalf("GetFileCodeIntel(commit_4): %v", err)
	}
	if resp4.GetPrecision() != PrecisionPrecise || len(resp4.GetOccurrences()) != 1 || resp4.GetOccurrences()[0].GetStartLine() != 8 {
		t.Fatalf("commit_4 GetFileCodeIntel = precision=%q occs=%+v, want precise line 8", resp4.GetPrecision(), resp4.GetOccurrences())
	}
}
