package fileschema

import (
	"strings"
	"testing"
)

func TestParseConfigAndMatchingRules(t *testing.T) {
	raw := []byte(`
version: 1
rules:
  - paths: ["specs/**/*.md"]
    frontmatter_schema: .gitslice/schemas/spec.schema.json
  - paths: ["customers/*.yaml"]
    schema: .gitslice/schemas/customer.schema.json
`)
	cfg, err := ParseConfig(raw)
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	if len(cfg.Rules) != 2 {
		t.Fatalf("rules = %d, want 2", len(cfg.Rules))
	}
	if m := cfg.MatchingRules("specs/auth/login.md"); len(m) != 1 || m[0].FrontmatterSchema != ".gitslice/schemas/spec.schema.json" {
		t.Fatalf("MatchingRules(specs/auth/login.md) = %+v", m)
	}
	if m := cfg.MatchingRules("customers/acme.yaml"); len(m) != 1 || m[0].Schema != ".gitslice/schemas/customer.schema.json" {
		t.Fatalf("MatchingRules(customers/acme.yaml) = %+v", m)
	}
	if m := cfg.MatchingRules("README.md"); len(m) != 0 {
		t.Fatalf("MatchingRules(README.md) = %+v, want empty", m)
	}
}

func TestValidateFrontmatterAndYAMLAndJSON(t *testing.T) {
	specSchema := []byte(`{
		"type": "object",
		"required": ["title", "status", "owner"],
		"additionalProperties": false,
		"properties": {
			"title": {"type": "string", "minLength": 3},
			"status": {"type": "string", "enum": ["draft", "approved", "blocked"]},
			"owner": {"type": "string", "pattern": "^[a-z0-9-]+$"},
			"priority": {"type": "integer", "minimum": 1, "maximum": 5}
		}
	}`)
	fmRule := Rule{Paths: []string{"specs/**/*.md"}, FrontmatterSchema: ".gitslice/schemas/spec.schema.json"}

	goodMD := []byte("---\ntitle: Billing Spec\nstatus: approved\nowner: growth-agent\npriority: 2\n---\n# Body\n")
	if v := ValidateFile(fmRule, specSchema, "specs/billing.md", goodMD); len(v) != 0 {
		t.Fatalf("goodMD violations = %+v, want none", v)
	}

	missingFM := []byte("# No frontmatter here\n")
	if v := ValidateFile(fmRule, specSchema, "specs/missing.md", missingFM); len(v) != 1 || !strings.Contains(v[0].Message, "frontmatter") {
		t.Fatalf("missingFM violations = %+v", v)
	}

	badMD := []byte("---\ntitle: Hi\nstatus: invalid\nowner: BAD OWNER\npriority: 9\nextra: true\n---\n")
	if v := ValidateFile(fmRule, specSchema, "specs/bad.md", badMD); len(v) < 5 {
		t.Fatalf("badMD violations = %+v, want >= 5", v)
	}

	customerSchema := []byte(`{
		"type": "object",
		"required": ["id", "plan", "seats"],
		"properties": {
			"id": {"type": "string"},
			"plan": {"type": "string", "enum": ["free", "pro", "enterprise"]},
			"seats": {"type": "integer", "minimum": 1},
			"tags": {"type": "array", "items": {"type": "string"}}
		}
	}`)
	yamlRule := Rule{Paths: []string{"customers/*.yaml"}, Schema: ".gitslice/schemas/customer.schema.json"}
	goodYAML := []byte("id: acme\nplan: enterprise\nseats: 50\ntags:\n  - vip\n")
	if v := ValidateFile(yamlRule, customerSchema, "customers/acme.yaml", goodYAML); len(v) != 0 {
		t.Fatalf("goodYAML violations = %+v", v)
	}
	badJSON := []byte(`{"id":"acme","plan":"unknown","seats":0,"tags":[123]}`)
	if v := ValidateFile(yamlRule, customerSchema, "customers/acme.json", badJSON); len(v) < 3 {
		t.Fatalf("badJSON violations = %+v, want >= 3", v)
	}
}
