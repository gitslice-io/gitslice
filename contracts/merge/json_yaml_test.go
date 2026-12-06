package merge

import (
	"encoding/json"
	"strings"
	"testing"

	"gitslice.io/gitslice/core/diffutil"
	"gopkg.in/yaml.v3"
)

func TestTryAutoMergeJSONConcurrentKeysAndNestedObjects(t *testing.T) {
	base := `{
  "name": "gitslice",
  "version": "1.0.0",
  "scripts": {
    "build": "vite build"
  },
  "dependencies": {
    "react": "^19.0.0"
  }
}
`
	ours := `{
  "name": "gitslice",
  "version": "1.0.0",
  "scripts": {
    "build": "vite build",
    "lint": "eslint ."
  },
  "dependencies": {
    "react": "^19.0.0",
    "zod": "^3.23.0"
  }
}
`
	theirs := `{
  "name": "gitslice",
  "version": "1.1.0",
  "scripts": {
    "build": "vite build",
    "test": "vitest run"
  },
  "dependencies": {
    "react": "^19.0.0",
    "lucide-react": "^0.400.0"
  }
}
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict on trailing commas in JSON objects")
	}

	got, ok := TryAutoMerge("/acme/web/package.json", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected JSON key-level merge to succeed")
	}

	var parsed map[string]any
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("merged JSON invalid: %v\n%s", err, string(got))
	}
	if parsed["version"] != "1.1.0" {
		t.Fatalf("version = %v, want 1.1.0", parsed["version"])
	}
	scripts := parsed["scripts"].(map[string]any)
	if scripts["lint"] != "eslint ." || scripts["test"] != "vitest run" || scripts["build"] != "vite build" {
		t.Fatalf("scripts = %+v", scripts)
	}
	deps := parsed["dependencies"].(map[string]any)
	if deps["zod"] != "^3.23.0" || deps["lucide-react"] != "^0.400.0" || deps["react"] != "^19.0.0" {
		t.Fatalf("dependencies = %+v", deps)
	}
}

func TestTryAutoMergeJSONDeletionAndFailSafe(t *testing.T) {
	t.Run("independent deletion and modification", func(t *testing.T) {
		base := "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 3\n}\n"
		ours := "{\n  \"b\": 20,\n  \"c\": 3\n}\n"
		theirs := "{\n  \"a\": 1,\n  \"b\": 2\n}\n"
		got, ok := TryAutoMerge("cfg.json", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected clean JSON merge for disjoint delete + modify")
		}
		var parsed map[string]any
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("invalid merged JSON: %v", err)
		}
		if len(parsed) != 1 || parsed["b"] != float64(20) {
			t.Fatalf("unexpected merged JSON: %+v", parsed)
		}
	})

	t.Run("same key modified differently conflicts", func(t *testing.T) {
		base := `{"a": 1, "b": 2}`
		ours := `{"a": 10, "b": 2}`
		theirs := `{"a": 20, "b": 2}`
		if got, ok := TryAutoMerge("cfg.json", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback, got: %s", string(got))
		}
	})

	t.Run("delete vs modify same key conflicts", func(t *testing.T) {
		base := `{"a": 1, "b": 2}`
		ours := `{"b": 2}`
		theirs := `{"a": 99, "b": 2}`
		if got, ok := TryAutoMerge("cfg.json", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on delete vs modify, got: %s", string(got))
		}
	})

	t.Run("duplicate keys in input fail safe", func(t *testing.T) {
		base := `{"a": 1}`
		ours := `{"a": 1, "b": 2, "b": 3}`
		theirs := `{"a": 1, "c": 4}`
		if got, ok := TryAutoMerge("dup.json", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on duplicate JSON key, got: %s", string(got))
		}
	})

	t.Run("invalid JSON fails safe", func(t *testing.T) {
		if _, ok := TryAutoMerge("bad.json", []byte(`{"a":1}`), []byte(`{"a":`), []byte(`{"a":1,"b":2}`)); ok {
			t.Fatal("expected fail-safe on invalid JSON")
		}
	})
}

func TestTryAutoMergeYAMLConcurrentKeysAndNestedMappings(t *testing.T) {
	base := `version: 1
checks:
  unit:
    run: go test ./...
`
	ours := `version: 1
checks:
  unit:
    run: go test ./...
  lint:
    run: go vet ./...
`
	theirs := `version: 1
checks:
  unit:
    run: go test ./...
  build:
    run: go build ./cmd/...
`
	if _, clean := diffutil.Merge3([]byte(base), []byte(ours), []byte(theirs), "ours", "theirs"); clean {
		t.Fatal("expected line merge conflict for concurrent EOF YAML mapping entries")
	}

	got, ok := TryAutoMerge("/acme/.gitslice/checks.yaml", []byte(base), []byte(ours), []byte(theirs))
	if !ok {
		t.Fatal("expected YAML key-level merge to succeed")
	}
	var parsed struct {
		Version int `yaml:"version"`
		Checks  map[string]struct {
			Run string `yaml:"run"`
		} `yaml:"checks"`
	}
	if err := yaml.Unmarshal(got, &parsed); err != nil {
		t.Fatalf("merged YAML invalid: %v\n%s", err, string(got))
	}
	if parsed.Version != 1 || len(parsed.Checks) != 3 {
		t.Fatalf("unexpected merged YAML: %+v\nraw:\n%s", parsed, string(got))
	}
	if parsed.Checks["lint"].Run != "go vet ./..." || parsed.Checks["build"].Run != "go build ./cmd/..." {
		t.Fatalf("unexpected merged checks: %+v", parsed.Checks)
	}
}

func TestTryAutoMergeYAMLFailSafeCases(t *testing.T) {
	t.Run("same key modified differently conflicts", func(t *testing.T) {
		base := "timeout: 10s\nretries: 1\n"
		ours := "timeout: 20s\nretries: 1\n"
		theirs := "timeout: 30s\nretries: 1\n"
		if got, ok := TryAutoMerge("cfg.yml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback, got:\n%s", string(got))
		}
	})

	t.Run("invalid YAML falls back safely", func(t *testing.T) {
		base := "a: 1\n"
		ours := "a: [unterminated\n"
		theirs := "a: 1\nb: 2\n"
		if got, ok := TryAutoMerge("bad.yaml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on invalid YAML, got:\n%s", string(got))
		}
	})

	t.Run("anchors and aliases fail safe", func(t *testing.T) {
		base := "defaults: &def\n  retries: 1\nsvc:\n  <<: *def\n"
		ours := "defaults: &def\n  retries: 1\nsvc:\n  <<: *def\n  a: 1\n"
		theirs := "defaults: &def\n  retries: 1\nsvc:\n  <<: *def\n  b: 2\n"
		if got, ok := TryAutoMerge("anchors.yaml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on YAML anchors/aliases, got:\n%s", string(got))
		}
	})

	t.Run("multi-document YAML fails safe", func(t *testing.T) {
		base := "---\na: 1\n---\nb: 2\n"
		ours := "---\na: 1\nc: 3\n---\nb: 2\n"
		theirs := "---\na: 1\nd: 4\n---\nb: 2\n"
		if got, ok := TryAutoMerge("multi.yaml", []byte(base), []byte(ours), []byte(theirs)); ok {
			t.Fatalf("expected conflict fallback on multi-doc YAML, got:\n%s", string(got))
		}
	})

	t.Run("unsupported extension returns false", func(t *testing.T) {
		if got, ok := TryAutoMerge("notes.txt", []byte("a\n"), []byte("b\n"), []byte("c\n")); ok || got != nil {
			t.Fatalf("expected unsupported extension to return false, got %v %q", ok, string(got))
		}
	})

	t.Run("json number precision preserved", func(t *testing.T) {
		base := "{\n  \"id\": 9007199254740993,\n  \"a\": 1\n}\n"
		ours := "{\n  \"id\": 9007199254740993,\n  \"a\": 1,\n  \"ours\": true\n}\n"
		theirs := "{\n  \"id\": 9007199254740993,\n  \"a\": 1,\n  \"theirs\": true\n}\n"
		got, ok := TryAutoMerge("big.json", []byte(base), []byte(ours), []byte(theirs))
		if !ok {
			t.Fatal("expected clean merge")
		}
		if !strings.Contains(string(got), "9007199254740993") {
			t.Fatalf("lost 64-bit integer precision:\n%s", string(got))
		}
	})
}
