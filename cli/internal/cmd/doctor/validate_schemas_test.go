package doctor

import (
	"os"
	"path/filepath"
	"testing"

	"gitslice.io/gitslice/cli/clibase"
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

	mustWrite(".gitslice/config.yaml", `version: 1
schemas:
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

func TestValidateWorkspaceFileSchemasUnifiedConfig(t *testing.T) {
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

	mustWrite(".gitslice/config.yaml", `version: 1
owners:
  rules:
    - paths: ["**"]
      owners: ["alice"]
schemas:
  rules:
    - paths: ["specs/**/*.md"]
      frontmatter_schema: .gitslice/schemas/spec.schema.json
checks:
  unit:
    script: run.sh
`)
	mustWrite(".gitslice/run.sh", "#!/bin/sh\necho ok\n")
	mustWrite(".gitslice/automations/lint.yaml", `version: 1
on: [changeset.created]
action:
  bash:
    script: missing.sh
`)
	mustWrite(".gitslice/schemas/spec.schema.json", `{
  "type": "object",
  "required": ["title"],
  "properties": {
    "title": {"type": "string", "minLength": 2}
  }
}`)
	mustWrite("specs/bad.md", "---\ntitle: X\n---\n")

	res, err := ValidateWorkspaceFileSchemas(dir)
	if err != nil {
		t.Fatalf("ValidateWorkspaceFileSchemas: %v", err)
	}
	if len(res) != 1 || res[0].Path != ".gitslice/config.yaml" || res[0].Kind != "config" || res[0].Valid {
		t.Fatalf("unexpected unified schema results: %+v", res)
	}

	// EvaluateConfigValidation merges file schema issues onto .gitslice/config.yaml
	// without duplicating the file entry, and checks scripts relative to .gitslice/
	// for both unified config.yaml and split .gitslice/automations/*.yaml.
	app := &stubApp{cwd: dir, home: t.TempDir(), version: "v1.0.0"}
	out, err := EvaluateConfigValidation(app, Deps{}, t.Context(), clibase.Options{}, ConfigValidateParams{
		Target: "local",
	})
	if err != nil {
		t.Fatalf("EvaluateConfigValidation: %v", err)
	}
	if out.Valid {
		t.Fatalf("expected invalid validation output, got valid: %+v", out)
	}
	if len(out.Files) != 2 {
		t.Fatalf("files = %+v, want 2 (config.yaml + automations/lint.yaml)", out.Files)
	}
	var sawSchemaViolation, sawMissingSplitScript bool
	for _, iss := range out.Issues {
		if iss.Code == "file_schema_violation" && iss.Path == "specs/bad.md" {
			sawSchemaViolation = true
		}
		if iss.Code == "missing_script" && iss.Path == ".gitslice/automations/lint.yaml" {
			sawMissingSplitScript = true
		}
	}
	if !sawSchemaViolation || !sawMissingSplitScript {
		t.Fatalf("expected schema violation and missing split script, got issues: %+v", out.Issues)
	}
}
