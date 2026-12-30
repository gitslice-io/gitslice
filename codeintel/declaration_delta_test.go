package codeintel

import (
	"strings"
	"testing"
)

func TestAnalyzeFileDeltaGoSignatureVsBodyAndStructComparability(t *testing.T) {
	oldSrc := []byte(`package billing

// Charge bills an account.
func Charge(id string, amount int64) error {
	if amount <= 0 {
		return nil
	}
	return nil
}

// Token identifies a payment token.
type Token struct {
	ID string
}

func helper(x int) int {
	return x + 1
}
`)
	// 1. Body-only edit + comment edit -> implementation_only, Charge is implementation_changed.
	bodyOnlySrc := []byte(`package billing

// Charge bills an account with logging.
func Charge(id string, amount int64) error {
	if amount <= 0 {
		return nil
	}
	_ = id
	return nil
}

// Token identifies a payment token.
type Token struct {
	ID string
}

func helper(x int) int {
	return x + 1
}
`)
	delta := AnalyzeFileDelta("/acct/billing/charge.go", FileStatePresent, oldSrc, FileStatePresent, bodyOnlySrc)
	if delta.ImpactKind != FileImpactImplementationOnly {
		t.Fatalf("expected implementation_only, got %s (changes=%+v)", delta.ImpactKind, delta.ChangedDeclarations)
	}
	if len(delta.ChangedDeclarations) != 1 || delta.ChangedDeclarations[0].Name != "Charge" || delta.ChangedDeclarations[0].ChangeKind != ChangeImplementationChanged {
		t.Fatalf("unexpected changed decls: %+v", delta.ChangedDeclarations)
	}

	// 2. Adding an unexported field to an exported struct changes Go comparability -> signature_changed!
	unexportedFieldSrc := []byte(`package billing

// Charge bills an account.
func Charge(id string, amount int64) error {
	if amount <= 0 {
		return nil
	}
	return nil
}

type Token struct {
	ID    string
	cache []byte
}

func helper(x int) int {
	return x + 1
}
`)
	delta2 := AnalyzeFileDelta("/acct/billing/charge.go", FileStatePresent, oldSrc, FileStatePresent, unexportedFieldSrc)
	if delta2.ImpactKind != FileImpactPublicAPIChanged {
		t.Fatalf("expected public_api_changed when adding unexported struct field, got %s", delta2.ImpactKind)
	}
	if len(delta2.ChangedDeclarations) != 1 || delta2.ChangedDeclarations[0].Name != "Token" || delta2.ChangedDeclarations[0].ChangeKind != ChangeSignatureChanged {
		t.Fatalf("expected Token signature_changed, got %+v", delta2.ChangedDeclarations)
	}

	// 3. Comment-only edit -> no_semantic_change!
	commentOnlySrc := []byte(`package billing

// Charge bills an account (updated doc comment).
func Charge(id string, amount int64) error {
	// inner comment
	if amount <= 0 {
		return nil
	}
	return nil
}

type Token struct {
	ID string
}

func helper(x int) int {
	return x + 1
}
`)
	delta3 := AnalyzeFileDelta("/acct/billing/charge.go", FileStatePresent, oldSrc, FileStatePresent, commentOnlySrc)
	if delta3.ImpactKind != FileImpactNoSemanticChange {
		t.Fatalf("expected no_semantic_change for comment-only edit, got %s (%+v)", delta3.ImpactKind, delta3.ChangedDeclarations)
	}
}

func TestAnalyzeFileDeltaMultiLanguage(t *testing.T) {
	t.Run("TypeScript", func(t *testing.T) {
		oldTS := []byte(`export interface User {
  id: string;
}

export function greet(name: string): string {
  return "hi " + name;
}

function internalHelper(x: number): number {
  return x * 2;
}
`)
		newTS := []byte(`export interface User {
  id: string;
  email: string;
}

export function greet(name: string): string {
  return "hello " + name;
}

function internalHelper(x: number): number {
  return x * 3;
}
`)
		d := AnalyzeFileDelta("/acct/web/user.ts", FileStatePresent, oldTS, FileStatePresent, newTS)
		if d.ImpactKind != FileImpactPublicAPIChanged {
			t.Fatalf("expected public_api_changed, got %s", d.ImpactKind)
		}
		byName := make(map[string]ChangedDeclaration)
		for _, cd := range d.ChangedDeclarations {
			byName[cd.Name] = cd
		}
		if byName["User"].ChangeKind != ChangeSignatureChanged || byName["User"].Visibility != VisibilityPublic {
			t.Fatalf("expected User public signature_changed, got %+v", byName["User"])
		}
		if byName["greet"].ChangeKind != ChangeImplementationChanged {
			t.Fatalf("expected greet implementation_changed, got %+v", byName["greet"])
		}
		if byName["internalHelper"].Visibility != VisibilityPrivate {
			t.Fatalf("expected internalHelper private, got %+v", byName["internalHelper"])
		}
	})

	t.Run("Python", func(t *testing.T) {
		oldPy := []byte(`def fetch_user(user_id: str) -> dict:
    """Fetch user record."""
    return {"id": user_id}

def _normalize(val: str) -> str:
    return val.strip()
`)
		newPy := []byte(`def fetch_user(user_id: str, include_roles: bool = False) -> dict:
    """Fetch user record."""
    return {"id": user_id, "roles": include_roles}

def _normalize(val: str) -> str:
    return val.lower().strip()
`)
		d := AnalyzeFileDelta("/acct/py/users.py", FileStatePresent, oldPy, FileStatePresent, newPy)
		if d.ImpactKind != FileImpactPublicAPIChanged {
			t.Fatalf("expected public_api_changed, got %s (%+v)", d.ImpactKind, d.ChangedDeclarations)
		}
		if len(d.ChangedDeclarations) != 2 {
			t.Fatalf("expected 2 changed decls, got %+v", d.ChangedDeclarations)
		}
		if d.ChangedDeclarations[0].Name != "fetch_user" || d.ChangedDeclarations[0].ChangeKind != ChangeSignatureChanged || d.ChangedDeclarations[0].Visibility != VisibilityPublic {
			t.Fatalf("unexpected fetch_user: %+v", d.ChangedDeclarations[0])
		}
		if d.ChangedDeclarations[1].Name != "_normalize" || d.ChangedDeclarations[1].ChangeKind != ChangeImplementationChanged || d.ChangedDeclarations[1].Visibility != VisibilityPrivate {
			t.Fatalf("unexpected _normalize: %+v", d.ChangedDeclarations[1])
		}
	})

	t.Run("Rust", func(t *testing.T) {
		oldRs := []byte(`pub fn compute(x: i32) -> i32 {
    x + 1
}

pub(crate) fn internal_calc(x: i32) -> i32 {
    x * 2
}

fn secret() -> i32 {
    42
}
`)
		newRs := []byte(`pub fn compute(x: i32) -> i32 {
    x + 2
}

pub(crate) fn internal_calc(x: i64) -> i64 {
    x * 2
}

fn secret() -> i32 {
    42
}
`)
		d := AnalyzeFileDelta("/acct/crate/lib.rs", FileStatePresent, oldRs, FileStatePresent, newRs)
		if d.ImpactKind != FileImpactPublicAPIChanged {
			t.Fatalf("expected public_api_changed (restricted pub(crate) signature changed), got %s", d.ImpactKind)
		}
		byName := make(map[string]ChangedDeclaration)
		for _, cd := range d.ChangedDeclarations {
			byName[cd.Name] = cd
		}
		if byName["compute"].ChangeKind != ChangeImplementationChanged || byName["compute"].Visibility != VisibilityPublic {
			t.Fatalf("unexpected compute: %+v", byName["compute"])
		}
		if byName["internal_calc"].ChangeKind != ChangeSignatureChanged || byName["internal_calc"].Visibility != VisibilityRestricted {
			t.Fatalf("unexpected internal_calc: %+v", byName["internal_calc"])
		}
	})

	t.Run("Protobuf", func(t *testing.T) {
		oldProto := []byte(`syntax = "proto3";
package acme.v1;

service BillingService {
  rpc Charge(ChargeRequest) returns (ChargeResponse);
}

message ChargeRequest {
  string id = 1;
}
`)
		newProto := []byte(`syntax = "proto3";
package acme.v1;

service BillingService {
  rpc Charge(ChargeRequest) returns (ChargeResponse);
}

message ChargeRequest {
  string id = 1;
  int64 amount_cents = 2;
}
`)
		d := AnalyzeFileDelta("/acct/proto/billing.proto", FileStatePresent, oldProto, FileStatePresent, newProto)
		if d.ImpactKind != FileImpactPublicAPIChanged {
			t.Fatalf("expected public_api_changed for proto field addition, got %s", d.ImpactKind)
		}
		found := false
		for _, cd := range d.ChangedDeclarations {
			if cd.Name == "ChargeRequest" && cd.Kind == "message" && cd.ChangeKind == ChangeSignatureChanged {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected ChargeRequest message signature_changed, got %+v", d.ChangedDeclarations)
		}
	})
}

func TestAnalyzeFileDeltaOverloadsAndReadStates(t *testing.T) {
	// Java overloaded methods with identical name — editing one overload must NOT clobber the other!
	oldJava := []byte(`public class Sender {
    public void send(String value) {
        System.out.println(value);
    }
    public void send(byte[] value) {
        System.out.println(value.length);
    }
}
`)
	newJava := []byte(`public class Sender {
    public void send(String value) {
        System.out.println("v2:" + value);
    }
    public void send(byte[] value) {
        System.out.println(value.length);
    }
}
`)
	d := AnalyzeFileDelta("/acct/java/Sender.java", FileStatePresent, oldJava, FileStatePresent, newJava)
	if d.ImpactKind != FileImpactImplementationOnly {
		t.Fatalf("expected implementation_only for Java overload body edit, got %s (%+v)", d.ImpactKind, d.ChangedDeclarations)
	}
	if len(d.ChangedDeclarations) != 1 || d.ChangedDeclarations[0].Name != "send" || d.ChangedDeclarations[0].ChangeKind != ChangeImplementationChanged {
		t.Fatalf("expected single overload body change, got %+v", d.ChangedDeclarations)
	}

	// Oversized old file shrinking to present must NOT fabricate added declarations!
	dOver := AnalyzeFileDelta("/acct/big/gen.go", FileStateOversized, nil, FileStatePresent, []byte("package big\nfunc Foo() {}\n"))
	if dOver.ImpactKind != FileImpactSkipped || len(dOver.ChangedDeclarations) != 0 {
		t.Fatalf("expected skipped with 0 fabricated decls for oversized old snapshot, got %+v", dOver)
	}

	// Config and non-code files.
	dCfg := AnalyzeFileDelta("/acct/app/.gitslice/config.yaml", FileStatePresent, []byte("version: 2\n"), FileStatePresent, []byte("version: 2\nchecks: []\n"))
	if dCfg.ImpactKind != FileImpactConfigOrBuild {
		t.Fatalf("expected config_or_build, got %s", dCfg.ImpactKind)
	}
	dDoc := AnalyzeFileDelta("/acct/app/README.md", FileStatePresent, []byte("# Hi\n"), FileStatePresent, []byte("# Hello\n"))
	if dDoc.ImpactKind != FileImpactNonCode {
		t.Fatalf("expected non_code, got %s", dDoc.ImpactKind)
	}
}

func TestMatchDeclarationToSCIPRejectsAmbiguousAndLocal(t *testing.T) {
	shard := &FileShard{
		Path: "/acct/pkg/a.go",
		Occurrences: []FileOccurrence{
			// Line 5: `func Run(val int)` — both Run and local parameter `val` are definitions!
			{StartLine: 5, StartCol: 6, EndLine: 5, EndCol: 9, Symbol: "scip-go gomod example.com/pkg Run().", SymbolRoles: RoleDefinition},
			{StartLine: 5, StartCol: 10, EndLine: 5, EndCol: 13, Symbol: "local:/acct/pkg/a.go:0", SymbolRoles: RoleDefinition},
			// Line 10: two ambiguous definitions for `Dup` on same span.
			{StartLine: 10, StartCol: 5, EndLine: 10, EndCol: 8, Symbol: "scip-go gomod example.com/pkg Dup1#Dup.", SymbolRoles: RoleDefinition},
			{StartLine: 10, StartCol: 5, EndLine: 10, EndCol: 8, Symbol: "scip-go gomod example.com/pkg Dup2#Dup.", SymbolRoles: RoleDefinition},
		},
	}
	sym, ok := MatchDeclarationToSCIP(shard, SourceRange{StartLine: 5, StartCol: 6, EndLine: 5, EndCol: 9}, "Run")
	if !ok || !strings.HasSuffix(sym, "Run().") {
		t.Fatalf("expected unambiguous match for Run, got (%q, %v)", sym, ok)
	}
	if sym, ok := MatchDeclarationToSCIP(shard, SourceRange{StartLine: 5, StartCol: 10, EndLine: 5, EndCol: 13}, "val"); ok {
		t.Fatalf("expected local symbol to be rejected, got %q", sym)
	}
	if sym, ok := MatchDeclarationToSCIP(shard, SourceRange{StartLine: 10, StartCol: 5, EndLine: 10, EndCol: 8}, "Dup"); ok {
		t.Fatalf("expected ambiguous match to be rejected, got %q", sym)
	}
}

func TestExtractFileDeclarationsDocSummary(t *testing.T) {
	goSrc := []byte(`package demo

// ComputeScore calculates the normalized rank.
// Second line ignored.
func ComputeScore(x int) int {
	return x
}
`)
	decls, lang, ok := ExtractFileDeclarations("/acct/demo/score.go", goSrc)
	if !ok || lang != "Go" || len(decls) != 1 {
		t.Fatalf("unexpected go decls: ok=%v lang=%q decls=%+v", ok, lang, decls)
	}
	if decls[0].DocSummary != "ComputeScore calculates the normalized rank." {
		t.Fatalf("unexpected doc summary: %q", decls[0].DocSummary)
	}
}

func TestBuildDirectoryRollupDeterministic(t *testing.T) {
	entries := BuildDirectoryRollup([]DirectoryRollupInput{
		{Path: "/acct/pkg/b/one.go", SymbolName: "Foo"},
		{Path: "/acct/pkg/a/x.go", SymbolName: "Bar"},
		{Path: "/acct/pkg/a/y.go", SymbolName: "Foo"},
		{Path: "/acct/pkg/a/y.go", SymbolName: "Bar"},
	}, 10, 5)
	if len(entries) != 2 {
		t.Fatalf("expected 2 dirs, got %+v", entries)
	}
	if entries[0].DirPath != "/acct/pkg/a" || entries[0].ExternalReferenceCount != 3 || entries[0].AffectedFileCount != 2 {
		t.Fatalf("unexpected top dir: %+v", entries[0])
	}
	if len(entries[0].SampleSymbols) != 2 || entries[0].SampleSymbols[0] != "Bar" || entries[0].SampleSymbols[1] != "Foo" {
		t.Fatalf("expected sorted sample symbols, got %+v", entries[0].SampleSymbols)
	}
}
