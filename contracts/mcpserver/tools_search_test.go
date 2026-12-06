package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
)

func TestSearchCode_LiteralRegexGlobCommitAndCaps(t *testing.T) {
	repo := &fakeTreeRepo{
		headID: "c2",
		commits: map[string]map[string][]byte{
			"c1": {
				"/acme/app/pkg/auth.go": []byte("package pkg\nfunc VerifyToken(tok string) bool { return tok != \"\" }\n"),
			},
			"c2": {
				"/acme/app/pkg/auth.go":               []byte("package pkg\n// café VerifyToken\nfunc VerifyToken(tok string) bool { return true }\n"),
				"/acme/app/web/app.ts":                []byte("export const verifyToken = () => true;\n"),
				"/acme/app/node_modules/lib/index.js": []byte("export const VerifyToken = 1;\n"),
				"/acme/app/assets/logo.png":           []byte("VerifyToken binary ext\n"),
				"/acme/app/pkg/raw.dat.txt":           []byte{0x00, 0x01, 'V', 'e', 'r', 'i', 'f', 'y', 'T', 'o', 'k', 'e', 'n'},
				"/acme/app/pkg/huge.go":               []byte("package pkg\n// VerifyToken huge\n"),
			},
		},
		sizes: map[string]map[string]int64{
			"c2": {
				"/acme/app/pkg/huge.go": mcpSearchFileBytes + 1,
			},
		},
	}
	b := newCodeIntelTestBackend(repo)

	// 1. Default case-insensitive literal search skips node_modules, binary ext, NUL binary, and huge file.
	raw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"verifyToken"}`))
	if err != nil {
		t.Fatalf("searchCode: %v", err)
	}
	out := raw.(map[string]any)
	if out["commit_id"] != "c2" || out["truncated"] != false {
		t.Fatalf("unexpected header: commit=%v truncated=%v", out["commit_id"], out["truncated"])
	}
	matches := out["matches"].([]map[string]any)
	if len(matches) != 3 {
		t.Fatalf("matches = %+v, want 3 (2 in auth.go + 1 in app.ts)", matches)
	}
	// Check exact 1-based UTF-8 rune column for "// café VerifyToken" (rune index 8 -> col 9).
	if matches[0]["path"] != "/acme/app/pkg/auth.go" || matches[0]["line"] != 2 || matches[0]["column"] != 9 {
		t.Fatalf("match[0] = %+v, want auth.go:2:9", matches[0])
	}
	stats := out["stats"].(map[string]any)
	if stats["files_skipped_binary"].(int) < 2 || stats["files_skipped_large"].(int) != 1 || stats["files_skipped_ignored"].(int) < 1 {
		t.Fatalf("stats = %+v", stats)
	}

	// 2. case_sensitive + glob *.go matches nested auth.go only.
	csRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"VerifyToken","case_sensitive":true,"glob":"*.go"}`))
	if err != nil {
		t.Fatalf("searchCode(cs+glob): %v", err)
	}
	csMatches := csRaw.(map[string]any)["matches"].([]map[string]any)
	if len(csMatches) != 2 {
		t.Fatalf("cs+glob matches = %+v, want 2 in auth.go", csMatches)
	}

	// 3. regex mode.
	reRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"func\\s+Verify\\w+","regex":true,"case_sensitive":true}`))
	if err != nil {
		t.Fatalf("searchCode(regex): %v", err)
	}
	reMatches := reRaw.(map[string]any)["matches"].([]map[string]any)
	if len(reMatches) != 1 || reMatches[0]["line"] != 3 {
		t.Fatalf("regex matches = %+v, want line 3 only", reMatches)
	}

	// 4. include_ignored: true includes node_modules.
	incRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"VerifyToken","include_ignored":true,"glob":"*.js"}`))
	if err != nil {
		t.Fatalf("searchCode(include_ignored): %v", err)
	}
	incMatches := incRaw.(map[string]any)["matches"].([]map[string]any)
	if len(incMatches) != 1 || incMatches[0]["path"] != "/acme/app/node_modules/lib/index.js" {
		t.Fatalf("include_ignored matches = %+v", incMatches)
	}

	// 5. Pinning commit c1 sees only c1 content.
	c1Raw, err := b.searchCode(context.Background(), json.RawMessage(`{"commit":"c1","query":"VerifyToken"}`))
	if err != nil {
		t.Fatalf("searchCode(c1): %v", err)
	}
	c1Out := c1Raw.(map[string]any)
	c1Matches := c1Out["matches"].([]map[string]any)
	if c1Out["commit_id"] != "c1" || len(c1Matches) != 1 || c1Matches[0]["line"] != 2 {
		t.Fatalf("c1 search = %+v", c1Out)
	}

	// 6. max_files_scanned and max_results set truncated=true.
	capRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"VerifyToken","max_files_scanned":1}`))
	if err != nil {
		t.Fatalf("searchCode(max_files_scanned): %v", err)
	}
	if capRaw.(map[string]any)["truncated"] != true {
		t.Fatalf("expected truncated=true when max_files_scanned=1: %+v", capRaw)
	}
	resCapRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"VerifyToken","max_results":1}`))
	if err != nil {
		t.Fatalf("searchCode(max_results): %v", err)
	}
	if resCapRaw.(map[string]any)["truncated"] != true || len(resCapRaw.(map[string]any)["matches"].([]map[string]any)) != 1 {
		t.Fatalf("expected 1 match and truncated=true: %+v", resCapRaw)
	}

	// 7. Single-file path_prefix works and path traversal is rejected.
	sfRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"verifyToken","path_prefix":"web/app.ts"}`))
	if err != nil {
		t.Fatalf("searchCode(single file): %v", err)
	}
	if len(sfRaw.(map[string]any)["matches"].([]map[string]any)) != 1 {
		t.Fatalf("single file search = %+v", sfRaw)
	}
	if _, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"x","path_prefix":"../../secret"}`)); err == nil {
		t.Fatal("expected path traversal rejection")
	}
}

type fakeCodeSearchIndex struct {
	used      bool
	calls     int
	lastOpts  CodeSearchIndexOptions
	returnRes *CodeSearchIndexResult
}

func (f *fakeCodeSearchIndex) SupportsCommit(commitID string) bool {
	return commitID != ""
}

func (f *fakeCodeSearchIndex) SearchCode(_ context.Context, opts CodeSearchIndexOptions) (*CodeSearchIndexResult, bool, error) {
	f.calls++
	f.lastOpts = opts
	if !f.used {
		return nil, false, nil
	}
	return f.returnRes, true, nil
}

func TestSearchCode_CodeSearchIndexFastPathAndFallback(t *testing.T) {
	repo := &fakeTreeRepo{
		headID: "c2",
		commits: map[string]map[string][]byte{
			"c2": {
				"/acme/app/pkg/auth.go": []byte("package pkg\nfunc VerifyToken(tok string) bool { return true }\n"),
			},
		},
	}

	// 1. Fast path returns indexed searchshard results without live scanning.
	idx := &fakeCodeSearchIndex{
		used: true,
		returnRes: &CodeSearchIndexResult{
			CommitID: "c2",
			Matches: []CodeSearchIndexMatch{{
				Path:   "/acme/app/pkg/auth.go",
				Line:   2,
				Column: 6,
				Text:   "func VerifyToken(tok string) bool { return true }",
			}},
			ShardsTotal:    8,
			ShardsRouted:   1,
			RangeReads:     3,
			RangeBytesRead: 2048,
			BlobsFetched:   1,
		},
	}
	b := newCodeIntelTestBackend(repo)
	b.deps.CodeSearchIndex = idx

	raw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"VerifyToken","glob":"*.go"}`))
	if err != nil {
		t.Fatalf("searchCode fast path: %v", err)
	}
	out := raw.(map[string]any)
	stats := out["stats"].(map[string]any)
	if stats["index_source"] != "searchshard" || stats["shards_routed"] != 1 || idx.calls != 1 {
		t.Fatalf("expected searchshard fast path, got stats=%+v calls=%d", stats, idx.calls)
	}
	// Verify PathFilter honors glob + default-ignored filtering.
	if idx.lastOpts.PathFilter == nil || !idx.lastOpts.PathFilter("/acme/app/pkg/auth.go") || idx.lastOpts.PathFilter("/acme/app/node_modules/a.go") || idx.lastOpts.PathFilter("/acme/app/pkg/auth.ts") {
		t.Fatalf("PathFilter did not enforce glob and default-ignored exclusions")
	}

	// 2. When CodeSearchIndex reports used=false (e.g. cold index or broad query), fall back seamlessly to live scan.
	idx.used = false
	fbRaw, err := b.searchCode(context.Background(), json.RawMessage(`{"query":"VerifyToken"}`))
	if err != nil {
		t.Fatalf("searchCode fallback: %v", err)
	}
	fbMatches := fbRaw.(map[string]any)["matches"].([]map[string]any)
	if len(fbMatches) != 1 || fbMatches[0]["path"] != "/acme/app/pkg/auth.go" {
		t.Fatalf("unexpected fallback matches: %+v", fbMatches)
	}
}
