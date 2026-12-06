package merge

import (
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
)

func TestTryAutoMergeJSONCDispatchAndCommentPreservation(t *testing.T) {
	base := `// TypeScript configuration
{
  /* Core compiler options */
  "compilerOptions": {
    "target": "ES2022", // modern target
    "strict": true,
    // "noImplicitAny": true,
  },
  "include": [
    "src", // source root
  ],
}
`
	ours := `// TypeScript configuration
{
  /* Core compiler options */
  "compilerOptions": {
    "target": "ES2022", // modern target
    "strict": true,
    // Enable bundler resolution
    "moduleResolution": "bundler",
    // "noImplicitAny": true,
  },
  "include": [
    "src", // source root
  ],
}
`
	theirs := `// TypeScript configuration
{
  /* Core compiler options */
  "compilerOptions": {
    "target": "ES2022", // modern target
    "strict": true,
    "noEmit": true, // typecheck only
    // "noImplicitAny": true,
  },
  "include": [
    "src", // source root
  ],
}
`

	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line-level conflict in tsconfig.json")
	}

	paths := []string{
		"tsconfig.json",
		"web/tsconfig.app.json",
		"jsconfig.json",
		".vscode/settings.json",
		"repo/.vscode/launch.json",
		"config/app.jsonc",
	}
	for _, p := range paths {
		got, ok := TryAutoMerge(p, []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatalf("expected JSONC auto-merge to succeed for %s", p)
		}
		s := string(got)
		for _, want := range []string{
			`// TypeScript configuration`,
			`/* Core compiler options */`,
			`"target": "ES2022", // modern target`,
			`// Enable bundler resolution`,
			`"moduleResolution": "bundler",`,
			`"noEmit": true, // typecheck only`,
			`// "noImplicitAny": true,`,
			`"src", // source root`,
		} {
			if !strings.Contains(s, want) {
				t.Fatalf("path %s merged JSONC missing %q:\n%s", p, want, s)
			}
		}
		// Verify idempotence.
		idem, ok := TryAutoMerge(p, []byte(ours), got, got)
		if !ok || string(idem) != s {
			t.Fatalf("path %s merge not idempotent:\ngot:\n%s\nwant:\n%s", p, string(idem), s)
		}
	}

	// Regular .json files with comments still fail safe via strict mergeJSON.
	if _, ok := TryAutoMerge("package.json", []byte(base), []byte(ours), []byte(theirs)); ok {
		t.Fatal("expected plain package.json with comments to decline via strict RFC 8259 mergeJSON")
	}
}

func TestTryAutoMergeJSONCVscodeSettings(t *testing.T) {
	base := `{
  // Editor defaults
  "editor.tabSize": 2,
  "editor.formatOnSave": true,
}
`
	ours := `{
  // Editor defaults
  "editor.tabSize": 2,
  "editor.formatOnSave": true,
  "go.useLanguageServer": true,
}
`
	theirs := `{
  // Editor defaults
  "editor.tabSize": 2,
  "editor.formatOnSave": true,
  "files.trimTrailingWhitespace": true,
}
`
	got, ok := TryAutoMerge(".vscode/settings.json", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected .vscode/settings.json merge to succeed")
	}
	s := string(got)
	for _, want := range []string{`// Editor defaults`, `"go.useLanguageServer": true`, `"files.trimTrailingWhitespace": true`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestTryAutoMergeJSONCFailSafeCases(t *testing.T) {
	t.Run("same key modified differently conflicts", func(t *testing.T) {
		base := "{\n  \"strict\": true,\n}\n"
		ours := "{\n  \"strict\": false,\n}\n"
		theirs := "{\n  \"strict\": \"yes\",\n}\n"
		if got, ok := TryAutoMerge("tsconfig.json", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on same key, got:\n%s", string(got))
		}
	})

	t.Run("conflicting comment edit on same key conflicts", func(t *testing.T) {
		base := "{\n  \"strict\": true, // base\n}\n"
		ours := "{\n  \"strict\": true, // ours\n}\n"
		theirs := "{\n  \"strict\": true, // theirs\n}\n"
		if got, ok := TryAutoMerge("cfg.jsonc", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on conflicting inline comments, got:\n%s", string(got))
		}
	})

	t.Run("detached floating comment inside modified object fails safe", func(t *testing.T) {
		base := "{\n  // General section note\n\n  \"a\": 1,\n}\n"
		ours := "{\n  // General section note\n\n  \"a\": 1,\n  \"b\": 2,\n}\n"
		theirs := "{\n  // General section note\n\n  \"a\": 1,\n  \"c\": 3,\n}\n"
		if got, ok := TryAutoMerge("cfg.jsonc", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected fail-safe on detached floating comment, got:\n%s", string(got))
		}
	})

	t.Run("delete vs comment modification conflicts", func(t *testing.T) {
		base := "{\n  \"a\": 1,\n  \"b\": 2,\n}\n"
		ours := "{\n  \"b\": 2,\n}\n"
		theirs := "{\n  // keep a\n  \"a\": 1,\n  \"b\": 2,\n}\n"
		if got, ok := TryAutoMerge("cfg.jsonc", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict on delete vs comment edit, got:\n%s", string(got))
		}
	})

	t.Run("duplicate key fails safe", func(t *testing.T) {
		base := "{\n  \"a\": 1\n}\n"
		ours := "{\n  \"a\": 1,\n  \"b\": 2,\n  \"b\": 3\n}\n"
		theirs := "{\n  \"a\": 1,\n  \"c\": 4\n}\n"
		if _, ok := TryAutoMerge("dup.jsonc", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatal("expected fail-safe on duplicate key")
		}
	})

	t.Run("invalid JSONC syntax fails safe", func(t *testing.T) {
		if _, ok := TryAutoMerge("bad.jsonc", []byte(`{"a":1}`), []byte(`{/* unclosed`), []byte(`{"a":1,"b":2}`)); ok {
			t.Fatal("expected fail-safe on unclosed block comment")
		}
		if _, ok := TryAutoMerge("bad.jsonc", []byte(`{"a":1}`), []byte(`{"a":1,,}`), []byte(`{"a":1,"b":2}`)); ok {
			t.Fatal("expected fail-safe on double comma")
		}
		if _, ok := TryAutoMerge("bad.jsonc", []byte(`{"a":1}`), []byte(`{a: 1}`), []byte(`{"a":1,"b":2}`)); ok {
			t.Fatal("expected fail-safe on unquoted key")
		}
	})
}
