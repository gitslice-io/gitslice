package all

import (
	"testing"

	"gitslice.io/gitslice/build/diag"
	"gitslice.io/gitslice/build/graph"
	"gitslice.io/gitslice/build/lang/golang"
	"gitslice.io/gitslice/build/lang/rust"
	"gitslice.io/gitslice/build/lang/typescript"
)

func TestParseGoTestJSONAndRankCausalFailures(t *testing.T) {
	raw := `{"Action":"run","Package":"example.com/lib","Test":"TestAdd"}
{"Action":"output","Package":"example.com/lib","Test":"TestAdd","Output":"    lib_test.go:18: expected 4, got 5\n"}
{"Action":"fail","Package":"example.com/lib","Test":"TestAdd","Elapsed":0.01}
`
	diags, tests := golang.ParseGoTestJSON("//acme/lib:test", "lib", raw)
	if len(tests) != 1 || tests[0].Outcome != "fail" || tests[0].Name != "TestAdd" {
		t.Fatalf("unexpected tests: %+v", tests)
	}
	if len(diags) != 1 || diags[0].Path != "lib/lib_test.go" || diags[0].StartLine != 18 {
		t.Fatalf("unexpected diags: %+v", diags)
	}

	g := graph.NewGraph("acme")
	_ = g.AddTarget(&graph.Target{Address: "//acme/proto:gen", Kind: graph.KindCodegen})
	_ = g.AddTarget(&graph.Target{Address: "//acme/lib:compile", Kind: graph.KindCompile, Deps: []string{"//acme/proto:gen"}})
	_ = g.AddTarget(&graph.Target{Address: "//acme/app:compile", Kind: graph.KindCompile, Deps: []string{"//acme/lib:compile"}})

	roots, truncated := diag.RankAndDeduplicate(g, []diag.TargetDiagnostics{
		{ActionID: "a1", Target: "//acme/proto:gen", Failed: true, Diagnostics: []diag.Diagnostic{{Message: "duplicate field 4"}}},
		{ActionID: "a2", Target: "//acme/lib:compile", Failed: true, Diagnostics: []diag.Diagnostic{{Message: "undefined Foo"}, {Message: "undefined Bar"}}},
		{ActionID: "a3", Target: "//acme/app:compile", Failed: true, Diagnostics: []diag.Diagnostic{{Message: "import failed"}}},
	}, 5)
	if truncated != 0 {
		t.Fatalf("truncated = %d, want 0", truncated)
	}
	if len(roots) != 1 || roots[0].Target != "//acme/proto:gen" {
		t.Fatalf("expected single upstream root diagnostic, got %+v", roots)
	}
	if roots[0].SuppressedDownstreamErrors != 3 || len(roots[0].SuppressedDownstreamTargets) != 2 {
		t.Fatalf("expected 3 suppressed errors across 2 targets, got %+v", roots[0])
	}
}

func TestAuditSpecIntegrity(t *testing.T) {
	base := []byte(`package foo
import "testing"
func TestKeep(t *testing.T) {}
func TestDelete(t *testing.T) {}
`)
	curr := []byte(`package foo
import "testing"
//nolint:errcheck
func TestKeep(t *testing.T) { t.Skip("flaky") }
`)
	warns := DefaultRegistry().Diagnostics().AuditSpecIntegrity("pkg/foo_test.go", base, curr)
	kinds := map[string]bool{}
	for _, w := range warns {
		kinds[w.Kind] = true
	}
	for _, want := range []string{"deleted_test", "added_skip", "added_suppression"} {
		if !kinds[want] {
			t.Fatalf("expected warning kind %q in %+v", want, warns)
		}
	}
}

func TestParseCargoAndTSC(t *testing.T) {
	cargoRaw := `{"reason":"compiler-message","message":{"message":"mismatched types","level":"error","code":{"code":"E0308"},"spans":[{"file_name":"src/auth.rs","line_start":42,"line_end":42,"column_start":12,"column_end":28,"is_primary":true}]}}`
	cd, _ := rust.ParseCargoJSON("//acme/rust:compile", "rust", cargoRaw)
	if len(cd) != 1 || cd[0].Code != "E0308" || cd[0].Path != "rust/src/auth.rs" || cd[0].StartLine != 42 {
		t.Fatalf("unexpected cargo diags: %+v", cd)
	}
	tscRaw := `src/app.ts(10,5): error TS2322: Type 'number' is not assignable to type 'string'.`
	td := typescript.ParseTSC("//acme/web:typecheck", "web", tscRaw)
	if len(td) != 1 || td[0].Code != "TS2322" || td[0].Path != "web/src/app.ts" || td[0].StartLine != 10 {
		t.Fatalf("unexpected tsc diags: %+v", td)
	}
}
