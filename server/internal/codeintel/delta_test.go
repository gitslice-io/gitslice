package codeintel

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"testing"
)

func gzipSCIPBytes(t *testing.T, raw []byte) []byte {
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

func TestPeekSCIPMetadata(t *testing.T) {
	raw := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{
			ToolName:    "scip-typescript",
			ToolVersion: "0.6.2",
		},
		Documents: []SCIPDocument{
			{RelativePath: "src/app.ts", Language: "typescript"},
		},
	})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "raw", data: raw},
		{name: "gzip", data: gzipSCIPBytes(t, raw)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := PeekSCIPMetadata(tc.data)
			if err != nil {
				t.Fatalf("PeekSCIPMetadata(%s): %v", tc.name, err)
			}
			if meta.ToolName != "scip-typescript" || meta.ToolVersion != "0.6.2" {
				t.Fatalf("unexpected metadata: %+v", meta)
			}
		})
	}
}

func TestCompileAndStoreSCIPDeltaModifyAddDelete(t *testing.T) {
	ctx := context.Background()
	store := NewShardStore(newMemObjectStore())

	const (
		symFoo    = "scip-go gomod example.com/repo v0.1.0 Foo()."
		symRunner = "scip-go gomod example.com/repo v0.1.0 Runner#"
		symWorker = "scip-go gomod example.com/repo v0.1.0 Worker#"
		symJob    = "scip-go gomod example.com/repo v0.1.0 Job#"
		symTask   = "scip-go gomod example.com/repo v0.1.0 Task#"
	)

	baseSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.25"},
		Documents: []SCIPDocument{
			{
				RelativePath: "a.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 3, StartCol: 6, EndLine: 3, EndCol: 9, Symbol: symFoo, SymbolRoles: RoleDefinition},
					{StartLine: 4, StartCol: 2, EndLine: 4, EndCol: 6, Symbol: "local 0", SymbolRoles: RoleDefinition},
					{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 12, Symbol: symRunner, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{Symbol: symFoo, DisplayName: "Foo", Kind: 17, Documentation: []string{"Old Foo docs"}},
					{Symbol: "local 0", DisplayName: "oldTmp", Kind: 61, Documentation: []string{"old local var"}},
					{Symbol: symRunner, DisplayName: "Runner", Kind: 21},
				},
			},
			{
				RelativePath: "b.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 5, StartCol: 2, EndLine: 5, EndCol: 5, Symbol: symFoo},
					{StartLine: 8, StartCol: 6, EndLine: 8, EndCol: 12, Symbol: symWorker, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:      symWorker,
						DisplayName: "Worker",
						Kind:        49,
						Relationships: []SCIPRelationship{
							{Symbol: symRunner, IsImplementation: true},
						},
					},
				},
			},
			{
				RelativePath: "c.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 7, StartCol: 2, EndLine: 7, EndCol: 5, Symbol: symFoo},
					{StartLine: 12, StartCol: 6, EndLine: 12, EndCol: 9, Symbol: symJob, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:      symJob,
						DisplayName: "Job",
						Kind:        49,
						Relationships: []SCIPRelationship{
							{Symbol: symRunner, IsImplementation: true},
						},
					},
				},
			},
		},
	})

	opts := CompileOptions{SliceIncludedPaths: []string{"/org/repo"}}
	baseRoot := RootObjectKey("slice_1", "ci_base")
	baseRes, err := store.CompileAndStoreSCIP(ctx, baseRoot, baseSCIP, opts)
	if err != nil {
		t.Fatalf("CompileAndStoreSCIP(base): %v", err)
	}
	if baseRes.DocumentCount != 3 || baseRes.OccurrenceCount != 7 {
		t.Fatalf("base result = %+v, want 3 docs / 7 occs", baseRes)
	}

	// Delta: modify a.go (move Foo to line 6, update docs, replace local 0 with local 1),
	// add d.go (calls Foo and implements Runner via Task), delete c.go.
	deltaSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.26"},
		Documents: []SCIPDocument{
			{
				RelativePath: "a.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 6, StartCol: 6, EndLine: 6, EndCol: 9, Symbol: symFoo, SymbolRoles: RoleDefinition},
					{StartLine: 7, StartCol: 2, EndLine: 7, EndCol: 6, Symbol: "local 1", SymbolRoles: RoleDefinition},
					{StartLine: 15, StartCol: 6, EndLine: 15, EndCol: 12, Symbol: symRunner, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{Symbol: symFoo, DisplayName: "Foo", Kind: 17, Documentation: []string{"New Foo docs"}},
					{Symbol: "local 1", DisplayName: "newTmp", Kind: 61, Documentation: []string{"new local var"}},
					{Symbol: symRunner, DisplayName: "Runner", Kind: 21},
				},
			},
			{
				RelativePath: "d.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 9, StartCol: 2, EndLine: 9, EndCol: 5, Symbol: symFoo},
					{StartLine: 14, StartCol: 6, EndLine: 14, EndCol: 10, Symbol: symTask, SymbolRoles: RoleDefinition},
				},
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:      symTask,
						DisplayName: "Task",
						Kind:        49,
						Relationships: []SCIPRelationship{
							{Symbol: symRunner, IsImplementation: true},
						},
					},
				},
			},
		},
	})

	deltaRoot := RootObjectKey("slice_1", "ci_delta")
	deltaRes, err := store.CompileAndStoreSCIPDelta(ctx, deltaRoot, baseRoot, gzipSCIPBytes(t, deltaSCIP), DeltaCompileOptions{
		CompileOptions: opts,
		DeletedPaths:   []string{"c.go"},
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta: %v", err)
	}
	if deltaRes.DocumentCount != 3 {
		t.Fatalf("delta DocumentCount = %d, want 3 (a.go, b.go, d.go)", deltaRes.DocumentCount)
	}
	// a.go (3) + b.go (2) + d.go (2) = 7 occurrences.
	if deltaRes.OccurrenceCount != 7 {
		t.Fatalf("delta OccurrenceCount = %d, want 7", deltaRes.OccurrenceCount)
	}
	if deltaRes.IndexerVersion != "0.1.26" {
		t.Fatalf("delta IndexerVersion = %q, want 0.1.26", deltaRes.IndexerVersion)
	}

	// Deleting the base index must NOT break the self-contained delta index.
	if err := store.DeleteIndex(ctx, baseRoot); err != nil {
		t.Fatalf("DeleteIndex(base): %v", err)
	}

	// Verify file membership.
	for _, want := range []string{"/org/repo/a.go", "/org/repo/b.go", "/org/repo/d.go"} {
		ok, err := store.HasFile(ctx, deltaRoot, want)
		if err != nil || !ok {
			t.Fatalf("HasFile(%s) = %v, %v; want true", want, ok, err)
		}
	}
	if ok, err := store.HasFile(ctx, deltaRoot, "/org/repo/c.go"); err != nil || ok {
		t.Fatalf("HasFile(c.go) = %v, %v; want false", ok, err)
	}

	// Verify untouched b.go shard was preserved intact.
	bShard, err := store.GetFileShard(ctx, deltaRoot, "/org/repo/b.go")
	if err != nil || bShard == nil || len(bShard.Occurrences) != 2 {
		t.Fatalf("GetFileShard(b.go) = %+v, err=%v", bShard, err)
	}

	// Verify Foo definition moved, hover updated, and references contain b.go + d.go (not c.go).
	fooRec, err := store.GetSymbol(ctx, deltaRoot, symFoo)
	if err != nil || fooRec == nil {
		t.Fatalf("GetSymbol(Foo) = %+v, err=%v", fooRec, err)
	}
	if len(fooRec.Definitions) != 1 || fooRec.Definitions[0].Path != "/org/repo/a.go" || fooRec.Definitions[0].StartLine != 6 {
		t.Fatalf("Foo definitions = %+v, want a.go:6", fooRec.Definitions)
	}
	if fooRec.HoverMarkdown != "New Foo docs" {
		t.Fatalf("Foo hover = %q, want New Foo docs", fooRec.HoverMarkdown)
	}
	if fooRec.TotalReferences != 2 || len(fooRec.References) != 2 {
		t.Fatalf("Foo refs = %d (%+v), want 2", fooRec.TotalReferences, fooRec.References)
	}
	if fooRec.References[0].Path != "/org/repo/b.go" || fooRec.References[1].Path != "/org/repo/d.go" {
		t.Fatalf("Foo ref paths = %+v, want b.go and d.go", fooRec.References)
	}

	// Verify old local symbol from a.go was evicted and new local symbol exists.
	if oldLocal, err := store.GetSymbol(ctx, deltaRoot, "local:/org/repo/a.go:0"); err != nil || oldLocal != nil {
		t.Fatalf("stale local symbol still present: %+v, err=%v", oldLocal, err)
	}
	if newLocal, err := store.GetSymbol(ctx, deltaRoot, "local:/org/repo/a.go:1"); err != nil || newLocal == nil || newLocal.DisplayName != "newTmp" {
		t.Fatalf("new local symbol missing: %+v, err=%v", newLocal, err)
	}

	// Verify deleted Job symbol is completely gone.
	if jobRec, err := store.GetSymbol(ctx, deltaRoot, symJob); err != nil || jobRec != nil {
		t.Fatalf("deleted Job symbol still present: %+v, err=%v", jobRec, err)
	}

	// Verify Runner implementations contain Worker (untouched b.go) + Task (new d.go), NOT Job (deleted c.go).
	runnerRec, err := store.GetSymbol(ctx, deltaRoot, symRunner)
	if err != nil || runnerRec == nil {
		t.Fatalf("GetSymbol(Runner) = %+v, err=%v", runnerRec, err)
	}
	if len(runnerRec.Definitions) != 1 || runnerRec.Definitions[0].StartLine != 15 {
		t.Fatalf("Runner def = %+v, want a.go:15", runnerRec.Definitions)
	}
	if len(runnerRec.Implementations) != 2 || runnerRec.Implementations[0].Path != "/org/repo/b.go" || runnerRec.Implementations[1].Path != "/org/repo/d.go" {
		t.Fatalf("Runner implementations = %+v, want b.go + d.go", runnerRec.Implementations)
	}
}

func TestCompileAndStoreSCIPDeltaDeleteOnly(t *testing.T) {
	ctx := context.Background()
	store := NewShardStore(newMemObjectStore())
	opts := CompileOptions{SliceIncludedPaths: []string{"/org/repo"}}

	baseSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []SCIPDocument{
			{
				RelativePath: "a.ts",
				Language:     "typescript",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: "sym-a", SymbolRoles: RoleDefinition},
				},
			},
			{
				RelativePath: "b.ts",
				Language:     "typescript",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 4, Symbol: "sym-b", SymbolRoles: RoleDefinition},
				},
			},
		},
	})
	baseRoot := RootObjectKey("slice_1", "ci_base")
	if _, err := store.CompileAndStoreSCIP(ctx, baseRoot, baseSCIP, opts); err != nil {
		t.Fatalf("CompileAndStoreSCIP: %v", err)
	}

	deltaRoot := RootObjectKey("slice_1", "ci_del")
	res, err := store.CompileAndStoreSCIPDelta(ctx, deltaRoot, baseRoot, nil, DeltaCompileOptions{
		CompileOptions: opts,
		DeletedPaths:   []string{"b.ts"},
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta(delete-only): %v", err)
	}
	if res.DocumentCount != 1 || res.OccurrenceCount != 1 || res.IndexerName != "scip-typescript" {
		t.Fatalf("unexpected delete-only result: %+v", res)
	}
	if ok, _ := store.HasFile(ctx, deltaRoot, "/org/repo/b.ts"); ok {
		t.Fatalf("expected b.ts deleted")
	}
	if ok, _ := store.HasFile(ctx, deltaRoot, "/org/repo/a.ts"); !ok {
		t.Fatalf("expected a.ts preserved")
	}
}

func TestCompileAndStoreSCIPDeltaValidationAndSecurity(t *testing.T) {
	ctx := context.Background()
	objs := newMemObjectStore()
	store := NewShardStore(objs)

	baseSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []SCIPDocument{
			{
				RelativePath: "packages/a/index.ts",
				Language:     "typescript",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: "ts-a", SymbolRoles: RoleDefinition},
				},
			},
			{
				RelativePath: "packages/b/old.ts",
				Language:     "typescript",
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 5, Symbol: "ts-b", SymbolRoles: RoleDefinition},
				},
			},
		},
	})
	baseRoot := RootObjectKey("slice_1", "ci_turbo")
	if _, err := store.CompileAndStoreSCIP(ctx, baseRoot, baseSCIP, CompileOptions{
		SliceIncludedPaths: []string{"/org/repo"},
		PathPrefix:         "turbo",
	}); err != nil {
		t.Fatalf("CompileAndStoreSCIP: %v", err)
	}

	// 1. PathPrefix mismatch rejected.
	_, err := store.CompileAndStoreSCIPDelta(ctx, RootObjectKey("slice_1", "ci_bad_prefix"), baseRoot, nil, DeltaCompileOptions{
		CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}, PathPrefix: "crates"},
		DeletedPaths:   []string{"packages/b/old.ts"},
	})
	if !errors.Is(err, ErrBaseIndexMismatch) {
		t.Fatalf("mismatched path_prefix error = %v, want ErrBaseIndexMismatch", err)
	}

	// 2. Indexer mismatch rejected.
	rustDelta := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "rust-analyzer", ToolVersion: "1.0"},
		Documents: []SCIPDocument{
			{RelativePath: "packages/a/index.ts", Language: "rust"},
		},
	})
	_, err = store.CompileAndStoreSCIPDelta(ctx, RootObjectKey("slice_1", "ci_bad_indexer"), baseRoot, rustDelta, DeltaCompileOptions{
		CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}, PathPrefix: "turbo"},
	})
	if !errors.Is(err, ErrBaseIndexMismatch) {
		t.Fatalf("mismatched indexer error = %v, want ErrBaseIndexMismatch", err)
	}

	// 3. Traversal in DeletedPaths rejected.
	_, err = store.CompileAndStoreSCIPDelta(ctx, RootObjectKey("slice_1", "ci_traversal"), baseRoot, nil, DeltaCompileOptions{
		CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}, PathPrefix: "turbo"},
		DeletedPaths:   []string{"../secret/keys.ts"},
	})
	if !errors.Is(err, ErrInvalidSCIP) {
		t.Fatalf("traversal delete_path error = %v, want ErrInvalidSCIP", err)
	}

	// 4. Base index containing files outside caller's AllowPath is forbidden.
	_, err = store.CompileAndStoreSCIPDelta(ctx, RootObjectKey("slice_1", "ci_forbidden"), baseRoot, nil, DeltaCompileOptions{
		CompileOptions: CompileOptions{
			SliceIncludedPaths: []string{"/org/repo"},
			PathPrefix:         "turbo",
			AllowPath: func(p string) bool {
				return p == "/org/repo/turbo/packages/a/index.ts"
			},
		},
		DeletedPaths: []string{"packages/a/index.ts"},
	})
	if !errors.Is(err, ErrBaseIndexForbidden) {
		t.Fatalf("forbidden base index error = %v, want ErrBaseIndexForbidden", err)
	}

	// 5. Legacy v1 and v2 base indexes rejected with ErrBaseIndexUnsupported.
	for _, legacyVersion := range []int{1, 2} {
		legacyRoot := RootObjectKey("slice_1", fmt.Sprintf("ci_legacy_v%d", legacyVersion))
		if _, err := store.putGzipJSON(ctx, manifestObjectKey(legacyRoot), &Manifest{
			Version:       legacyVersion,
			IndexerName:   "scip-typescript",
			DocumentCount: 1,
		}); err != nil {
			t.Fatalf("put legacy v%d manifest: %v", legacyVersion, err)
		}
		_, err = store.CompileAndStoreSCIPDelta(ctx, RootObjectKey("slice_1", fmt.Sprintf("ci_from_v%d", legacyVersion)), legacyRoot, nil, DeltaCompileOptions{
			CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}},
			DeletedPaths:   []string{"a.ts"},
		})
		if !errors.Is(err, ErrBaseIndexUnsupported) {
			t.Fatalf("legacy v%d base error = %v, want ErrBaseIndexUnsupported", legacyVersion, err)
		}
	}

	// 6. Inheriting PathPrefix when omitted + slice-root-relative delete_path ("turbo/packages/b/old.ts").
	deltaRoot := RootObjectKey("slice_1", "ci_inherit")
	res, err := store.CompileAndStoreSCIPDelta(ctx, deltaRoot, baseRoot, nil, DeltaCompileOptions{
		CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/org/repo"}},
		DeletedPaths:   []string{"turbo/packages/b/old.ts"},
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta(inherit): %v", err)
	}
	if res.PathPrefix != "turbo" || res.DocumentCount != 1 {
		t.Fatalf("inherit result = %+v, want PathPrefix=turbo DocumentCount=1", res)
	}
	if ok, _ := store.HasFile(ctx, deltaRoot, "/org/repo/turbo/packages/b/old.ts"); ok {
		t.Fatalf("expected turbo/packages/b/old.ts deleted")
	}
}

func TestCompileAndStoreSCIPDeltaUbiquitousTotalReferences(t *testing.T) {
	ctx := context.Background()
	store := NewShardStore(newMemObjectStore())
	opts := CompileOptions{SliceIncludedPaths: []string{"/org/repo"}}

	const symCommon = "scip-go gomod example.com/repo v0.1.0 Common()."
	// Build 510 refs in a_many.go (exceeds MaxStoredReferencesPerSymbol=500) + 5 refs in z_small.go.
	manyOccs := make([]SCIPOccurrence, 0, 511)
	manyOccs = append(manyOccs, SCIPOccurrence{
		StartLine: 1, StartCol: 1, EndLine: 1, EndCol: 7, Symbol: symCommon, SymbolRoles: RoleDefinition,
	})
	for i := 0; i < 510; i++ {
		manyOccs = append(manyOccs, SCIPOccurrence{
			StartLine: int32(i + 2), StartCol: 1, EndLine: int32(i + 2), EndCol: 7, Symbol: symCommon,
		})
	}
	smallOccs := make([]SCIPOccurrence, 0, 5)
	for i := 0; i < 5; i++ {
		smallOccs = append(smallOccs, SCIPOccurrence{
			StartLine: int32(i + 2), StartCol: 1, EndLine: int32(i + 2), EndCol: 7, Symbol: symCommon,
		})
	}

	baseSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []SCIPDocument{
			{RelativePath: "a_many.go", Language: "go", Occurrences: manyOccs},
			{RelativePath: "z_small.go", Language: "go", Occurrences: smallOccs},
		},
	})
	baseRoot := RootObjectKey("slice_1", "ci_ubiq_base")
	if _, err := store.CompileAndStoreSCIP(ctx, baseRoot, baseSCIP, opts); err != nil {
		t.Fatalf("CompileAndStoreSCIP: %v", err)
	}

	// Update z_small.go from 5 refs to 2 refs (none of z_small.go's refs were in the first 500 stored refs!).
	deltaSCIP := EncodeSCIPIndex(&SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "z_small.go",
				Language:     "go",
				Occurrences: []SCIPOccurrence{
					{StartLine: 2, StartCol: 1, EndLine: 2, EndCol: 7, Symbol: symCommon},
					{StartLine: 3, StartCol: 1, EndLine: 3, EndCol: 7, Symbol: symCommon},
				},
			},
		},
	})
	deltaRoot := RootObjectKey("slice_1", "ci_ubiq_delta")
	if _, err := store.CompileAndStoreSCIPDelta(ctx, deltaRoot, baseRoot, deltaSCIP, DeltaCompileOptions{
		CompileOptions: opts,
	}); err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta: %v", err)
	}

	rec, err := store.GetSymbol(ctx, deltaRoot, symCommon)
	if err != nil || rec == nil {
		t.Fatalf("GetSymbol: %v", err)
	}
	// 510 + 2 = 512 exact TotalReferences (no drift even above the 500 cap).
	if rec.TotalReferences != 512 {
		t.Fatalf("TotalReferences = %d, want 512 (%s)", rec.TotalReferences, fmt.Sprintf("stored=%d", len(rec.References)))
	}
}
