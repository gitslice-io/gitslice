package service

import (
	"context"
	"testing"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestParseSymbolSearchQuery(t *testing.T) {
	cases := []struct {
		raw      string
		wantSym  string
		wantKind string
		wantOK   bool
	}{
		{"sym:MainActivity", "MainActivity", "", true},
		{"sym:is_localhost kind:fn", "is_localhost", "fn", true},
		{"kind:class symbol:MainActivity", "MainActivity", "class", true},
		{"SYM:DoWork KIND:function", "DoWork", "function", true},
		{"sym:", "", "", false},
		{"kind:function", "", "", false},
		{"sym:Foo bar", "", "", false},
		{"plain text query", "", "", false},
	}
	for _, tc := range cases {
		gotSym, gotKind, gotOK := parseSymbolSearchQuery(tc.raw)
		if gotOK != tc.wantOK || gotSym != tc.wantSym || gotKind != tc.wantKind {
			t.Errorf("parseSymbolSearchQuery(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, gotSym, gotKind, gotOK, tc.wantSym, tc.wantKind, tc.wantOK)
		}
	}
}

func TestSearchCodeRoutesSymQueryToCodeIntel(t *testing.T) {
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	mem := memory.New()
	mem.AddAccount("user_alice", "okou-ai")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "okou-ai", Slice: "okou"}, []string{"/okou-ai/okou"}, "public")

	const commitHead = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
	mem.PutCommitWithFiles(commitHead, nil, nil)

	ciSvc := &CodeIntelService{
		Auth:        mem.Auth,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Changesets:  mem.Changesets,
		CodeIntel:   mem.CodeIntel,
		ObjectStore: mem.Objects,
	}
	repoSvc := &RepositoryService{
		Auth:        mem.Auth,
		Repository:  mem.Repository,
		Slices:      mem.Slices,
		ObjectStore: mem.Objects,
		CodeIntel:   ciSvc,
	}

	scipBytes := internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{ToolName: "rust-analyzer", ToolVersion: "0.3.3154"},
		Documents: []internalcodeintel.SCIPDocument{
			{
				RelativePath: "crates/ably-subscriber/src/connection/endpoint.rs",
				Language:     "rust",
				Symbols: []internalcodeintel.SCIPSymbolInfo{
					{
						Symbol:        "rust-analyzer cargo ably-subscriber 2.3.0 lib/connection/endpoint/is_localhost_url().",
						DisplayName:   "is_localhost_url",
						Kind:          17,
						Documentation: []string{"```rust\nfn is_localhost_url(url: &url::Url) -> bool\n```"},
					},
				},
				Occurrences: []internalcodeintel.SCIPOccurrence{
					{StartLine: 7, StartCol: 4, EndLine: 7, EndCol: 20, Symbol: "rust-analyzer cargo ably-subscriber 2.3.0 lib/connection/endpoint/is_localhost_url().", SymbolRoles: internalcodeintel.RoleDefinition},
				},
			},
		},
	})
	if _, err := ciSvc.IngestSCIPIndex(ctx, slice, commitHead, "", "rust-analyzer", "0.3.3154", scipBytes, "user_alice", nil); err != nil {
		t.Fatalf("IngestSCIPIndex: %v", err)
	}

	resp, err := repoSvc.SearchCode(ctx, &corev1.SearchCodeRequest{
		Slice: slice.GetRef(),
		Query: "sym:is_localhost kind:fn",
	})
	if err != nil {
		t.Fatalf("SearchCode(sym:): %v", err)
	}
	if resp.GetIndexSource() != "codeintel" {
		t.Fatalf("IndexSource = %q, want codeintel", resp.GetIndexSource())
	}
	if len(resp.GetMatches()) != 1 {
		t.Fatalf("expected 1 match, got %d (%+v)", len(resp.GetMatches()), resp.GetMatches())
	}
	m := resp.GetMatches()[0]
	if m.GetPath() != "/okou-ai/okou/crates/ably-subscriber/src/connection/endpoint.rs" || m.GetLine() != 7 || m.GetColumn() != 4 {
		t.Fatalf("unexpected match location: %+v", m)
	}
	if m.GetText() != "fn is_localhost_url(url: &url::Url) -> bool" {
		t.Fatalf("unexpected match text: %q", m.GetText())
	}
}
