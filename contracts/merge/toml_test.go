package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeTOMLCargoAndPyproject(t *testing.T) {
	base := `# Cargo manifest

[package]
name = "demo"
version = "0.1.0"
edition = "2021"

[dependencies]
anyhow = "1.0"
serde = { version = "1.0", features = ["derive"] }
`
	ours := `# Cargo manifest

[package]
name = "demo"
version = "0.1.0"
edition = "2021"

[dependencies]
anyhow = "1.0"
serde = { version = "1.0", features = ["derive"], optional = true }
# async runtime
tokio = { version = "1.40", features = ["full"] }

[dev-dependencies]
insta = "1.39"
`
	theirs := `# Cargo manifest

[package]
name = "demo"
version = "0.2.0"
edition = "2021"

[dependencies]
anyhow = "1.0"
serde = { version = "1.0.210", features = ["derive"] }
clap = "4.5" # CLI parser

[features]
default = ["serde"]
`

	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line-level conflict in Cargo.toml")
	}

	got, ok := TryAutoMerge("crates/demo/Cargo.toml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TOML structural merge to succeed")
	}
	s := string(got)

	for _, want := range []string{
		`# Cargo manifest`,
		`version = "0.2.0"`,
		`serde = { version = "1.0.210", features = ["derive"], optional = true }`,
		`# async runtime`,
		`tokio = { version = "1.40", features = ["full"] }`,
		`clap = "4.5" # CLI parser`,
		`[dev-dependencies]`,
		`insta = "1.39"`,
		`[features]`,
		`default = ["serde"]`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("merged TOML missing %q:\n%s", want, s)
		}
	}

	// Verify section order preserved ([package] before [dependencies] before new sections).
	if !(strings.Index(s, "[package]") < strings.Index(s, "[dependencies]") &&
		strings.Index(s, "[dependencies]") < strings.Index(s, "[features]")) {
		t.Fatalf("section order broken:\n%s", s)
	}

	// Verify idempotence & round-trip validity.
	idem, ok := TryAutoMerge("Cargo.toml", []byte(ours), got, got)
	if !ok {
		t.Fatal("expected idempotent TOML merge to succeed")
	}
	if _, ok := parseTOML(idem); !ok {
		t.Fatalf("idempotent TOML output failed to parse:\n%s", string(idem))
	}
}

func TestTryAutoMergeTOMLDottedKeysArraysAndSingleSideAOT(t *testing.T) {
	base := `title = "pyproject"
tool.ruff.line-length = 100

[project]
name = "svc"
requires-python = ">=3.11"
`
	ours := `title = "pyproject"
tool.ruff.line-length = 100
tool.ruff.target-version = "py312"

[project]
name = "svc"
requires-python = ">=3.11"
version = "1.0.0"

[[bin]]
name = "worker"
path = "src/worker.py"
`
	theirs := `title = "pyproject"
tool.ruff.line-length = 100
tool.mypy.strict = true

[project]
name = "svc"
requires-python = ">=3.12"
`

	got, ok := TryAutoMerge("pyproject.toml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected pyproject.toml merge to succeed")
	}
	s := string(got)
	for _, want := range []string{
		`tool.ruff.target-version = "py312"`,
		`tool.mypy.strict = true`,
		`version = "1.0.0"`,
		`requires-python = ">=3.12"`,
		`[[bin]]`,
		`name = "worker"`,
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestTryAutoMergeTOMLFailSafeCases(t *testing.T) {
	t.Run("same key value conflict fails safe", func(t *testing.T) {
		base := "[package]\nversion = \"1.0.0\"\n"
		ours := "[package]\nversion = \"1.1.0\"\n"
		theirs := "[package]\nversion = \"2.0.0\"\n"
		if got, ok := TryAutoMerge("Cargo.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same key, got:\n%s", string(got))
		}
	})

	t.Run("delete vs modify same key fails safe", func(t *testing.T) {
		base := "[vars]\nA = \"1\"\nB = \"2\"\n"
		ours := "[vars]\nB = \"2\"\n"
		theirs := "[vars]\nA = \"changed\"\nB = \"2\"\n"
		if got, ok := TryAutoMerge("wrangler.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on delete vs modify, got:\n%s", string(got))
		}
	})

	t.Run("duplicate key in input fails safe", func(t *testing.T) {
		base := "[a]\nx = 1\n"
		ours := "[a]\nx = 1\ny = 2\ny = 3\n"
		theirs := "[a]\nx = 1\nz = 4\n"
		if _, ok := TryAutoMerge("dup.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on duplicate key")
		}
	})

	t.Run("conflicting array of tables edits fail safe", func(t *testing.T) {
		base := "name = \"app\"\n\n[[kv_namespaces]]\nbinding = \"CACHE\"\nid = \"1\"\n"
		ours := "name = \"app\"\n\n[[kv_namespaces]]\nbinding = \"CACHE\"\nid = \"1\"\n\n[[kv_namespaces]]\nbinding = \"SESSIONS\"\nid = \"2\"\n"
		theirs := "name = \"app\"\n\n[[kv_namespaces]]\nbinding = \"CACHE\"\nid = \"1\"\n\n[[kv_namespaces]]\nbinding = \"TOKENS\"\nid = \"3\"\n"
		if got, ok := TryAutoMerge("wrangler.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on concurrent [[kv_namespaces]] edits, got:\n%s", string(got))
		}
	})

	t.Run("floating comment inside modified section fails safe", func(t *testing.T) {
		base := "[dependencies]\n# Core dependencies section\n\nanyhow = \"1.0\"\n"
		ours := "[dependencies]\n# Core dependencies section\n\nanyhow = \"1.0\"\nserde = \"1.0\"\n"
		theirs := "[dependencies]\n# Core dependencies section\n\nanyhow = \"1.0\"\ntokio = \"1.40\"\n"
		if got, ok := TryAutoMerge("Cargo.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on floating comment inside modified section, got:\n%s", string(got))
		}
	})

	t.Run("cross-section dotted key vs explicit table collision fails safe", func(t *testing.T) {
		base := "name = \"app\"\n"
		ours := "name = \"app\"\na.b = 1\n"
		theirs := "name = \"app\"\n\n[a]\nc = 2\n"
		if got, ok := TryAutoMerge("collide.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe when dotted key collides with [table], got:\n%s", string(got))
		}
	})

	t.Run("invalid TOML syntax fails safe", func(t *testing.T) {
		base := "a = 1\n"
		ours := "a = 01\n" // leading zero invalid in TOML 1.0
		theirs := "a = 1\nb = 2\n"
		if _, ok := TryAutoMerge("bad.toml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on invalid TOML integer")
		}
		if _, ok := TryAutoMerge("bad.toml", []byte("a = 1\n"), []byte("[unclosed\n"), []byte("a = 1\nb = 2\n")); ok {
			t.Fatal("expected fail-safe on unclosed table header")
		}
	})
}

func TestTryAutoMergeTOMLMultilineStringAndUntouchedSectionComments(t *testing.T) {
	base := `[meta]
# Untouched floating section note

desc = """
[not_a_table]
key = "val"
"""

[deps]
a = "1.0"
`
	ours := `[meta]
# Untouched floating section note

desc = """
[not_a_table]
key = "val"
"""

[deps]
a = "1.0"
b = "2.0"
`
	theirs := `[meta]
# Untouched floating section note

desc = """
[not_a_table]
key = "val"
"""

[deps]
a = "1.0"
c = "3.0"
`
	got, ok := TryAutoMerge("config.toml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected TOML merge to succeed when floating comment is in untouched section")
	}
	s := string(got)
	for _, want := range []string{`# Untouched floating section note`, `[not_a_table]`, `b = "2.0"`, `c = "3.0"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}
