package codeintel

import (
	"context"
	"testing"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestSearchSymbolsMultiIndexOverlapAndSliceBoundary(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "okou-ai")

	monoSlice := mem.PutSlice(&corev1.SliceRef{Account: "okou-ai", Slice: "okou"}, []string{"/okou-ai/okou"}, "public")
	rustSubSlice := mem.PutSlice(&corev1.SliceRef{Account: "okou-ai", Slice: "crates"}, []string{"/okou-ai/okou/crates"}, "public")

	const commitHead = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const commitNewer = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	mem.PutCommitWithFiles(commitHead, nil, nil)

	svc := &Service{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}

	rustSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "rust-analyzer", ToolVersion: "0.3.3154"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "ably-subscriber/src/connection/endpoint.rs",
				Language:     "rust",
				Symbols: []internalcodeintel.SCIPSymbolInfo{
					{
						Symbol:        "rust-analyzer cargo ably-subscriber 2.3.0 lib/connection/endpoint/is_localhost_url().",
						DisplayName:   "is_localhost_url",
						Kind:          17, // Function
						Documentation: []string{"```rust\nfn is_localhost_url(url: &url::Url) -> bool\n```"},
					},
				},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 7, StartCol: 4, EndLine: 7, EndCol: 20, Symbol: "rust-analyzer cargo ably-subscriber 2.3.0 lib/connection/endpoint/is_localhost_url().", SymbolRoles: internalcodeintel.RoleDefinition},
					{StartLine: 54, StartCol: 21, EndLine: 54, EndCol: 37, Symbol: "rust-analyzer cargo ably-subscriber 2.3.0 lib/connection/endpoint/is_localhost_url()."},
				},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctx, monoSlice, commitHead, "/okou-ai/okou/crates", "rust-analyzer", "0.3.3154", rustSCIP, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex(rust): %v", err)
	}

	tsSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-typescript", ToolVersion: "0.6.2"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "packages/core/src/url.ts",
				Language:     "typescript",
				Symbols: []internalcodeintel.SCIPSymbolInfo{
					{
						Symbol:        "scip-typescript npm @okouai/core 1.0.0 src/`url.ts`/isLocalhostUrl().",
						DisplayName:   "isLocalhostUrl",
						Kind:          17,
						Documentation: []string{"```ts\nfunction isLocalhostUrl(raw: string): boolean\n```"},
					},
				},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 12, StartCol: 17, EndLine: 12, EndCol: 31, Symbol: "scip-typescript npm @okouai/core 1.0.0 src/`url.ts`/isLocalhostUrl().", SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctx, monoSlice, commitHead, "/okou-ai/okou/turbo", "scip-typescript", "0.6.2", tsSCIP, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex(ts): %v", err)
	}

	ktSCIP := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "scip-java", ToolVersion: "0.11.2"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "app/src/main/java/ai/okou/MainActivity.kt",
				Language:     "kotlin",
				Symbols: []internalcodeintel.SCIPSymbolInfo{
					{
						Symbol:        "scip-java gradle okou 1.0 ai/okou/MainActivity#",
						DisplayName:   "MainActivity",
						Kind:          7, // Class
						Documentation: []string{"```kotlin\nclass MainActivity : ComponentActivity\n```"},
					},
				},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 10, StartCol: 6, EndLine: 10, EndCol: 18, Symbol: "scip-java gradle okou 1.0 ai/okou/MainActivity#", SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})
	if _, err := svc.IngestSCIPIndex(ctx, monoSlice, commitHead, "apps/android", "scip-java", "0.11.2", ktSCIP, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex(kotlin): %v", err)
	}

	// 1. Multi-language search across Rust, TypeScript, and Kotlin on monorepo slice.
	resp, err := svc.SearchSymbols(ctx, &corev1.SearchSymbolsRequest{
		Slice: monoSlice.GetRef(),
		Query: "localhost",
		Kind:  "fn",
	})
	if err != nil {
		t.Fatalf("SearchSymbols(multi): %v", err)
	}
	if resp.GetPrecision() != PrecisionPrecise || resp.GetIndexesSearched() != 3 || len(resp.GetSymbols()) != 2 {
		t.Fatalf("SearchSymbols(multi) = precision=%q indexes=%d symbols=%d (%+v)", resp.GetPrecision(), resp.GetIndexesSearched(), len(resp.GetSymbols()), resp.GetSymbols())
	}
	// Rust symbol has 1 reference vs TS 0 references -> ranks first on tied rank 3.
	if resp.GetSymbols()[0].GetName() != "is_localhost_url" || resp.GetSymbols()[0].GetIndexerName() != "rust-analyzer" {
		t.Fatalf("expected is_localhost_url first, got %+v", resp.GetSymbols()[0])
	}

	// 2. Slice-relative path_prefix narrows to turbo/ and skips crates/ and apps/android/ indexes.
	turboResp, err := svc.SearchSymbols(ctx, &corev1.SearchSymbolsRequest{
		Slice:      monoSlice.GetRef(),
		Query:      "localhost",
		PathPrefix: "turbo",
	})
	if err != nil {
		t.Fatalf("SearchSymbols(turbo): %v", err)
	}
	if turboResp.GetIndexesSearched() != 1 || len(turboResp.GetSymbols()) != 1 || turboResp.GetSymbols()[0].GetName() != "isLocalhostUrl" {
		t.Fatalf("SearchSymbols(turbo) = %+v", turboResp)
	}

	// 2b. Slice-relative path_prefix on an index stored with slice-relative manifest PathPrefix ("apps/android").
	ktResp, err := svc.SearchSymbols(ctx, &corev1.SearchSymbolsRequest{
		Slice:      monoSlice.GetRef(),
		Query:      "MainActivity",
		Kind:       "class",
		PathPrefix: "apps/android",
	})
	if err != nil {
		t.Fatalf("SearchSymbols(kotlin): %v", err)
	}
	if ktResp.GetIndexesSearched() != 1 || len(ktResp.GetSymbols()) != 1 || ktResp.GetSymbols()[0].GetIndexerName() != "scip-java" {
		t.Fatalf("SearchSymbols(kotlin) = %+v", ktResp)
	}

	// 3. Newer commit without exact index reports precise_mapped.
	mappedResp, err := svc.SearchSymbols(ctx, &corev1.SearchSymbolsRequest{
		Slice:    monoSlice.GetRef(),
		CommitId: commitNewer,
		Query:    "is_localhost_url",
	})
	if err != nil {
		t.Fatalf("SearchSymbols(mapped): %v", err)
	}
	if mappedResp.GetPrecision() != PrecisionPreciseMapped || len(mappedResp.GetSymbols()) != 1 || mappedResp.GetSymbols()[0].GetPrecision() != PrecisionPreciseMapped {
		t.Fatalf("SearchSymbols(mapped) = %+v", mappedResp)
	}

	// 4. Sub-slice inherits overlapping parent index while strictly enforcing slice boundary (never leaks turbo/).
	subResp, err := svc.SearchSymbols(ctx, &corev1.SearchSymbolsRequest{
		Slice: rustSubSlice.GetRef(),
		Query: "localhost",
	})
	if err != nil {
		t.Fatalf("SearchSymbols(sub-slice): %v", err)
	}
	if len(subResp.GetSymbols()) != 1 || subResp.GetSymbols()[0].GetPath() != "/okou-ai/okou/crates/ably-subscriber/src/connection/endpoint.rs" {
		t.Fatalf("sub-slice leaked or missed symbols: %+v", subResp.GetSymbols())
	}
}
