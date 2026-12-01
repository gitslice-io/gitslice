package automations

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestParseAutomationRequiredValidation(t *testing.T) {
	t.Run("valid worker automation with checks and changeset event", func(t *testing.T) {
		f, err := Parse([]byte(`
version: 1
automations:
  gh-ci:
    on: [changeset.mirrored]
    checks: [github-ci]
    required: true
    action:
      worker: ci.js
`))
		if err != nil {
			t.Fatalf("Parse() unexpected error: %v", err)
		}
		if !f.Automations["gh-ci"].Required {
			t.Fatal("Required = false, want true")
		}
	})

	t.Run("rejects required without checks", func(t *testing.T) {
		_, err := Parse([]byte(`
version: 1
automations:
  notify:
    on: [changeset.created]
    required: true
    action:
      worker: notify.js
`))
		if err == nil || !strings.Contains(err.Error(), "requires checks") {
			t.Fatalf("Parse() error = %v, want error mentioning requires checks", err)
		}
	})

	t.Run("rejects required on action.check", func(t *testing.T) {
		_, err := Parse([]byte(`
version: 1
automations:
  ci:
    on: [changeset.created]
    required: true
    action:
      check: [unit]
`))
		if err == nil || !strings.Contains(err.Error(), "checks.yaml") {
			t.Fatalf("Parse() error = %v, want error directing to checks.yaml", err)
		}
	})

	t.Run("rejects required on push-only automation", func(t *testing.T) {
		_, err := Parse([]byte(`
version: 1
automations:
  post-merge:
    on: [push]
    checks: [deploy]
    required: true
    action:
      worker: deploy.js
`))
		if err == nil || !strings.Contains(err.Error(), "changeset event") {
			t.Fatalf("Parse() error = %v, want error mentioning changeset event", err)
		}
	})
}

func TestRequiredForChanges(t *testing.T) {
	tree := mapTree{
		"/acme/.gitslice/automations.yaml": `
version: 1
automations:
  root-lint:
    on: [changeset.created, changeset.updated]
    checks: [root-lint]
    required: true
    action:
      worker: lint.js
  optional-smoke:
    on: [changeset.mirrored]
    checks: [smoke]
    action:
      worker: smoke.js
`,
		"/acme/payment/.gitslice/automations.yaml": `
version: 1
automations:
  github-ci:
    on: [changeset.mirrored]
    paths: ["src/**"]
    checks: [github-ci]
    required: true
    action:
      worker: gh.js
`,
	}

	ctx := context.Background()

	// Matching Go file under /acme/payment/src/ requires both root-lint and payment/github-ci,
	// but NOT optional-smoke.
	got, err := RequiredForChanges(ctx, tree, "root", "acme", DefaultRef, []Change{
		{Path: "/acme/payment/src/pay.go", Kind: ChangeModified},
	})
	if err != nil {
		t.Fatalf("RequiredForChanges(src): %v", err)
	}
	want := []string{"payment/github-ci", "root-lint"}
	if !slices.Equal(got, want) {
		t.Fatalf("RequiredForChanges(src) = %v, want %v", got, want)
	}

	// Docs file outside src/** skips payment/github-ci, keeping only root-lint.
	got, err = RequiredForChanges(ctx, tree, "root", "acme", DefaultRef, []Change{
		{Path: "/acme/payment/README.md", Kind: ChangeModified},
	})
	if err != nil {
		t.Fatalf("RequiredForChanges(docs): %v", err)
	}
	want = []string{"root-lint"}
	if !slices.Equal(got, want) {
		t.Fatalf("RequiredForChanges(docs) = %v, want %v", got, want)
	}
}
