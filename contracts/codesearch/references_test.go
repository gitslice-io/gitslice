package codesearch

import (
	"reflect"
	"testing"
)

func TestNormalizeReferenceKind(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"declaration", RefKindDeclaration, true},
		{"def", RefKindDeclaration, true},
		{"definition", RefKindDeclaration, true},
		{"reference", RefKindReference, true},
		{"call", RefKindReference, true},
		{"import", RefKindImport, true},
		{"bogus", "", false},
	}
	for _, tc := range cases {
		got, ok := NormalizeReferenceKind(tc.in)
		if got != tc.want || ok != tc.ok {
			t.Errorf("NormalizeReferenceKind(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAnalyzeGoFile_ImportsDeclarationsAndReferences(t *testing.T) {
	src := []byte(`package auth

import (
	"fmt"
	cfg "example.com/acme/config/v2"
	"example.com/acme/tokens"
)

// CheckAuth in comment should be ignored.
type Verifier struct {
	Issuer string
}

func CheckAuth(v *Verifier, raw string) error {
	_ = "CheckAuth in string should be ignored"
	tok := tokens.Parse(raw)
	return fmt.Errorf("%s:%v", cfg.DefaultIssuer, v.Verify(tok))
}

func (v *Verifier) Verify(tok string) bool {
	return v.Issuer != "" && tok != ""
}
`)

	analysis := AnalyzeFile("/acme/auth/auth.go", src)

	if len(analysis.Imports) != 3 {
		t.Fatalf("imports = %+v, want 3", analysis.Imports)
	}
	if analysis.Imports[0].Name != "fmt" || analysis.Imports[0].Target != "fmt" {
		t.Fatalf("import[0] = %+v", analysis.Imports[0])
	}
	if analysis.Imports[1].Name != "cfg" || analysis.Imports[1].Target != "example.com/acme/config/v2" {
		t.Fatalf("import[1] = %+v", analysis.Imports[1])
	}
	if analysis.Imports[2].Name != "tokens" || analysis.Imports[2].Target != "example.com/acme/tokens" {
		t.Fatalf("import[2] = %+v", analysis.Imports[2])
	}

	// FindSymbolReferencesInFile for Verifier: 1 declaration + 2 references (param & receiver).
	verRefs := FindSymbolReferencesInFile("/acme/auth/auth.go", src, "Verifier", "", true)
	if len(verRefs) != 3 {
		t.Fatalf("Verifier refs = %+v, want 3 (1 decl + 2 refs)", verRefs)
	}
	if verRefs[0].Kind != RefKindDeclaration || verRefs[0].Line != 10 {
		t.Fatalf("Verifier decl = %+v", verRefs[0])
	}
	if verRefs[1].Kind != RefKindReference || verRefs[1].Line != 14 {
		t.Fatalf("Verifier ref[1] = %+v", verRefs[1])
	}
	if verRefs[2].Kind != RefKindReference || verRefs[2].Line != 20 {
		t.Fatalf("Verifier ref[2] = %+v", verRefs[2])
	}

	// CheckAuth appears only once (declaration); comment and string occurrences must be ignored.
	checkRefs := FindSymbolReferencesInFile("/acme/auth/auth.go", src, "CheckAuth", "", true)
	if len(checkRefs) != 1 || checkRefs[0].Kind != RefKindDeclaration {
		t.Fatalf("CheckAuth refs = %+v, want single declaration only", checkRefs)
	}

	// Verify has 1 call-site reference (line 17) and 1 declaration (line 20).
	verifyRefs := FindSymbolReferencesInFile("/acme/auth/auth.go", src, "Verify", "", true)
	if len(verifyRefs) != 2 {
		t.Fatalf("Verify refs = %+v, want 2", verifyRefs)
	}
	if verifyRefs[0].Kind != RefKindReference || verifyRefs[0].Line != 17 {
		t.Fatalf("Verify call site = %+v", verifyRefs[0])
	}
	if verifyRefs[1].Kind != RefKindDeclaration || verifyRefs[1].Line != 20 {
		t.Fatalf("Verify decl = %+v", verifyRefs[1])
	}

	// Import lookup matches both alias ("cfg") and base path segment ("config").
	cfgImports := FindSymbolReferencesInFile("/acme/auth/auth.go", src, "config", RefKindImport, true)
	if len(cfgImports) != 1 || cfgImports[0].Target != "example.com/acme/config/v2" {
		t.Fatalf("config imports = %+v", cfgImports)
	}
	aliasRefs := FindSymbolReferencesInFile("/acme/auth/auth.go", src, "cfg", "", true)
	if len(aliasRefs) != 2 || aliasRefs[0].Kind != RefKindImport || aliasRefs[1].Kind != RefKindReference {
		t.Fatalf("cfg refs = %+v, want 1 import + 1 reference", aliasRefs)
	}
}

func TestAnalyzeMultiLanguageReferencesAndImports(t *testing.T) {
	t.Run("TypeScript", func(t *testing.T) {
		src := []byte(`import { verifyToken, AuthConfig as Cfg } from "./auth";
// verifyToken in comment
const label = "verifyToken in string";
export function runAuth(c: Cfg) {
  return verifyToken(c);
}
`)
		refs := FindSymbolReferencesInFile("/acme/web/main.ts", src, "verifyToken", "", true)
		if len(refs) != 2 {
			t.Fatalf("TS verifyToken refs = %+v, want 1 import + 1 ref", refs)
		}
		if refs[0].Kind != RefKindImport || refs[0].Target != "./auth" {
			t.Fatalf("TS import = %+v", refs[0])
		}
		if refs[1].Kind != RefKindReference || refs[1].Line != 5 {
			t.Fatalf("TS ref = %+v", refs[1])
		}

		cfgRefs := FindSymbolReferencesInFile("/acme/web/main.ts", src, "Cfg", "", true)
		if len(cfgRefs) != 2 || cfgRefs[0].Kind != RefKindImport || cfgRefs[1].Kind != RefKindReference {
			t.Fatalf("TS Cfg refs = %+v", cfgRefs)
		}
	})

	t.Run("Python", func(t *testing.T) {
		src := []byte(`from acme.auth import verify_token, Session as Sess
"""
verify_token in docstring
"""
# verify_token in comment
def handle_req(s: Sess):
    msg = "verify_token in string"
    return verify_token(s)
`)
		refs := FindSymbolReferencesInFile("/acme/py/handler.py", src, "verify_token", "", true)
		if len(refs) != 2 {
			t.Fatalf("Py verify_token refs = %+v, want 1 import + 1 ref", refs)
		}
		if refs[0].Kind != RefKindImport || refs[0].Target != "acme.auth" {
			t.Fatalf("Py import = %+v", refs[0])
		}
		if refs[1].Kind != RefKindReference || refs[1].Line != 8 {
			t.Fatalf("Py ref = %+v", refs[1])
		}
	})

	t.Run("Rust", func(t *testing.T) {
		src := []byte(`use crate::auth::{Token, verify_token};
pub fn run(t: Token) -> bool {
    verify_token(&t)
}
`)
		refs := FindSymbolReferencesInFile("/acme/rs/lib.rs", src, "verify_token", "", true)
		if len(refs) != 2 || refs[0].Kind != RefKindImport || refs[1].Kind != RefKindReference {
			t.Fatalf("Rust verify_token refs = %+v", refs)
		}
	})

	t.Run("Protobuf", func(t *testing.T) {
		src := []byte(`syntax = "proto3";
import "core/v1/auth.proto";
service Gateway {
  rpc Login(AuthRequest) returns (AuthResponse);
}
`)
		impRefs := FindSymbolReferencesInFile("/acme/proto/gw.proto", src, "auth", RefKindImport, true)
		if len(impRefs) != 1 || impRefs[0].Target != "core/v1/auth.proto" {
			t.Fatalf("Proto auth imports = %+v", impRefs)
		}
		reqRefs := FindSymbolReferencesInFile("/acme/proto/gw.proto", src, "AuthRequest", RefKindReference, true)
		if len(reqRefs) != 1 || reqRefs[0].Line != 4 {
			t.Fatalf("Proto AuthRequest refs = %+v", reqRefs)
		}
	})
}

func TestAnalyzeFile_LimitsAndDeterminism(t *testing.T) {
	src := []byte(`package sample

func Foo() {
	Bar()
	Bar()
	Bar()
	Bar()
}
`)
	lim := AnalysisLimits{
		MaxSymbols:       10,
		MaxImports:       10,
		MaxRefsPerFile:   10,
		MaxRefsPerSymbol: 2,
	}
	a1 := AnalyzeFileWithLimits("/acme/a.go", src, lim)
	a2 := AnalyzeFileWithLimits("/acme/a.go", src, lim)
	if !reflect.DeepEqual(a1, a2) {
		t.Fatalf("non-deterministic analysis:\n%#v\nvs\n%#v", a1, a2)
	}
	if !a1.RefsTruncated {
		t.Fatal("expected RefsTruncated = true when MaxRefsPerSymbol=2")
	}
	if len(a1.References) != 2 {
		t.Fatalf("bounded references len = %d, want 2", len(a1.References))
	}
	// Uncapped FindSymbolReferencesInFile must still return all 4 calls.
	all := FindSymbolReferencesInFile("/acme/a.go", src, "Bar", RefKindReference, true)
	if len(all) != 4 {
		t.Fatalf("uncapped Bar refs = %d, want 4", len(all))
	}
}
