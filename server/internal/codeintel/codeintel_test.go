package codeintel

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/contracts/codesearch"
)

type getCall struct {
	key    string
	offset int64
	length int64
}

type memObjectStore struct {
	mu         sync.Mutex
	data       map[string][]byte
	putKeys    []string
	getCalls   []getCall
	deleteKeys []string
}

func newMemObjectStore() *memObjectStore {
	return &memObjectStore{data: make(map[string][]byte)}
}

func (m *memObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.data[key] = b
	m.putKeys = append(m.putKeys, key)
	m.mu.Unlock()
	return nil
}

func (m *memObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.mu.Lock()
	m.getCalls = append(m.getCalls, getCall{key: key, offset: offset, length: length})
	b, ok := m.data[key]
	m.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	if offset > 0 {
		if int(offset) >= len(b) {
			b = nil
		} else {
			b = b[offset:]
		}
	}
	if length > 0 && int(length) < len(b) {
		b = b[:length]
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memObjectStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	m.deleteKeys = append(m.deleteKeys, key)
	delete(m.data, key)
	m.mu.Unlock()
	return nil
}

func (m *memObjectStore) resetCalls() {
	m.mu.Lock()
	m.putKeys = nil
	m.getCalls = nil
	m.deleteKeys = nil
	m.mu.Unlock()
}

func gzipBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestSCIPParseCompileAndLookup(t *testing.T) {
	ifaceSym := "scip-go gomod example.com/app v0.1.0 pkg/Runner#"
	implSym := "scip-go gomod example.com/app v0.1.0 pkg/LocalRunner#"
	fnSym := "scip-go gomod example.com/app v0.1.0 pkg/Run()."

	idx := &SCIPIndex{
		Metadata: SCIPMetadata{
			ToolName:    "scip-go",
			ToolVersion: "0.1.25",
		},
		Documents: []SCIPDocument{
			{
				RelativePath: "pkg/runner.go",
				Language:     "go",
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        ifaceSym,
						Kind:          21, // Interface
						DisplayName:   "Runner",
						SignatureText: "type Runner interface",
						SignatureLang: "go",
						Documentation: []string{"Runner executes a task."},
					},
					{
						Symbol:        implSym,
						Kind:          49, // Struct
						DisplayName:   "LocalRunner",
						SignatureText: "type LocalRunner struct",
						Relationships: []SCIPRelationship{{Symbol: ifaceSym, IsImplementation: true}},
					},
					{
						Symbol:        fnSym,
						Kind:          17, // Function
						DisplayName:   "Run",
						SignatureText: "func Run(r Runner) error",
					},
					{
						Symbol:      "local 0",
						Kind:        37, // Parameter
						DisplayName: "r",
					},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12, Symbol: ifaceSym, SymbolRoles: RoleDefinition},
					{StartLine: 7, StartCol: 6, EndLine: 7, EndCol: 17, Symbol: implSym, SymbolRoles: RoleDefinition},
					{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 9, Symbol: fnSym, SymbolRoles: RoleDefinition},
					{StartLine: 10, StartCol: 10, EndLine: 10, EndCol: 11, Symbol: "local 0", SymbolRoles: RoleDefinition},
					{StartLine: 10, StartCol: 12, EndLine: 10, EndCol: 18, Symbol: ifaceSym, SymbolRoles: RoleReadAccess},
					// Multiline occurrence (4-element SCIP range)
					{StartLine: 11, StartCol: 2, EndLine: 12, EndCol: 5, Symbol: "local 0", SymbolRoles: RoleReadAccess},
				},
			},
			{
				RelativePath: "cmd/main.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 5, StartCol: 2, EndLine: 5, EndCol: 5, Symbol: fnSym, SymbolRoles: RoleReadAccess},
					// Same local symbol ID in a different file must not collide with pkg/runner.go's local 0.
					{StartLine: 6, StartCol: 2, EndLine: 6, EndCol: 3, Symbol: "local 0", SymbolRoles: RoleDefinition},
				},
			},
			{
				// Path traversal must be stripped.
				RelativePath: "../outside/secret.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: fnSym, SymbolRoles: RoleReadAccess},
				},
			},
		},
	}

	raw := EncodeSCIPIndex(idx)
	gz := gzipBytes(t, raw)

	// Parse both raw and gzipped payloads.
	parsedRaw, err := ParseSCIP(raw)
	if err != nil {
		t.Fatalf("ParseSCIP(raw): %v", err)
	}
	parsedGz, err := ParseSCIP(gz)
	if err != nil {
		t.Fatalf("ParseSCIP(gz): %v", err)
	}
	if len(parsedRaw.Documents) != 3 || len(parsedGz.Documents) != 3 {
		t.Fatalf("expected 3 docs, got raw=%d gz=%d", len(parsedRaw.Documents), len(parsedGz.Documents))
	}

	objects := newMemObjectStore()
	shards := NewShardStore(objects)
	rootKey := RootObjectKey("sl_1", "ci_1")
	res, err := shards.CompileAndStore(context.Background(), rootKey, parsedGz, CompileOptions{
		SliceIncludedPaths: []string{"/acme/app"},
	})
	if err != nil {
		t.Fatalf("CompileAndStore: %v", err)
	}
	if res.DocumentCount != 2 {
		t.Fatalf("expected 2 in-slice documents (traversal stripped), got %d", res.DocumentCount)
	}
	if res.IndexerName != "scip-go" || res.IndexerVersion != "0.1.25" {
		t.Fatalf("unexpected indexer metadata: %+v", res)
	}

	// Verify file shard + O(log N) lookup.
	fs, err := shards.GetFileShard(context.Background(), rootKey, "/acme/app/pkg/runner.go")
	if err != nil || fs == nil {
		t.Fatalf("GetFileShard: shard=%v err=%v", fs, err)
	}
	occ, ok := FindOccurrenceAt(fs, 10, 14)
	if !ok || occ.Symbol != ifaceSym {
		t.Fatalf("FindOccurrenceAt(10,14) = %+v, %v; want %s", occ, ok, ifaceSym)
	}
	// Verify multiline occurrence lookup.
	occMulti, ok := FindOccurrenceAt(fs, 12, 3)
	if !ok || occMulti.Symbol != "local:/acme/app/pkg/runner.go:0" {
		t.Fatalf("FindOccurrenceAt(12,3) = %+v, %v", occMulti, ok)
	}

	// Verify inverted symbol bucket + implementations relationship.
	symRec, err := shards.GetSymbol(context.Background(), rootKey, ifaceSym)
	if err != nil || symRec == nil {
		t.Fatalf("GetSymbol(iface): %v, %v", symRec, err)
	}
	if symRec.DisplayName != "Runner" || symRec.Kind != "interface" {
		t.Fatalf("unexpected symbol metadata: %+v", symRec)
	}
	if len(symRec.Definitions) != 1 || symRec.Definitions[0].Path != "/acme/app/pkg/runner.go" {
		t.Fatalf("unexpected definitions: %+v", symRec.Definitions)
	}
	if len(symRec.Implementations) != 1 || symRec.Implementations[0].StartLine != 7 {
		t.Fatalf("expected LocalRunner implementation at line 7, got %+v", symRec.Implementations)
	}

	// Verify local symbol isolation between runner.go and main.go.
	localRunner, err := shards.GetSymbol(context.Background(), rootKey, "local:/acme/app/pkg/runner.go:0")
	if err != nil || localRunner == nil || len(localRunner.Definitions) != 1 || localRunner.Definitions[0].Path != "/acme/app/pkg/runner.go" {
		t.Fatalf("unexpected runner local 0: %+v, %v", localRunner, err)
	}
	localMain, err := shards.GetSymbol(context.Background(), rootKey, "local:/acme/app/cmd/main.go:0")
	if err != nil || localMain == nil || len(localMain.Definitions) != 1 || localMain.Definitions[0].Path != "/acme/app/cmd/main.go" {
		t.Fatalf("unexpected main local 0: %+v, %v", localMain, err)
	}
}

func TestNormalizeDocumentPathBoundary(t *testing.T) {
	opts := CompileOptions{
		SliceIncludedPaths: []string{"/gitslice/src"},
		PathPrefix:         "server",
	}
	got, ok := NormalizeDocumentPath("service/codeintel.go", opts)
	if !ok || got != "/gitslice/src/server/service/codeintel.go" {
		t.Fatalf("got (%q, %v), want /gitslice/src/server/service/codeintel.go", got, ok)
	}
	if p, ok := NormalizeDocumentPath("../../other/secret.go", opts); ok {
		t.Fatalf("expected traversal path to be rejected, got %q", p)
	}
	// Restrictive AllowPath strips excluded subpaths.
	opts.AllowPath = func(p string) bool { return p == "/gitslice/src/server/service/codeintel.go" }
	if p, ok := NormalizeDocumentPath("service/other.go", opts); ok {
		t.Fatalf("expected excluded path to be rejected, got %q", p)
	}
}

func TestComputeLineMapAndForwardOccurrences(t *testing.T) {
	anc := []byte("package p\n\nfunc A() {}\n\nfunc B() {\n\tA()\n}\n")
	// Insert 2 lines at the top, modify line 3, keep func B() and A() unchanged.
	curr := []byte("// header\n// copyright\npackage p\n\nfunc A_renamed() {}\n\nfunc B() {\n\tA()\n}\n")

	lm := ComputeLineMap(anc, curr)
	// Ancestor line 1 ("package p") -> current line 3
	if got, ok := lm.MapAncestorToCurrent(1); !ok || got != 3 {
		t.Fatalf("anc 1 -> curr (%d, %v), want (3, true)", got, ok)
	}
	// Ancestor line 3 ("func A() {}") was modified -> unmapped
	if got, ok := lm.MapAncestorToCurrent(3); ok {
		t.Fatalf("expected modified line 3 unmapped, got %d", got)
	}
	// Current line 8 ("\tA()") -> ancestor line 6
	if got, ok := lm.MapCurrentToAncestor(8); !ok || got != 6 {
		t.Fatalf("curr 8 -> anc (%d, %v), want (6, true)", got, ok)
	}

	mapped := MapOccurrencesForward([]FileOccurrence{
		{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 7, Symbol: "symA", SymbolRoles: RoleDefinition},
		{StartLine: 6, StartCol: 2, EndLine: 6, EndCol: 3, Symbol: "symA", SymbolRoles: RoleReadAccess},
	}, lm)
	if len(mapped) != 1 || mapped[0].StartLine != 8 || mapped[0].Symbol != "symA" {
		t.Fatalf("unexpected mapped occurrences: %+v", mapped)
	}
}

func TestTier1FallbackGoAndTypeScript(t *testing.T) {
	files := map[string][]byte{
		"/acme/repo/go.mod": []byte("module example.com/repo\n\ngo 1.22\n"),
		"/acme/repo/pkg/util/helper.go": []byte(`package util

// ComputeHash hashes a string.
func ComputeHash(s string) string {
	return s
}
`),
		"/acme/repo/cmd/main.go": []byte(`package main

import u "example.com/repo/pkg/util"

type box struct{ localVal string }

func Run(input string, b box) string {
	localVal := input
	_ = b.localVal
	return u.ComputeHash(localVal)
}
`),
		"/acme/repo/web/lib/math.ts": []byte(`export function addNumbers(a: number, b: number): number {
  return a + b;
}
`),
		"/acme/repo/web/app.ts": []byte(`import { addNumbers as sum } from "./lib/math";

export function total() {
  return sum(1, 2);
}
`),
	}

	env := FallbackEnv{
		ReadFile: func(_ context.Context, p string) ([]byte, bool) {
			b, ok := files[p]
			return b, ok
		},
		ListDirFiles: func(_ context.Context, dir string) ([]string, error) {
			var out []string
			for p := range files {
				if len(p) > len(dir)+1 && p[:len(dir)+1] == dir+"/" {
					rest := p[len(dir)+1:]
					hasSlash := false
					for i := 0; i < len(rest); i++ {
						if rest[i] == '/' {
							hasSlash = true
							break
						}
					}
					if !hasSlash {
						out = append(out, p)
					}
				}
			}
			return out, nil
		},
		QueryDeclarations: func(_ context.Context, name string, _ int) ([]codesearch.Symbol, error) {
			return nil, nil
		},
		QueryReferences: func(_ context.Context, name string, _ int) ([]codesearch.Reference, error) {
			return nil, nil
		},
	}

	ctx := context.Background()

	// 1. Go local variable resolution (`localVal` on line 10: `\treturn u.ComputeHash(localVal)`),
	// verifying selector `b.localVal` on line 9 is NOT matched as a local reference.
	resLocal := ResolveHeuristic(ctx, "/acme/repo/cmd/main.go", files["/acme/repo/cmd/main.go"], 10, 25, "", 50, env)
	if resLocal == nil || resLocal.DisplayName != "localVal" || len(resLocal.Definitions) != 1 || resLocal.Definitions[0].StartLine != 8 {
		t.Fatalf("Go local resolution failed: %+v", resLocal)
	}
	if len(resLocal.References) != 1 || resLocal.References[0].StartLine != 10 {
		t.Fatalf("expected exactly 1 local ref at line 10 (excluding selector b.localVal), got %+v", resLocal.References)
	}

	// 2. Go aliased package import resolution (`u.ComputeHash` on line 10).
	resImp := ResolveHeuristic(ctx, "/acme/repo/cmd/main.go", files["/acme/repo/cmd/main.go"], 10, 13, "", 50, env)
	if resImp == nil || len(resImp.Definitions) != 1 || resImp.Definitions[0].Path != "/acme/repo/pkg/util/helper.go" || resImp.Definitions[0].StartLine != 4 {
		t.Fatalf("Go import resolution failed: %+v", resImp)
	}

	// 3. TypeScript aliased relative import resolution (`sum` -> `addNumbers` in `./lib/math.ts`).
	resTS := ResolveHeuristic(ctx, "/acme/repo/web/app.ts", files["/acme/repo/web/app.ts"], 4, 11, "", 50, env)
	if resTS == nil || resTS.DisplayName != "addNumbers" || len(resTS.Definitions) != 1 || resTS.Definitions[0].Path != "/acme/repo/web/lib/math.ts" || resTS.Definitions[0].StartLine != 1 {
		t.Fatalf("TS aliased import resolution failed: %+v", resTS)
	}
}

func TestPackedSCIPCompileRangeReadsAndDelete(t *testing.T) {
	ctx := context.Background()
	const fileCount = 25

	docs := make([]SCIPDocument, 0, fileCount)
	syms := make([]string, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		sym := fmt.Sprintf("scip-go gomod example.com/app v0.1.0 pkg%02d/Func%02d().", i, i)
		syms = append(syms, sym)
		docs = append(docs, SCIPDocument{
			RelativePath: fmt.Sprintf("pkg%02d/file%02d.go", i, i),
			Language:     "go",
			Symbols: []SCIPSymbolInfo{
				{
					Symbol:        sym,
					Kind:          17, // Function
					DisplayName:   fmt.Sprintf("Func%02d", i),
					SignatureText: fmt.Sprintf("func Func%02d()", i),
				},
			},
			Occurrences: []SCIPOccurrence{
				{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 12, Symbol: sym, SymbolRoles: RoleDefinition},
				{StartLine: 10, StartCol: 2, EndLine: 10, EndCol: 8, Symbol: syms[0], SymbolRoles: RoleReadAccess},
			},
		})
	}

	idx := &SCIPIndex{
		Metadata:  SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.2.0"},
		Documents: docs,
	}

	objects := newMemObjectStore()
	shards := NewShardStore(objects)
	rootKey := RootObjectKey("sl_pack", "ci_pack")

	res, err := shards.CompileAndStore(ctx, rootKey, idx, CompileOptions{
		SliceIncludedPaths: []string{"/acme/app"},
	})
	if err != nil {
		t.Fatalf("CompileAndStore: %v", err)
	}
	if res.DocumentCount != fileCount {
		t.Fatalf("DocumentCount = %d, want %d", res.DocumentCount, fileCount)
	}

	// (a) Multi-file SCIP compile must issue <= 2 Put calls (index.pack + manifest.json.gz).
	if len(objects.putKeys) != 2 {
		t.Fatalf("expected exactly 2 Put calls, got %d: %v", len(objects.putKeys), objects.putKeys)
	}
	wantPackKey := packObjectKey(rootKey)
	wantManifestKey := manifestObjectKey(rootKey)
	if objects.putKeys[0] != wantPackKey || objects.putKeys[1] != wantManifestKey {
		t.Fatalf("unexpected Put order/keys: %v", objects.putKeys)
	}
	if len(objects.data) != 2 {
		t.Fatalf("expected exactly 2 stored objects, got %d", len(objects.data))
	}

	// (b) Range-read lookups from a cold ShardStore must match exact file shards and symbol buckets.
	coldShards := NewShardStore(objects)
	objects.resetCalls()

	manifest, err := coldShards.GetManifest(ctx, rootKey)
	if err != nil {
		t.Fatalf("GetManifest: %v", err)
	}
	if manifest.Version != 2 || manifest.PackFile != packFileName {
		t.Fatalf("unexpected manifest header: %+v", manifest)
	}
	if len(manifest.FileOffsets) != fileCount {
		t.Fatalf("len(FileOffsets) = %d, want %d", len(manifest.FileOffsets), fileCount)
	}
	if len(manifest.BucketOffsets) < 2 {
		t.Fatalf("expected multiple symbol buckets, got %d", len(manifest.BucketOffsets))
	}

	for _, i := range []int{0, 7, 24} {
		objects.resetCalls()
		p := fmt.Sprintf("/acme/app/pkg%02d/file%02d.go", i, i)
		fs, err := coldShards.GetFileShard(ctx, rootKey, p)
		if err != nil || fs == nil {
			t.Fatalf("GetFileShard(%s): shard=%v err=%v", p, fs, err)
		}
		if fs.Path != p || len(fs.Occurrences) != 2 {
			t.Fatalf("GetFileShard(%s) mismatch: %+v", p, fs)
		}
		occ, ok := FindOccurrenceAt(fs, 3, 8)
		if !ok || occ.Symbol != syms[i] {
			t.Fatalf("FindOccurrenceAt(%s) = (%+v, %v), want %s", p, occ, ok, syms[i])
		}
		entry := manifest.FileOffsets[p]
		if len(objects.getCalls) != 1 || objects.getCalls[0] != (getCall{key: wantPackKey, offset: entry.Offset, length: entry.Length}) {
			t.Fatalf("GetFileShard(%s) getCalls = %+v, want single range read %+v", p, objects.getCalls, entry)
		}
	}

	// Missing file in packed index must NOT issue any object store Get (manifest already cached).
	objects.resetCalls()
	if missing, err := coldShards.GetFileShard(ctx, rootKey, "/acme/app/does_not_exist.go"); err != nil || missing != nil {
		t.Fatalf("missing GetFileShard = (%v, %v), want (nil, nil)", missing, err)
	}
	if len(objects.getCalls) != 0 {
		t.Fatalf("expected 0 Get calls for missing packed file, got %+v", objects.getCalls)
	}

	// Symbol bucket range-read lookup.
	targetSym := syms[0]
	bIdx := SymbolBucketIndex(targetSym)
	objects.resetCalls()
	bkt, err := coldShards.GetSymbolBucket(ctx, rootKey, bIdx)
	if err != nil || bkt == nil {
		t.Fatalf("GetSymbolBucket(%d): bkt=%v err=%v", bIdx, bkt, err)
	}
	bEntry := manifest.BucketOffsets[bIdx]
	if len(objects.getCalls) != 1 || objects.getCalls[0] != (getCall{key: wantPackKey, offset: bEntry.Offset, length: bEntry.Length}) {
		t.Fatalf("GetSymbolBucket(%d) getCalls = %+v, want single range read %+v", bIdx, objects.getCalls, bEntry)
	}
	rec, err := coldShards.GetSymbol(ctx, rootKey, targetSym)
	if err != nil || rec == nil {
		t.Fatalf("GetSymbol(%s): rec=%v err=%v", targetSym, rec, err)
	}
	if rec.DisplayName != "Func00" || len(rec.Definitions) != 1 || rec.TotalReferences != fileCount {
		t.Fatalf("unexpected SymbolRecord for %s: %+v", targetSym, rec)
	}

	// DeleteIndex deletes only rootKey's objects and ignores not-found on repeat.
	unrelatedKey := "codeintel/sl_pack/other_ci/manifest.json.gz"
	if err := objects.Put(ctx, unrelatedKey, bytes.NewReader([]byte("keep"))); err != nil {
		t.Fatalf("put unrelated: %v", err)
	}
	if err := coldShards.DeleteIndex(ctx, rootKey); err != nil {
		t.Fatalf("DeleteIndex: %v", err)
	}
	if _, ok := objects.data[wantPackKey]; ok {
		t.Fatalf("expected %s to be deleted", wantPackKey)
	}
	if _, ok := objects.data[wantManifestKey]; ok {
		t.Fatalf("expected %s to be deleted", wantManifestKey)
	}
	if _, ok := objects.data[unrelatedKey]; !ok {
		t.Fatalf("unrelated key %s must not be deleted", unrelatedKey)
	}
	if err := coldShards.DeleteIndex(ctx, rootKey); err != nil {
		t.Fatalf("repeat DeleteIndex (not found) should succeed, got: %v", err)
	}
}

func TestLegacyLooseShardFallback(t *testing.T) {
	ctx := context.Background()
	objects := newMemObjectStore()
	shards := NewShardStore(objects)
	rootKey := RootObjectKey("sl_legacy", "ci_legacy")
	filePath := "/acme/app/legacy.go"
	sym := "scip-go gomod example.com/app v0.1.0 legacy/LegacyFn()."
	bIdx := SymbolBucketIndex(sym)

	// Populate a legacy v1 index with loose files/<sha>.json.gz and symbols/<nn>.json.gz.
	if _, err := shards.putGzipJSON(ctx, manifestObjectKey(rootKey), &Manifest{
		Version:         1,
		IndexerName:     "scip-go",
		DocumentCount:   1,
		SymbolCount:     1,
		OccurrenceCount: 1,
		BucketCount:     SymbolBucketCount,
	}); err != nil {
		t.Fatalf("put legacy manifest: %v", err)
	}
	if _, err := shards.putGzipJSON(ctx, fileShardObjectKey(rootKey, filePath), &FileShard{
		Path:     filePath,
		Language: "go",
		Occurrences: []FileOccurrence{
			{StartLine: 4, StartCol: 6, EndLine: 4, EndCol: 14, Symbol: sym, SymbolRoles: RoleDefinition},
		},
	}); err != nil {
		t.Fatalf("put legacy file shard: %v", err)
	}
	if _, err := shards.putGzipJSON(ctx, symbolBucketObjectKey(rootKey, bIdx), &SymbolBucket{
		Symbols: map[string]*SymbolRecord{
			sym: {
				Symbol:      sym,
				DisplayName: "LegacyFn",
				Kind:        "function",
				Definitions: []SymbolLocation{{Path: filePath, StartLine: 4, StartCol: 6, EndLine: 4, EndCol: 14}},
			},
		},
	}); err != nil {
		t.Fatalf("put legacy symbol bucket: %v", err)
	}

	// Read back through a fresh ShardStore and verify legacy loose fallback works seamlessly.
	reader := NewShardStore(objects)
	fs, err := reader.GetFileShard(ctx, rootKey, filePath)
	if err != nil || fs == nil || len(fs.Occurrences) != 1 || fs.Occurrences[0].Symbol != sym {
		t.Fatalf("legacy GetFileShard = (%+v, %v)", fs, err)
	}
	bkt, err := reader.GetSymbolBucket(ctx, rootKey, bIdx)
	if err != nil || bkt == nil || bkt.Symbols[sym] == nil {
		t.Fatalf("legacy GetSymbolBucket = (%+v, %v)", bkt, err)
	}
	rec, err := reader.GetSymbol(ctx, rootKey, sym)
	if err != nil || rec == nil || rec.DisplayName != "LegacyFn" {
		t.Fatalf("legacy GetSymbol = (%+v, %v)", rec, err)
	}
}

func TestStreamSCIPAndCompileAndStoreSCIP(t *testing.T) {
	ctx := context.Background()
	tsSym := "scip-typescript npm @okouai/api 1.0.0 src/`server.ts`/startServer()."
	outsideSym := "scip-typescript npm @other/pkg 1.0.0 outside/`secret.ts`/leak()."
	raw := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []SCIPDocument{
			{
				RelativePath: "apps/api/src/server.ts",
				Language:     "typescript",
				Symbols:      []SCIPSymbolInfo{{Symbol: tsSym, Kind: 17, DisplayName: "startServer"}},
				Occurrences: []SCIPOccurrence{
					{StartLine: 10, StartCol: 17, EndLine: 10, EndCol: 28, Symbol: tsSym, SymbolRoles: RoleDefinition},
				},
			},
			{
				RelativePath: "../outside/secret.ts",
				Language:     "typescript",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: outsideSym, SymbolRoles: RoleDefinition},
				},
			},
		},
	})
	gz := gzipBytes(t, raw)

	// Verify gzip-bomb / decompressed stream limit triggers ErrPayloadTooLarge.
	if err := streamSCIPWithLimit(gz, int64(len(raw)-1), SCIPVisitor{}); err == nil || !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("streamSCIPWithLimit(over limit) = %v, want ErrPayloadTooLarge", err)
	}

	// Verify streaming compile filters out-of-slice documents, records PathPrefix,
	// and answers HasFile in O(1) from the cached manifest without reading index.pack.
	objects := newMemObjectStore()
	shards := NewShardStore(objects)
	rootKey := RootObjectKey("sl_okou", "ci_stream")
	res, err := shards.CompileAndStoreSCIP(ctx, rootKey, gz, CompileOptions{
		SliceIncludedPaths: []string{"/okou-ai/okou"},
		PathPrefix:         "/okou-ai/okou/turbo/",
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIP: %v", err)
	}
	if res.DocumentCount != 1 || res.OccurrenceCount != 1 || res.IndexerName != "scip-typescript" {
		t.Fatalf("CompileResult = %+v", res)
	}

	reader := NewShardStore(objects)
	manifest, err := reader.GetManifest(ctx, rootKey)
	if err != nil || manifest == nil {
		t.Fatalf("GetManifest = (%+v, %v)", manifest, err)
	}
	if manifest.PathPrefix != "okou-ai/okou/turbo" {
		t.Fatalf("Manifest.PathPrefix = %q, want okou-ai/okou/turbo", manifest.PathPrefix)
	}

	objects.resetCalls()
	hasTS, err := reader.HasFile(ctx, rootKey, "/okou-ai/okou/turbo/apps/api/src/server.ts")
	if err != nil || !hasTS {
		t.Fatalf("HasFile(ts) = (%v, %v), want (true, nil)", hasTS, err)
	}
	hasRS, err := reader.HasFile(ctx, rootKey, "/okou-ai/okou/crates/runner/src/main.rs")
	if err != nil || hasRS {
		t.Fatalf("HasFile(rs) = (%v, %v), want (false, nil)", hasRS, err)
	}
	if len(objects.getCalls) != 0 {
		t.Fatalf("HasFile should hit cached manifest with 0 object fetches, got %d (%+v)", len(objects.getCalls), objects.getCalls)
	}
}

func TestTier1FallbackKotlinAndSwift(t *testing.T) {
	ctx := context.Background()
	failureKT := []byte(`package com.okou.assistant

enum class RecoveryFramework {
    Codex,
    Claude,
    Antigravity,
}
`)
	callerKT := []byte(`package com.okou.ui

import com.okou.assistant.RecoveryFramework as RF

fun pickFramework(): RF = RF.Claude
`)
	swiftSrc := []byte(`public enum RecoveryFramework {
    case codex
}
func pick() -> RecoveryFramework { .codex }
`)

	failurePath := "/okou-ai/okou/android/app/src/main/kotlin/com/okou/assistant/AssistantFailure.kt"
	callerPath := "/okou-ai/okou/android/app/src/main/kotlin/com/okou/ui/FailureScreen.kt"
	swiftPath := "/okou-ai/okou/ios/Okou/Recovery.swift"

	files := map[string][]byte{
		failurePath: failureKT,
		callerPath:  callerKT,
		swiftPath:   swiftSrc,
	}
	env := FallbackEnv{
		ReadFile: func(_ context.Context, p string) ([]byte, bool) {
			b, ok := files[p]
			return b, ok
		},
		ListDirFiles: func(_ context.Context, dir string) ([]string, error) {
			if dir == "/okou-ai/okou/android/app/src/main/kotlin/com/okou/assistant" {
				return []string{failurePath}, nil
			}
			return nil, nil
		},
	}

	// 1. Same-file Kotlin enum class resolution (exact screenshot scenario).
	occs := ExtractHeuristicOccurrences(failurePath, failureKT)
	if len(occs) == 0 {
		t.Fatal("expected clickable heuristic occurrences in Kotlin file")
	}
	res := ResolveHeuristic(ctx, failurePath, failureKT, 3, 12, "RecoveryFramework", 20, env)
	if res == nil || len(res.Definitions) != 1 || res.Definitions[0].Path != failurePath || res.Definitions[0].StartLine != 3 {
		t.Fatalf("Kotlin same-file ResolveHeuristic = %+v, want definition at %s:3", res, failurePath)
	}
	if !strings.Contains(res.HoverMarkdown, "```kotlin\nenum class RecoveryFramework\n```") {
		t.Fatalf("unexpected Kotlin hover markdown: %q", res.HoverMarkdown)
	}

	// 2. Cross-file aliased Kotlin import resolution (`import com.okou.assistant.RecoveryFramework as RF`).
	crossRes := ResolveHeuristic(ctx, callerPath, callerKT, 5, 22, "RF", 20, env)
	if crossRes == nil || len(crossRes.Definitions) != 1 || crossRes.Definitions[0].Path != failurePath || crossRes.Definitions[0].StartLine != 3 {
		t.Fatalf("Kotlin aliased cross-file ResolveHeuristic = %+v, want %s:3", crossRes, failurePath)
	}

	// 3. Swift heuristic occurrences and same-file resolution.
	swiftOccs := ExtractHeuristicOccurrences(swiftPath, swiftSrc)
	if len(swiftOccs) == 0 {
		t.Fatal("expected clickable heuristic occurrences in Swift file")
	}
	swiftRes := ResolveHeuristic(ctx, swiftPath, swiftSrc, 4, 16, "RecoveryFramework", 20, env)
	if swiftRes == nil || len(swiftRes.Definitions) != 1 || swiftRes.Definitions[0].StartLine != 1 {
		t.Fatalf("Swift ResolveHeuristic = %+v, want line 1", swiftRes)
	}
	if !strings.Contains(swiftRes.HoverMarkdown, "```swift\n") {
		t.Fatalf("unexpected Swift hover markdown: %q", swiftRes.HoverMarkdown)
	}
}
