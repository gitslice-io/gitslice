package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateWorkspaceFileSchemas(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(rel, content string) {
		t.Helper()
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}

	mustWrite(".gitslice/schemas.yaml", `version: 1
rules:
  - paths: ["specs/**/*.md"]
    frontmatter_schema: .gitslice/schemas/spec.schema.json
`)
	mustWrite(".gitslice/schemas/spec.schema.json", `{
  "type": "object",
  "required": ["title", "status"],
  "properties": {
    "title": {"type": "string", "minLength": 2},
    "status": {"type": "string", "enum": ["draft", "approved"]}
  }
}`)
	mustWrite("specs/good.md", "---\ntitle: Auth\nstatus: approved\n---\n# Body\n")
	mustWrite("specs/bad.md", "---\ntitle: X\nstatus: nope\n---\n# Body\n")

	res, err := ValidateWorkspaceFileSchemas(dir)
	if err != nil {
		t.Fatalf("ValidateWorkspaceFileSchemas: %v", err)
	}
	if len(res) != 1 {
		t.Fatalf("results = %d, want 1", len(res))
	}
	if res[0].Valid {
		t.Fatalf("expected invalid result due to specs/bad.md, got valid")
	}
	if len(res[0].Issues) != 2 {
		t.Fatalf("issues = %+v, want 2", res[0].Issues)
	}
}
