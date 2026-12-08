package codeintel

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"io/fs"
	"sync"
	"testing"

	"gitslice.io/gitslice/contracts/codesearch"
)

type memObjectStore struct {
	mu   sync.Mutex
	data map[string][]byte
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
	m.mu.Unlock()
	return nil
}

func (m *memObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	m.mu.Lock()
	b, ok := m.data[key]
	m.mu.Unlock()
	if !ok {
		return nil, fs.ErrNotExist
	}
	if offset > 0 && int(offset) < len(b) {
		b = b[offset:]
	}
	if length > 0 && int(length) < len(b) {
		b = b[:length]
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memObjectStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.data, key)
	m.mu.Unlock()
	return nil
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
