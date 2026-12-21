package codeintel

import (
	"context"
	"testing"
)

func TestCASSymbolCatalogRoundTripAndSearchRanking(t *testing.T) {
	cat := &SymbolCatalog{
		Entries: []SymbolCatalogEntry{
			{
				Name:            "is_localhost_url",
				Symbol:          "rust-analyzer cargo ably-subscriber 2.3.0 lib/connection/endpoint/is_localhost_url().",
				Kind:            "function",
				Path:            "/okou-ai/okou/crates/ably-subscriber/src/connection/endpoint.rs",
				StartLine:       7,
				StartCol:        4,
				EndLine:         7,
				EndCol:          20,
				Signature:       "fn is_localhost_url(url: &url::Url) -> bool",
				TotalReferences: 3,
			},
			{
				Name:            "MainActivity",
				Symbol:          "scip-java maven . . ai/okou/android/MainActivity#",
				Kind:            "class",
				Path:            "/okou-ai/okou/android/app/src/main/kotlin/ai/okou/android/MainActivity.kt",
				StartLine:       76,
				StartCol:        7,
				EndLine:         76,
				EndCol:          19,
				Signature:       "public final class MainActivity : AppCompatActivity",
				TotalReferences: 127,
			},
			{
				Name:            "launchActivity",
				Symbol:          "scip-java maven . . ai/okou/android/MainActivity#launchActivity().",
				Kind:            "method",
				Path:            "/okou-ai/okou/android/app/src/main/kotlin/ai/okou/android/MainActivity.kt",
				StartLine:       110,
				StartCol:        10,
				EndLine:         110,
				EndCol:          24,
				Signature:       "fun launchActivity(intent: Intent)",
				EnclosingSymbol: "MainActivity",
				TotalReferences: 5,
			},
			{
				Name:            "WEBSITE_TEMPLATE_ITEMS",
				Symbol:          "scip-typescript npm @okouai/core 8.1013.0 src/`website-template-items.ts`/WEBSITE_TEMPLATE_ITEMS.",
				Kind:            "const",
				Path:            "/okou-ai/okou/turbo/packages/core/src/website-template-items.ts",
				StartLine:       23,
				StartCol:        14,
				EndLine:         23,
				EndCol:          36,
				Signature:       "var WEBSITE_TEMPLATE_ITEMS: readonly WebsiteTemplateItem[]",
				TotalReferences: 7,
			},
		},
	}
	sortCatalogEntries(cat.Entries)

	encoded, err := EncodeCASSymbolCatalog(cat)
	if err != nil {
		t.Fatalf("EncodeCASSymbolCatalog() error = %v", err)
	}
	decoded, err := DecodeCASSymbolCatalog(encoded)
	if err != nil {
		t.Fatalf("DecodeCASSymbolCatalog() error = %v", err)
	}
	if len(decoded.Entries) != len(cat.Entries) {
		t.Fatalf("decoded len = %d, want %d", len(decoded.Entries), len(cat.Entries))
	}

	// Exact match ranks 0.
	res := SearchCatalog(decoded, SymbolSearchOptions{Query: "MainActivity"})
	if len(res.Matches) != 1 || res.Matches[0].Entry.Name != "MainActivity" || res.Matches[0].Rank != 0 {
		t.Fatalf("SearchCatalog(MainActivity) = %+v", res)
	}

	// CamelCase / snake_case word boundary match ("Activity" matches MainActivity and launchActivity).
	res = SearchCatalog(decoded, SymbolSearchOptions{Query: "Activity"})
	if len(res.Matches) != 2 || res.Matches[0].Entry.Name != "MainActivity" || res.Matches[0].Rank != 3 {
		t.Fatalf("SearchCatalog(Activity) = %+v, want MainActivity first (higher refs)", res)
	}

	// Snake_case word boundary match ("localhost" matches is_localhost_url).
	res = SearchCatalog(decoded, SymbolSearchOptions{Query: "localhost", Kind: "fn"})
	if len(res.Matches) != 1 || res.Matches[0].Entry.Name != "is_localhost_url" || res.Matches[0].Rank != 3 {
		t.Fatalf("SearchCatalog(localhost, fn) = %+v", res)
	}

	// Qualified match ("MainActivity.launch").
	res = SearchCatalog(decoded, SymbolSearchOptions{Query: "MainActivity.launch"})
	if len(res.Matches) != 1 || res.Matches[0].Entry.Name != "launchActivity" {
		t.Fatalf("SearchCatalog(MainActivity.launch) = %+v", res)
	}

	// PathPrefix filtering.
	res = SearchCatalog(decoded, SymbolSearchOptions{
		Query:        "a",
		PathPrefixes: []string{"/okou-ai/okou/crates"},
	})
	if len(res.Matches) != 1 || res.Matches[0].Entry.Name != "is_localhost_url" {
		t.Fatalf("SearchCatalog(path_prefix=crates) = %+v", res)
	}
}

func TestShardStoreSymbolCatalogFullDeltaFastForwardAndSidecarFallback(t *testing.T) {
	ctx := context.Background()
	obj := newCountingObjectStore()
	store := NewShardStore(obj)

	idx := &SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "pkg/alpha.go",
				Language:     "go",
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        "scip-go gomod example.com/app pkg/Alpha().",
						DisplayName:   "Alpha",
						Kind:          17, // Function
						Documentation: []string{"```go\nfunc Alpha() error\n```\nAlpha does work."},
					},
					{
						Symbol:        "scip-go gomod example.com/app pkg/Beta().",
						DisplayName:   "Beta",
						Kind:          17,
						Documentation: []string{"```go\nfunc Beta() int\n```"},
					},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 11, Symbol: "scip-go gomod example.com/app pkg/Alpha().", SymbolRoles: RoleDefinition},
					{StartLine: 15, StartCol: 6, EndLine: 15, EndCol: 10, Symbol: "scip-go gomod example.com/app pkg/Beta().", SymbolRoles: RoleDefinition},
					{StartLine: 16, StartCol: 3, EndLine: 16, EndCol: 8, Symbol: "scip-go gomod example.com/app pkg/Alpha()."},
				},
			},
		},
	}

	root1 := RootObjectKey("slice_1", "ci_1")
	if _, err := store.CompileAndStore(ctx, root1, idx, CompileOptions{SliceIncludedPaths: []string{"/acme/app"}}); err != nil {
		t.Fatalf("CompileAndStore() error = %v", err)
	}

	m1, err := store.GetManifest(ctx, root1)
	if err != nil {
		t.Fatalf("GetManifest() error = %v", err)
	}
	if m1.CatalogKey == "" {
		t.Fatalf("expected Manifest.CatalogKey to be populated")
	}

	cat1, err := store.GetSymbolCatalog(ctx, root1)
	if err != nil {
		t.Fatalf("GetSymbolCatalog(root1) error = %v", err)
	}
	res := SearchCatalog(cat1, SymbolSearchOptions{Query: "Alpha"})
	if len(res.Matches) != 1 || res.Matches[0].Entry.Signature != "func Alpha() error" || res.Matches[0].Entry.TotalReferences != 1 {
		t.Fatalf("SearchCatalog(Alpha) = %+v", res)
	}

	// Fast-forward preserves CatalogKey by reference.
	rootFF := RootObjectKey("slice_1", "ci_ff")
	if _, err := store.FastForwardManifest(ctx, rootFF, root1, nil, CompileOptions{SliceIncludedPaths: []string{"/acme/app"}}); err != nil {
		t.Fatalf("FastForwardManifest() error = %v", err)
	}
	mFF, err := store.GetManifest(ctx, rootFF)
	if err != nil {
		t.Fatalf("GetManifest(rootFF) error = %v", err)
	}
	if mFF.CatalogKey != m1.CatalogKey {
		t.Fatalf("fast-forward CatalogKey = %q, want %q", mFF.CatalogKey, m1.CatalogKey)
	}

	// Delta replacing pkg/alpha.go removes Beta and adds Gamma.
	deltaIdx := &SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-go", ToolVersion: "0.1.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "pkg/alpha.go",
				Language:     "go",
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        "scip-go gomod example.com/app pkg/Alpha().",
						DisplayName:   "Alpha",
						Kind:          17,
						Documentation: []string{"```go\nfunc Alpha() error\n```"},
					},
					{
						Symbol:        "scip-go gomod example.com/app pkg/Gamma().",
						DisplayName:   "Gamma",
						Kind:          17,
						Documentation: []string{"```go\nfunc Gamma() string\n```"},
					},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 11, Symbol: "scip-go gomod example.com/app pkg/Alpha().", SymbolRoles: RoleDefinition},
					{StartLine: 20, StartCol: 6, EndLine: 20, EndCol: 11, Symbol: "scip-go gomod example.com/app pkg/Gamma().", SymbolRoles: RoleDefinition},
				},
			},
		},
	}
	deltaBytes := EncodeSCIPIndex(deltaIdx)
	rootDelta := RootObjectKey("slice_1", "ci_delta")
	if _, err := store.CompileAndStoreSCIPDelta(ctx, rootDelta, root1, deltaBytes, DeltaCompileOptions{
		CompileOptions: CompileOptions{SliceIncludedPaths: []string{"/acme/app"}},
	}); err != nil {
		t.Fatalf("CompileAndStoreSCIPDelta() error = %v", err)
	}
	catDelta, err := store.GetSymbolCatalog(ctx, rootDelta)
	if err != nil {
		t.Fatalf("GetSymbolCatalog(rootDelta) error = %v", err)
	}
	if r := SearchCatalog(catDelta, SymbolSearchOptions{Query: "Beta"}); len(r.Matches) != 0 {
		t.Fatalf("expected removed Beta absent from delta catalog, got %+v", r)
	}
	if r := SearchCatalog(catDelta, SymbolSearchOptions{Query: "Gamma"}); len(r.Matches) != 1 || r.Matches[0].Entry.StartLine != 20 {
		t.Fatalf("expected added Gamma at line 20 in delta catalog, got %+v", r)
	}

	// Simulate an already-uploaded v3 manifest with empty CatalogKey (lazy sidecar fallback).
	mLegacy := *m1
	mLegacy.CatalogKey = ""
	rootLegacy := RootObjectKey("slice_1", "ci_legacy_v3")
	if _, err := store.putGzipJSON(ctx, manifestObjectKey(rootLegacy), &mLegacy); err != nil {
		t.Fatalf("store legacy v3 manifest: %v", err)
	}
	catLegacy, err := store.GetSymbolCatalog(ctx, rootLegacy)
	if err != nil {
		t.Fatalf("GetSymbolCatalog(rootLegacy) error = %v", err)
	}
	if r := SearchCatalog(catLegacy, SymbolSearchOptions{Query: "Beta"}); len(r.Matches) != 1 {
		t.Fatalf("expected lazy sidecar catalog to contain Beta, got %+v", r)
	}

	// GC keeps referenced CatalogKeys alive while removing unreferenced ones.
	refs, err := store.CollectReferencedCASKeys(ctx, []string{rootFF})
	if err != nil {
		t.Fatalf("CollectReferencedCASKeys() error = %v", err)
	}
	if _, ok := refs[m1.CatalogKey]; !ok {
		t.Fatalf("expected CollectReferencedCASKeys to retain shared CatalogKey %s", m1.CatalogKey)
	}
	if err := store.DeleteUnreferencedCASKeys(ctx, root1, refs); err != nil {
		t.Fatalf("DeleteUnreferencedCASKeys(root1) error = %v", err)
	}
	if _, err := store.GetSymbolCatalog(ctx, rootFF); err != nil {
		t.Fatalf("shared CatalogKey was unexpectedly deleted: %v", err)
	}
}
