package merge

import (
	"os"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeGoModConcurrentDirectives(t *testing.T) {
	base := `module example.com/app

go 1.24

require (
	github.com/alpha/pkg v1.0.0
	github.com/gamma/pkg v0.9.0 // indirect
)

replace github.com/alpha/pkg => ./local/alpha
`
	ours := `module example.com/app

go 1.24

require (
	github.com/alpha/pkg v1.0.0
	github.com/beta/pkg v1.2.0
	github.com/gamma/pkg v0.9.0
)

replace (
	github.com/alpha/pkg => ./local/alpha
	github.com/beta/pkg => ./local/beta
)

exclude github.com/bad/mod v0.1.0

tool golang.org/x/tools/cmd/stringer
`
	theirs := `module example.com/app

go 1.24

toolchain go1.24.1

require (
	github.com/alpha/pkg v1.0.0
	github.com/delta/pkg v2.0.0 // indirect
	github.com/gamma/pkg v0.9.5 // indirect
)

replace github.com/alpha/pkg => ./local/alpha

retract [v1.0.0, v1.0.2] // broken release
`

	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line-level conflict in go.mod")
	}

	got, ok := TryAutoMerge("/repo/go.mod", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected go.mod structural merge to succeed")
	}
	s := string(got)

	for _, want := range []string{
		"module example.com/app",
		"go 1.24",
		"toolchain go1.24.1",
		"\tgithub.com/alpha/pkg v1.0.0\n",
		"\tgithub.com/beta/pkg v1.2.0\n",
		// Promoted to direct by ours AND version bumped by theirs -> direct at v0.9.5
		"\tgithub.com/gamma/pkg v0.9.5\n",
		"\tgithub.com/delta/pkg v2.0.0 // indirect\n",
		"github.com/alpha/pkg => ./local/alpha",
		"github.com/beta/pkg => ./local/beta",
		"exclude github.com/bad/mod v0.1.0",
		"retract [v1.0.0, v1.0.2] // broken release",
		"tool golang.org/x/tools/cmd/stringer",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("merged go.mod missing %q:\n%s", want, s)
		}
	}

	// Verify direct requires appear sorted before indirect requires.
	idxAlpha := strings.Index(s, "github.com/alpha/pkg v1.0.0")
	idxBeta := strings.Index(s, "github.com/beta/pkg v1.2.0")
	idxGamma := strings.Index(s, "github.com/gamma/pkg v0.9.5")
	idxDelta := strings.Index(s, "github.com/delta/pkg v2.0.0 // indirect")
	if !(idxAlpha < idxBeta && idxBeta < idxGamma && idxGamma < idxDelta) {
		t.Fatalf("requires not canonically grouped/sorted:\n%s", s)
	}

	// Verify idempotence.
	idem, ok := TryAutoMerge("go.mod", []byte(ours), got, got)
	if !ok || string(idem) != s {
		t.Fatalf("expected idempotent go.mod merge, ok=%v\ngot:\n%s\nwant:\n%s", ok, string(idem), s)
	}
}

func TestTryAutoMergeGoModSingleLineVsBlockForm(t *testing.T) {
	base := "module example.com/m\n\ngo 1.24\n\nrequire github.com/a/a v1.0.0\n"
	ours := "module example.com/m\n\ngo 1.24\n\nrequire (\n\tgithub.com/a/a v1.0.0\n\tgithub.com/b/b v1.1.0\n)\n"
	theirs := "module example.com/m\n\ngo 1.24\n\nrequire (\n\tgithub.com/a/a v1.0.0\n\tgithub.com/c/c v1.2.0\n)\n"

	got, ok := TryAutoMerge("sub/go.mod", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected single-line to block go.mod merge to succeed")
	}
	s := string(got)
	for _, want := range []string{"github.com/a/a v1.0.0", "github.com/b/b v1.1.0", "github.com/c/c v1.2.0"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestTryAutoMergeGoModFailSafeCases(t *testing.T) {
	t.Run("conflicting version bump for same module fails safe", func(t *testing.T) {
		base := "module example.com/m\n\ngo 1.24\n\nrequire github.com/a/a v1.0.0\n"
		ours := "module example.com/m\n\ngo 1.24\n\nrequire github.com/a/a v1.1.0\n"
		theirs := "module example.com/m\n\ngo 1.24\n\nrequire github.com/a/a v1.2.0\n"
		if got, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same require version bump, got:\n%s", string(got))
		}
	})

	t.Run("conflicting replace target fails safe", func(t *testing.T) {
		base := "module example.com/m\n\nreplace github.com/a/a => ./v1\n"
		ours := "module example.com/m\n\nreplace github.com/a/a => ./v2\n"
		theirs := "module example.com/m\n\nreplace github.com/a/a => ./v3\n"
		if got, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on replace target, got:\n%s", string(got))
		}
	})

	t.Run("conflicting go directive fails safe", func(t *testing.T) {
		base := "module example.com/m\n\ngo 1.22\n"
		ours := "module example.com/m\n\ngo 1.23\n"
		theirs := "module example.com/m\n\ngo 1.24\n"
		if got, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on go directive, got:\n%s", string(got))
		}
	})

	t.Run("conflicting module directive fails safe", func(t *testing.T) {
		base := "module example.com/a\n"
		ours := "module example.com/b\n"
		theirs := "module example.com/c\n"
		if _, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected conflict on module directive")
		}
	})

	t.Run("conflicting toolchain directive fails safe", func(t *testing.T) {
		base := "module example.com/m\n\ngo 1.24\n\ntoolchain go1.24.0\n"
		ours := "module example.com/m\n\ngo 1.24\n\ntoolchain go1.24.1\n"
		theirs := "module example.com/m\n\ngo 1.24\n\ntoolchain go1.24.2\n"
		if _, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected conflict on toolchain directive")
		}
	})

	t.Run("delete vs modify require fails safe", func(t *testing.T) {
		base := "module example.com/m\n\nrequire github.com/a/a v1.0.0\n"
		ours := "module example.com/m\n"
		theirs := "module example.com/m\n\nrequire github.com/a/a v1.1.0\n"
		if _, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected conflict on delete vs modify")
		}
	})

	t.Run("duplicate require key in input fails safe", func(t *testing.T) {
		base := "module example.com/m\n\nrequire github.com/a/a v1.0.0\n"
		ours := "module example.com/m\n\nrequire (\n\tgithub.com/a/a v1.0.0\n\tgithub.com/a/a v1.1.0\n)\n"
		theirs := "module example.com/m\n\nrequire (\n\tgithub.com/a/a v1.0.0\n\tgithub.com/b/b v1.0.0\n)\n"
		if _, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on duplicate require key")
		}
	})

	t.Run("invalid syntax fails safe", func(t *testing.T) {
		base := "module example.com/m\n"
		ours := "module example.com/m\n\nrequire (\n\tgithub.com/a/a v1.0.0\n"
		theirs := "module example.com/m\n\nrequire github.com/b/b v1.0.0\n"
		if _, ok := TryAutoMerge("go.mod", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on unclosed require block")
		}
	})
}

func TestParseRealRepoGoMod(t *testing.T) {
	data, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Skipf("cannot read repo go.mod: %v", err)
	}
	if _, ok := parseGoMod(data); !ok {
		t.Fatal("failed to parse real repo go.mod")
	}
}
