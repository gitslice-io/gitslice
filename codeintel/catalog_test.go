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

func TestSCIPSwiftKindsAndCatalogIndexing(t *testing.T) {
	ctx := context.Background()
	obj := newCountingObjectStore()
	store := NewShardStore(obj)

	idx := &SCIPIndex{
		Metadata: SCIPMetadata{ToolName: "scip-swift", ToolVersion: "0.3.0"},
		Documents: []SCIPDocument{
			{
				RelativePath: "Okou/Chat/ChatStore.swift",
				Language:     "swift",
				Symbols: []SCIPSymbolInfo{
					{
						Symbol:        "scip-swift xcodebuild Okou . ChatTransport#",
						DisplayName:   "ChatTransport",
						Kind:          42, // Protocol
						SignatureText: "protocol ChatTransport",
						SignatureLang: "swift",
					},
					{
						Symbol:          "scip-swift xcodebuild Okou . ChatTransport#Payload#",
						DisplayName:     "Payload",
						Kind:            3, // AssociatedType
						EnclosingSymbol: "scip-swift xcodebuild Okou . ChatTransport#",
						SignatureText:   "associatedtype Payload",
						SignatureLang:   "swift",
					},
					{
						Symbol:        "scip-swift xcodebuild Okou . ChatStore#",
						DisplayName:   "ChatStore",
						Kind:          49, // Struct
						SignatureText: "struct ChatStore: ChatTransport",
						SignatureLang: "swift",
					},
					{
						Symbol:          "scip-swift xcodebuild Okou . ChatStore#shared.",
						DisplayName:     "shared",
						Kind:            81, // StaticProperty
						EnclosingSymbol: "scip-swift xcodebuild Okou . ChatStore#",
						SignatureText:   "static let shared: ChatStore",
						SignatureLang:   "swift",
					},
					{
						Symbol:          "scip-swift xcodebuild Okou . ChatStore#send(+1).",
						Kind:            0, // Unspecified -> inferred from (+1). + #
						EnclosingSymbol: "scip-swift xcodebuild Okou . ChatStore#",
						SignatureText:   "func send(_ message: String) async throws",
						SignatureLang:   "swift",
					},
					{
						Symbol:          "scip-swift xcodebuild Okou . ChatStore#makeDefault().",
						DisplayName:     "makeDefault",
						Kind:            80, // StaticMethod
						EnclosingSymbol: "scip-swift xcodebuild Okou . ChatStore#",
						SignatureText:   "static func makeDefault() -> ChatStore",
						SignatureLang:   "swift",
					},
					{
						Symbol:          "scip-swift xcodebuild Okou . ChatStore#`subscript`().",
						DisplayName:     "subscript",
						Kind:            47, // Subscript
						EnclosingSymbol: "scip-swift xcodebuild Okou . ChatStore#",
						SignatureText:   "subscript(id: String) -> ChatThread?",
						SignatureLang:   "swift",
					},
				},
				Occurrences: []SCIPOccurrence{
					{StartLine: 1, StartCol: 10, EndLine: 1, EndCol: 23, Symbol: "scip-swift xcodebuild Okou . ChatTransport#", SymbolRoles: RoleDefinition},
					{StartLine: 2, StartCol: 18, EndLine: 2, EndCol: 25, Symbol: "scip-swift xcodebuild Okou . ChatTransport#Payload#", SymbolRoles: RoleDefinition},
					{StartLine: 5, StartCol: 8, EndLine: 5, EndCol: 17, Symbol: "scip-swift xcodebuild Okou . ChatStore#", SymbolRoles: RoleDefinition},
					{StartLine: 6, StartCol: 14, EndLine: 6, EndCol: 20, Symbol: "scip-swift xcodebuild Okou . ChatStore#shared.", SymbolRoles: RoleDefinition},
					{StartLine: 7, StartCol: 8, EndLine: 7, EndCol: 12, Symbol: "scip-swift xcodebuild Okou . ChatStore#send(+1).", SymbolRoles: RoleDefinition},
					{StartLine: 8, StartCol: 15, EndLine: 8, EndCol: 26, Symbol: "scip-swift xcodebuild Okou . ChatStore#makeDefault().", SymbolRoles: RoleDefinition},
					{StartLine: 9, StartCol: 3, EndLine: 9, EndCol: 12, Symbol: "scip-swift xcodebuild Okou . ChatStore#`subscript`().", SymbolRoles: RoleDefinition},
				},
			},
		},
	}

	parsed, err := ParseSCIP(EncodeSCIPIndex(idx))
	if err != nil {
		t.Fatalf("ParseSCIP() error = %v", err)
	}

	root := RootObjectKey("okou-ai/okou", "ci_swift_test")
	res, err := store.CompileAndStore(ctx, root, parsed, CompileOptions{
		SliceIncludedPaths: []string{"/okou-ai/okou"},
		PathPrefix:         "ios",
	})
	if err != nil {
		t.Fatalf("CompileAndStoreSCIP() error = %v", err)
	}
	if res.IndexerName != "scip-swift" || res.DocumentCount != 1 {
		t.Fatalf("unexpected compile result: %+v", res)
	}

	cat, err := store.GetSymbolCatalog(ctx, root)
	if err != nil {
		t.Fatalf("GetSymbolCatalog() error = %v", err)
	}

	// Protocol maps to normalized kind "interface" and is findable via kind:protocol or kind:interface.
	protoRes := SearchCatalog(cat, SymbolSearchOptions{Query: "ChatTransport", Kind: "protocol"})
	if len(protoRes.Matches) != 1 || protoRes.Matches[0].Entry.Kind != "interface" || protoRes.Matches[0].Entry.Path != "/okou-ai/okou/ios/Okou/Chat/ChatStore.swift" {
		t.Fatalf("SearchCatalog(ChatTransport, protocol) = %+v", protoRes)
	}

	// AssociatedType normalizes to "type".
	assocRes := SearchCatalog(cat, SymbolSearchOptions{Query: "Payload", Kind: "type"})
	if len(assocRes.Matches) != 1 || assocRes.Matches[0].Entry.EnclosingSymbol != "ChatTransport" {
		t.Fatalf("SearchCatalog(Payload, type) = %+v", assocRes)
	}

	// Overloaded Swift method with (+1). descriptor infers name "send" and kind "method".
	sendRes := SearchCatalog(cat, SymbolSearchOptions{Query: "ChatStore.send", Kind: "method"})
	if len(sendRes.Matches) != 1 || sendRes.Matches[0].Entry.Name != "send" || sendRes.Matches[0].Entry.Kind != "method" {
		t.Fatalf("SearchCatalog(ChatStore.send, method) = %+v", sendRes)
	}

	// StaticMethod and Subscript normalize to "method"; StaticProperty normalizes to "field".
	if m := SearchCatalog(cat, SymbolSearchOptions{Query: "makeDefault", Kind: "method"}); len(m.Matches) != 1 {
		t.Fatalf("SearchCatalog(makeDefault, method) = %+v", m)
	}
	if sub := SearchCatalog(cat, SymbolSearchOptions{Query: "subscript", Kind: "method"}); len(sub.Matches) != 1 {
		t.Fatalf("SearchCatalog(subscript, method) = %+v", sub)
	}
	if prop := SearchCatalog(cat, SymbolSearchOptions{Query: "shared", Kind: "field"}); len(prop.Matches) != 1 {
		t.Fatalf("SearchCatalog(shared, field) = %+v", prop)
	}
}
