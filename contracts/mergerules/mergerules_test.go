package mergerules

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestParseAndMatch(t *testing.T) {
	f, err := Parse("/acme/app", []byte(`version: 1
rules:
  - paths: ["go.sum", "**/go.sum"]
    merge: union
  - paths: ["Cargo.lock"]
    merge: regenerate
    check: "regen-cargo"
  - paths: ["**/*.lock"]
    merge: newest
  - paths: ["pnpm-lock.yaml"]
    merge: recheck
    recheck: ["lockfile-check", "lockfile-check"]
    recheck_on_base_change: true
  - paths: ["package-lock.json"]
    merge: regenerate:regen-npm
    command: "npm install --package-lock-only"
    recheck: ["npm-ci"]
  - paths: ["migrations/**"]
    merge: fail
  - paths: ["strict/**"]
    merge: line
    recheck: ["strict-check"]
    recheck_on_base_change: true
  - paths: ["smart/**"]
    merge: ast
    recheck: ["ast-verify"]
    recheck_on_base_change: true
`))
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]Strategy{
		"/acme/app/go.sum":             Union,
		"/acme/app/tools/go.sum":       Union,
		"/acme/app/web/yarn.lock":      Newest,
		"/acme/app/pnpm-lock.yaml":     Recheck,
		"/acme/app/package-lock.json":  Regenerate,
		"/acme/app/Cargo.lock":         Regenerate,
		"/acme/app/migrations/001.sql": Fail,
		"/acme/app/strict/handler.go":  Line,
		"/acme/app/smart/service.ts":   AST,
		"/acme/app/main.go":            "",
		"/acme/other/go.sum":           "",
	} {
		got, _ := f.Match(p)
		if got != want {
			t.Errorf("Match(%s) = %q, want %q", p, got, want)
		}
	}

	r, ok := f.MatchRule("/acme/app/package-lock.json")
	if !ok || r.Strategy != Regenerate || r.Check != "regen-npm" || r.Command != "npm install --package-lock-only" || !reflect.DeepEqual(r.Recheck, []string{"npm-ci"}) {
		t.Fatalf("MatchRule(package-lock.json) = (%+v, %v)", r, ok)
	}
	rc, ok := f.MatchRule("/acme/app/pnpm-lock.yaml")
	if !ok || rc.Strategy != Recheck || !rc.RecheckOnBaseChange || !reflect.DeepEqual(rc.Recheck, []string{"lockfile-check"}) {
		t.Fatalf("MatchRule(pnpm-lock.yaml) = (%+v, %v)", rc, ok)
	}
	astRule, ok := f.MatchRule("/acme/app/smart/service.ts")
	if !ok || astRule.Strategy != AST || !astRule.RecheckOnBaseChange || !reflect.DeepEqual(astRule.Recheck, []string{"ast-verify"}) {
		t.Fatalf("MatchRule(smart/service.ts) = (%+v, %v)", astRule, ok)
	}
	lineRule, ok := f.MatchRule("/acme/app/strict/handler.go")
	if !ok || lineRule.Strategy != Line || !lineRule.RecheckOnBaseChange || !reflect.DeepEqual(lineRule.Recheck, []string{"strict-check"}) {
		t.Fatalf("MatchRule(strict/handler.go) = (%+v, %v)", lineRule, ok)
	}
	if !f.HasBaseChangeRecheck() {
		t.Fatal("HasBaseChangeRecheck() = false, want true")
	}
	if _, ok := f.MatchBaseChangeRecheck("/acme/app/pnpm-lock.yaml"); !ok {
		t.Fatal("MatchBaseChangeRecheck(pnpm-lock.yaml) = false, want true")
	}
	if _, ok := f.MatchBaseChangeRecheck("/acme/app/smart/service.ts"); !ok {
		t.Fatal("MatchBaseChangeRecheck(smart/service.ts) = false, want true")
	}
	if _, ok := f.MatchBaseChangeRecheck("/acme/app/go.sum"); ok {
		t.Fatal("MatchBaseChangeRecheck(go.sum) = true, want false")
	}
}

func TestMatchBaseChangeRecheckRespectsFirstMatchingRule(t *testing.T) {
	f, err := Parse("/acme/app", []byte(`version: 1
rules:
  - paths: ["safe/**"]
    merge: line
  - paths: ["**"]
    merge: ast
    recheck: ["verify"]
    recheck_on_base_change: true
`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.MatchBaseChangeRecheck("/acme/app/safe/a.go"); ok {
		t.Fatal("MatchBaseChangeRecheck(safe/a.go) = true, want false because earlier rule wins")
	}
	if rule, ok := f.MatchBaseChangeRecheck("/acme/app/other/b.go"); !ok || rule.Strategy != AST {
		t.Fatalf("MatchBaseChangeRecheck(other/b.go) = (%+v, %v), want AST rule", rule, ok)
	}
}

func TestParseRefuses(t *testing.T) {
	for _, doc := range []string{
		"version: 2\nrules: []\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: both\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: regenerate:\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: regenerate\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: regenerate:a\n    check: b\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: union\n    command: echo hi\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: ast\n    command: echo hi\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: line\n    check: regen\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: fail\n    command: echo hi\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: recheck\n    check: regen\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: recheck\n    recheck: [\"\"]\n",
		"version: 1\nrules:\n  - paths: [\"/abs\"]\n    merge: union\n",
		"version: 1\nrules:\n  - merge: union\n",
		"version: 1\nrules:\n  - paths: [\"x\"]\n    merge: union\n    extra: 1\n",
	} {
		if _, err := Parse("/a", []byte(doc)); err == nil {
			t.Errorf("Parse accepted:\n%s", doc)
		}
	}
}

func TestLookupNearestFileWins(t *testing.T) {
	files := map[string]string{
		"/acme/.gitslice/config.yaml":           "version: 1\nmerge:\n  rules:\n    - paths: [\"**/go.sum\"]\n      merge: newest\n",
		"/acme/app/.gitslice/config.yaml":       "version: 1\nmerge:\n  rules:\n    - paths: [\"**/*.lock\"]\n      merge: ours\n    - paths: [\"**\"]\n      merge: line\n",
		"/acme/app/smart/.gitslice/config.yaml": "version: 1\nmerge:\n  rules:\n    - paths: [\"**\"]\n      merge: ast\n",
	}
	read := func(p string) ([]byte, bool, error) {
		d, ok := files[p]
		return []byte(d), ok, nil
	}
	// The nearest file (/acme/app/.gitslice/config.yaml) matches ** with merge: line (does NOT fall back to /acme).
	if s, ok, err := Lookup("/acme/app/go.sum", read); err != nil || !ok || s != Line {
		t.Fatalf("Lookup(app/go.sum) = %q %v %v, want line", s, ok, err)
	}
	// Subfolder /acme/app/smart overrides back to merge: ast.
	if s, ok, err := Lookup("/acme/app/smart/handler.go", read); err != nil || !ok || s != AST {
		t.Fatalf("Lookup(app/smart/handler.go) = %q %v %v, want ast", s, ok, err)
	}
	if s, ok, _ := Lookup("/acme/lib/go.sum", read); !ok || s != Newest {
		t.Fatalf("Lookup(lib/go.sum) = %q %v", s, ok)
	}
	if s, ok, _ := Lookup("/acme/app/x/y.lock", read); !ok || s != Ours {
		t.Fatalf("Lookup(app/x/y.lock) = %q %v", s, ok)
	}
	if got := ConfigPaths("/acme/app/go.sum"); !reflect.DeepEqual(got, []string{"/acme/app/.gitslice/config.yaml", "/acme/.gitslice/config.yaml"}) {
		t.Fatalf("ConfigPaths = %v", got)
	}
}

func TestMergeUnion(t *testing.T) {
	base := "a h1\nb h1\nc h1\n"
	ours := "a h1\nc h1\nd h1\n"         // removed b, added d
	theirs := "a h1\nb h1\nc h1\ne h1\n" // added e
	got := string(MergeUnion([]byte(base), []byte(ours), []byte(theirs)))
	if got != "a h1\nc h1\ne h1\nd h1\n" {
		t.Fatalf("MergeUnion = %q", got)
	}
	if !strings.HasSuffix(string(MergeUnion(nil, []byte("x\n"), []byte("y\n"))), "\n") {
		t.Fatal("union should end with a newline")
	}
}

func TestParseAndLookupMergeOnSubmit(t *testing.T) {
	fUnset, err := Parse("/acme/app", []byte("version: 1\n"))
	if err != nil {
		t.Fatalf("Parse(unset): %v", err)
	}
	if fUnset.MergeOnSubmit != nil {
		t.Fatalf("MergeOnSubmit(unset) = %v, want nil", *fUnset.MergeOnSubmit)
	}

	fTrue, err := Parse("/acme/app", []byte("version: 1\nmerge_on_submit: true\n"))
	if err != nil {
		t.Fatalf("Parse(true): %v", err)
	}
	if fTrue.MergeOnSubmit == nil || !*fTrue.MergeOnSubmit {
		t.Fatalf("MergeOnSubmit(true) = %v, want true", fTrue.MergeOnSubmit)
	}

	fFalse, err := Parse("/acme/app", []byte("version: 1\nmerge_on_submit: false\n"))
	if err != nil {
		t.Fatalf("Parse(false): %v", err)
	}
	if fFalse.MergeOnSubmit == nil || *fFalse.MergeOnSubmit {
		t.Fatalf("MergeOnSubmit(false) = %v, want false", fFalse.MergeOnSubmit)
	}

	files := map[string]string{
		"/acme/.gitslice/config.yaml":            "version: 1\nmerge:\n  merge_on_submit: true\n",
		"/acme/app/.gitslice/config.yaml":        "version: 1\nmerge:\n  rules:\n    - paths: [\"go.sum\"]\n      merge: union\n",
		"/acme/app/strict/.gitslice/config.yaml": "version: 1\nmerge:\n  merge_on_submit: false\n",
	}
	resolver := NewResolver(func(_ context.Context, _, cfg string) ([]byte, bool, error) {
		raw, ok := files[cfg]
		return []byte(raw), ok, nil
	})

	// Subfolder with rules-only config.yaml inherits parent's merge_on_submit: true.
	got, ok, err := LookupMergeOnSubmitWithResolver(context.Background(), resolver, "t1", "acme", "/acme/app/main.go")
	if err != nil || !ok || !got {
		t.Fatalf("inherit from parent: got=(%v, %v, %v), want (true, true, nil)", got, ok, err)
	}
	// Explicit false in deeper folder overrides parent's true.
	got, ok, err = LookupMergeOnSubmitWithResolver(context.Background(), resolver, "t1", "acme", "/acme/app/strict/db.go")
	if err != nil || !ok || got {
		t.Fatalf("override to false: got=(%v, %v, %v), want (false, true, nil)", got, ok, err)
	}
	// Unrelated account without config.yaml returns ok=false.
	got, ok, err = LookupMergeOnSubmitWithResolver(context.Background(), resolver, "t1", "other", "/other/pkg/a.go")
	if err != nil || ok || got {
		t.Fatalf("unset account: got=(%v, %v, %v), want (false, false, nil)", got, ok, err)
	}
}
