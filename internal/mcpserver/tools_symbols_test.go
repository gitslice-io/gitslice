package mcpserver

import (
	"context"
	"encoding/json"
	"testing"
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
