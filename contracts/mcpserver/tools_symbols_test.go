package mcpserver

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"gitslice.io/gitslice/contracts/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestFindSymbols_MultiLanguageKindRankingCommitAndCaps(t *testing.T) {
	repo := &fakeTreeRepo{
		headID: "c2",
		commits: map[string]map[string][]byte{
			"c1": {
				"/acme/app/auth.go": []byte("package app\nfunc CheckAuth() bool { return true }\n"),
			},
			"c2": {
				"/acme/app/auth.go": []byte(`package app

const AuthVersion = "v2"

type AuthConfig struct {
	Issuer string
}

type Authenticator interface {
	Verify(token string) error
}

func CheckAuth() bool { return true }

func (c *AuthConfig) CheckAuthStrict() bool { return c.Issuer != "" }
`),
				"/acme/app/web/auth.ts": []byte(`export interface AuthSession {
  userId: string;
}
export function checkAuthSession(s: AuthSession): boolean {
  return s.userId !== "";
}
`),
				"/acme/app/scripts/auth.py": []byte(`class AuthClient:
    def check_auth(self):
        return True
`),
				"/acme/app/proto/auth.proto": []byte(`syntax = "proto3";
service AuthService {
  rpc CheckAuth(AuthRequest) returns (AuthResponse);
}
message AuthRequest {
  string token = 1;
}
`),
				"/acme/app/vendor/ignored.go": []byte("package vendor\nfunc CheckAuth() {}\n"),
			},
		},
	}
	b := newCodeIntelTestBackend(repo)

	// 1. Substring query across languages; exact match ranks first and vendor is skipped.
	raw, err := b.findSymbols(context.Background(), json.RawMessage(`{"query":"CheckAuth"}`))
	if err != nil {
		t.Fatalf("findSymbols: %v", err)
	}
	out := raw.(map[string]any)
	if out["commit_id"] != "c2" {
		t.Fatalf("commit_id = %v, want c2", out["commit_id"])
	}
	if out["stats"].(map[string]any)["index_source"] != "live_scan" {
		t.Fatalf("expected live_scan index_source, got %+v", out["stats"])
	}
	syms := out["symbols"].([]map[string]any)
	if len(syms) != 4 {
		t.Fatalf("symbols = %+v, want 4 (Go func, Go method, TS func, Proto rpc)", syms)
	}
	if syms[0]["name"] != "CheckAuth" || syms[0]["path"] != "/acme/app/auth.go" || syms[0]["commit_id"] != "c2" {
		t.Fatalf("expected exact Go match first, got %+v", syms[0])
	}
	for _, s := range syms {
		if s["path"] == "/acme/app/vendor/ignored.go" {
			t.Fatalf("vendor symbol should have been skipped: %+v", s)
		}
	}

	// 2. Kind filter (interface -> Go Authenticator, TS AuthSession, Proto AuthService).
	ifRaw, err := b.findSymbols(context.Background(), json.RawMessage(`{"query":"Auth","kind":"interface"}`))
	if err != nil {
		t.Fatalf("findSymbols(interface): %v", err)
	}
	ifSyms := ifRaw.(map[string]any)["symbols"].([]map[string]any)
	if len(ifSyms) != 3 {
		t.Fatalf("interface symbols = %+v, want 3", ifSyms)
	}

	// 3. Invalid kind returns structured UserError.
	if _, err := b.findSymbols(context.Background(), json.RawMessage(`{"kind":"invalid_kind"}`)); err == nil {
		t.Fatal("expected error for invalid kind")
	}

	// 4. Commit pinning returns only c1 symbols.
	c1Raw, err := b.findSymbols(context.Background(), json.RawMessage(`{"commit":"c1","query":"Auth"}`))
	if err != nil {
		t.Fatalf("findSymbols(c1): %v", err)
	}
	c1Syms := c1Raw.(map[string]any)["symbols"].([]map[string]any)
	if c1Raw.(map[string]any)["commit_id"] != "c1" || len(c1Syms) != 1 || c1Syms[0]["name"] != "CheckAuth" {
		t.Fatalf("c1 symbols = %+v", c1Raw)
	}

	// 5. Single-file path_prefix + max_results cap.
	sfRaw, err := b.findSymbols(context.Background(), json.RawMessage(`{"path_prefix":"auth.go","max_results":2}`))
	if err != nil {
		t.Fatalf("findSymbols(single file): %v", err)
	}
	sfOut := sfRaw.(map[string]any)
	if len(sfOut["symbols"].([]map[string]any)) != 2 || sfOut["truncated"] != true {
		t.Fatalf("capped single-file symbols = %+v", sfOut)
	}
}

func TestFindReferences_LiveScanFallback(t *testing.T) {
	repo := &fakeTreeRepo{
		headID: "c2",
		commits: map[string]map[string][]byte{
			"c1": {
				"/acme/app/auth/auth.go": []byte("package auth\nfunc VerifyToken(tok string) bool { return tok != \"\" }\n"),
			},
			"c2": {
				"/acme/app/auth/auth.go": []byte("package auth\nfunc VerifyToken(tok string) bool { return tok != \"\" }\n"),
				"/acme/app/cmd/main.go": []byte(`package main
import "example.com/acme/auth"
func Run() bool {
	return auth.VerifyToken("ok")
}
`),
				"/acme/app/web/app.ts": []byte(`import { verifyToken } from "./auth";
export function boot() {
  return verifyToken("ok");
}
`),
				"/acme/app/vendor/skip.go": []byte("package vendor\nfunc x() { VerifyToken(\"v\") }\n"),
			},
		},
	}
	b := newCodeIntelTestBackend(repo)

	// 1. Default case-sensitive find_references finds Go declaration + call site, skips vendor.
	raw, err := b.findReferences(context.Background(), json.RawMessage(`{"symbol":"VerifyToken"}`))
	if err != nil {
		t.Fatalf("findReferences: %v", err)
	}
	out := raw.(map[string]any)
	if out["commit_id"] != "c2" || out["case_sensitive"] != true {
		t.Fatalf("unexpected header: %+v", out)
	}
	if out["stats"].(map[string]any)["index_source"] != "live_scan" {
		t.Fatalf("expected live_scan index_source, got %+v", out["stats"])
	}
	refs := out["references"].([]map[string]any)
	if len(refs) != 2 {
		t.Fatalf("VerifyToken refs = %+v, want 2 (1 decl + 1 ref)", refs)
	}
	if refs[0]["kind"] != "declaration" || refs[0]["path"] != "/acme/app/auth/auth.go" {
		t.Fatalf("refs[0] = %+v", refs[0])
	}
	if refs[1]["kind"] != "reference" || refs[1]["path"] != "/acme/app/cmd/main.go" || refs[1]["line"] != 4 {
		t.Fatalf("refs[1] = %+v", refs[1])
	}

	// 2. Case-insensitive query also picks up TS import + call site.
	ciRaw, err := b.findReferences(context.Background(), json.RawMessage(`{"symbol":"VerifyToken","case_sensitive":false}`))
	if err != nil {
		t.Fatalf("findReferences(case_sensitive=false): %v", err)
	}
	ciRefs := ciRaw.(map[string]any)["references"].([]map[string]any)
	if len(ciRefs) != 4 {
		t.Fatalf("case-insensitive refs = %+v, want 4", ciRefs)
	}

	// 3. Kind filter = import matches Go import of "auth" package.
	impRaw, err := b.findReferences(context.Background(), json.RawMessage(`{"symbol":"auth","kind":"import"}`))
	if err != nil {
		t.Fatalf("findReferences(import): %v", err)
	}
	impRefs := impRaw.(map[string]any)["references"].([]map[string]any)
	if len(impRefs) != 2 {
		// Go import "example.com/acme/auth" + TS import from "./auth"
		t.Fatalf("import refs = %+v, want 2", impRefs)
	}

	// 4. Commit pinning to c1 returns only the declaration.
	c1Raw, err := b.findReferences(context.Background(), json.RawMessage(`{"commit":"c1","symbol":"VerifyToken"}`))
	if err != nil {
		t.Fatalf("findReferences(c1): %v", err)
	}
	c1Refs := c1Raw.(map[string]any)["references"].([]map[string]any)
	if c1Raw.(map[string]any)["commit_id"] != "c1" || len(c1Refs) != 1 || c1Refs[0]["kind"] != "declaration" {
		t.Fatalf("c1 refs = %+v", c1Raw)
	}

	// 5. Validation errors: empty symbol, invalid kind, path traversal.
	if _, err := b.findReferences(context.Background(), json.RawMessage(`{"symbol":"   "}`)); err == nil {
		t.Fatal("expected error for empty symbol")
	}
	if _, err := b.findReferences(context.Background(), json.RawMessage(`{"symbol":"VerifyToken","kind":"bad"}`)); err == nil {
		t.Fatal("expected error for invalid kind")
	}
	if _, err := b.findReferences(context.Background(), json.RawMessage(`{"symbol":"VerifyToken","path_prefix":"../../etc"}`)); err == nil {
		t.Fatal("expected error for path traversal")
	}
}

type fakeSymbolIndex struct {
	supported   map[string]bool
	lastSymOpts SymbolIndexQueryOptions
	lastRefOpts SymbolIndexRefOptions
	symRes      map[string]*SymbolIndexQueryResult
	refRes      map[string]*SymbolIndexRefResult
}

func (f *fakeSymbolIndex) SupportsCommit(commitID string) bool {
	return f.supported[commitID]
}

func (f *fakeSymbolIndex) QuerySymbols(_ context.Context, opts SymbolIndexQueryOptions) (*SymbolIndexQueryResult, error) {
	f.lastSymOpts = opts
	if res, ok := f.symRes[opts.CommitID]; ok {
		return res, nil
	}
	return &SymbolIndexQueryResult{CommitID: opts.CommitID}, nil
}

func (f *fakeSymbolIndex) FindReferences(_ context.Context, opts SymbolIndexRefOptions) (*SymbolIndexRefResult, error) {
	f.lastRefOpts = opts
	if res, ok := f.refRes[opts.CommitID]; ok {
		return res, nil
	}
	return &SymbolIndexRefResult{CommitID: opts.CommitID}, nil
}

func TestFindSymbolsAndReferences_SymbolIndexFastPath(t *testing.T) {
	ctx := context.Background()
	const (
		c1ID = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		c2ID = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	idx := &fakeSymbolIndex{
		supported: map[string]bool{c1ID: true, c2ID: true},
		symRes: map[string]*SymbolIndexQueryResult{
			c2ID: {
				CommitID: c2ID,
				Symbols: []codesearch.Symbol{
					{Name: "CheckAuth", Kind: codesearch.KindFunction, Path: "/acme/app/auth/auth.go", Line: 2, Signature: "func CheckAuth(tok string) bool"},
				},
				TreesVisited: 2,
				TreesPruned:  1,
				FilesScanned: 1,
			},
		},
		refRes: map[string]*SymbolIndexRefResult{
			c1ID: {
				CommitID: c1ID,
				References: []codesearch.Reference{
					{Name: "CheckAuth", Kind: codesearch.RefKindDeclaration, Path: "/acme/app/auth/auth.go", Line: 2},
				},
				TreesVisited: 2,
				TreesPruned:  1,
				FilesScanned: 1,
			},
			c2ID: {
				CommitID: c2ID,
				References: []codesearch.Reference{
					{Name: "CheckAuth", Kind: codesearch.RefKindDeclaration, Path: "/acme/app/auth/auth.go", Line: 2},
					{Name: "CheckAuth", Kind: codesearch.RefKindReference, Path: "/acme/app/cmd/main.go", Line: 3, Column: 19, Snippet: `func main() { auth.CheckAuth("hi") }`},
				},
				TreesVisited: 3,
				TreesPruned:  1,
				FilesScanned: 2,
			},
		},
	}

	repo := &fakeTreeRepo{
		headID:        c2ID,
		includedPaths: []string{"/acme/app"},
		commits:       map[string]map[string][]byte{},
	}
	b := NewBackend(BackendDeps{
		Slices:       repo,
		Repo:         repo,
		SymbolIndex:  idx,
		DefaultSlice: "acme/app",
		ResolveSliceRef: func(_ context.Context, _ string) (*corev1.SliceRef, error) {
			return &corev1.SliceRef{Account: "acme", Slice: "app"}, nil
		},
		FetchSingle: repo.fetchSingle,
	})

	// 1. find_symbols uses SymbolIndex with ZERO live ReadFile / ReadTrees RPCs.
	symRaw, err := b.findSymbols(ctx, json.RawMessage(`{"query":"CheckAuth"}`))
	if err != nil {
		t.Fatalf("findSymbols: %v", err)
	}
	symOut := symRaw.(map[string]any)
	symStats := symOut["stats"].(map[string]any)
	if symStats["index_source"] != "derived" || symStats["trees_pruned"] != 1 {
		t.Fatalf("unexpected symbol index stats: %+v", symStats)
	}
	if repo.readFileCalls.Load() != 0 || repo.readTreesCalls != 0 {
		t.Fatalf("SymbolIndex fast path should not call live RPCs: readFile=%d readTrees=%d", repo.readFileCalls.Load(), repo.readTreesCalls)
	}
	syms := symOut["symbols"].([]map[string]any)
	if len(syms) != 1 || syms[0]["path"] != "/acme/app/auth/auth.go" {
		t.Fatalf("findSymbols = %+v, want only /acme/app/auth/auth.go", syms)
	}

	// 2. Passing parent prefix "/acme" is intersected with slice included_paths ["/acme/app"] so sibling paths never leak.
	if _, err := b.findSymbols(ctx, json.RawMessage(`{"query":"CheckAuth","path_prefix":"/acme"}`)); err != nil {
		t.Fatalf("findSymbols(/acme): %v", err)
	}
	if !reflect.DeepEqual(idx.lastSymOpts.PathPrefixes, []string{"/acme/app"}) {
		t.Fatalf("expected PathPrefixes clamped to [/acme/app], got %v", idx.lastSymOpts.PathPrefixes)
	}

	// 3. find_references at c2 uses SymbolIndex and forwards pruned stats.
	refRaw, err := b.findReferences(ctx, json.RawMessage(`{"symbol":"CheckAuth"}`))
	if err != nil {
		t.Fatalf("findReferences c2: %v", err)
	}
	refOut := refRaw.(map[string]any)
	refStats := refOut["stats"].(map[string]any)
	if refStats["index_source"] != "derived" || refStats["trees_pruned"] != 1 {
		t.Fatalf("unexpected reference stats: %+v", refStats)
	}
	refs := refOut["references"].([]map[string]any)
	if len(refs) != 2 || refs[0]["kind"] != "declaration" || refs[1]["kind"] != "reference" || refs[1]["path"] != "/acme/app/cmd/main.go" {
		t.Fatalf("unexpected c2 refs: %+v", refs)
	}

	// 4. Commit-exact pinning to c1 passes c1ID and returns only c1 results.
	c1RefRaw, err := b.findReferences(ctx, json.RawMessage(`{"commit":"`+c1ID+`","symbol":"CheckAuth","path_prefix":"/acme"}`))
	if err != nil {
		t.Fatalf("findReferences c1: %v", err)
	}
	if idx.lastRefOpts.CommitID != c1ID || !reflect.DeepEqual(idx.lastRefOpts.PathPrefixes, []string{"/acme/app"}) {
		t.Fatalf("unexpected c1 ref opts: %+v", idx.lastRefOpts)
	}
	c1Refs := c1RefRaw.(map[string]any)["references"].([]map[string]any)
	if len(c1Refs) != 1 || c1Refs[0]["kind"] != "declaration" {
		t.Fatalf("c1 refs = %+v, want only declaration", c1Refs)
	}
}
