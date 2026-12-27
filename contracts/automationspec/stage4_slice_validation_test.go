package automationspec

import (
	"strings"
	"testing"
)

func TestStage4SliceBindingValidationRules(t *testing.T) {
	t.Run("rejects slice on checks section", func(t *testing.T) {
		raw := []byte(`version: 1
checks:
  unit:
    slice: acme/checkout
    run: go test ./...
`)
		_, problems, present, err := ParseConfigPartial(raw)
		if err != nil {
			t.Fatalf("unexpected top-level error: %v", err)
		}
		if !present {
			t.Fatal("expected config sections present")
		}
		if len(problems) == 0 || !strings.Contains(problems[0].Message, "checks:") || !strings.Contains(problems[0].Message, "deferred") {
			t.Fatalf("expected actionable deferred error for checks: with slice:, got %+v", problems)
		}
	})

	t.Run("rejects slice on required: true automation", func(t *testing.T) {
		raw := []byte(`version: 1
automations:
  gate:
    slice: acme/checkout
    on: [changeset.created, changeset.updated]
    required: true
    action:
      bash:
        run: echo ok
`)
		_, err := Parse(raw)
		if err == nil || !strings.Contains(err.Error(), "required: true") {
			t.Fatalf("expected required: true rejection with slice:, got %v", err)
		}
	})

	t.Run("rejects slice inheriting defaults.required: true", func(t *testing.T) {
		raw := []byte(`version: 1
defaults:
  required: true
automations:
  gate:
    slice: acme/checkout
    on: [changeset.created]
    action:
      bash:
        run: echo ok
`)
		_, err := Parse(raw)
		if err == nil || !strings.Contains(err.Error(), "required: true") {
			t.Fatalf("expected inherited defaults.required rejection with slice:, got %v", err)
		}
	})

	t.Run("allows non-required slice-bound workflow", func(t *testing.T) {
		raw := []byte(`version: 1
slice: acme/checkout
on: [push, manual]
action:
  bash:
    run: ./scripts/deploy.sh
    working_dir: services/checkout
`)
		f, err := ParseWorkflow("deploy", raw)
		if err != nil {
			t.Fatalf("ParseWorkflow valid slice workflow failed: %v", err)
		}
		if got := f.Automations["deploy"].Slice; got != "acme/checkout" {
			t.Fatalf("slice = %q, want acme/checkout", got)
		}
	})

	t.Run("rejects conflicting slice and action.agent.slice", func(t *testing.T) {
		raw := []byte(`version: 1
slice: acme/checkout
on: [manual]
action:
  agent:
    runs_on: [agent-runner]
    slice: acme/other
    prompt: "fix bugs"
`)
		_, err := ParseWorkflow("triage", raw)
		if err == nil || !strings.Contains(err.Error(), "conflicts with action.agent.slice") {
			t.Fatalf("expected conflict error, got %v", err)
		}
	})

	t.Run("accepts matching slice and action.agent.slice", func(t *testing.T) {
		raw := []byte(`version: 1
slice: acme/checkout
on: [manual]
action:
  agent:
    runs_on: [agent-runner]
    slice: acme/checkout
    prompt: "fix bugs"
`)
		if _, err := ParseWorkflow("triage", raw); err != nil {
			t.Fatalf("expected matching slices to parse, got %v", err)
		}
	})

	t.Run("rejects checkout: account with slice", func(t *testing.T) {
		raw := []byte(`version: 1
slice: acme/checkout
on: [push]
action:
  bash:
    checkout: account
    run: echo hi
`)
		_, err := ParseWorkflow("deploy", raw)
		if err == nil || !strings.Contains(err.Error(), "checkout: account") {
			t.Fatalf("expected checkout: account rejection, got %v", err)
		}
	})

	t.Run("rejects inherited defaults.checkout: account with slice", func(t *testing.T) {
		raw := []byte(`version: 1
defaults:
  checkout: account
automations:
  deploy:
    slice: acme/checkout
    on: [push]
    action:
      bash:
        run: echo hi
`)
		_, err := Parse(raw)
		if err == nil || !strings.Contains(err.Error(), "checkout: account") {
			t.Fatalf("expected inherited checkout: account rejection, got %v", err)
		}
	})

	t.Run("rejects checkout: account in pipeline step with top-level slice", func(t *testing.T) {
		raw := []byte(`version: 1
slice: acme/checkout
on: [push]
action:
  steps:
    - id: build
      bash:
        checkout: account
        run: echo hi
`)
		_, err := ParseWorkflow("pipe", raw)
		if err == nil || !strings.Contains(err.Error(), "checkout: account") {
			t.Fatalf("expected step checkout: account rejection, got %v", err)
		}
	})

	t.Run("rejects cross-account include with slice", func(t *testing.T) {
		raw := []byte(`version: 1
slice: acme/checkout
on: [push]
action:
  bash:
    include: [/otherorg/secrets]
    run: echo hi
`)
		_, err := ParseWorkflow("deploy", raw)
		if err == nil || !strings.Contains(err.Error(), "outside target slice") {
			t.Fatalf("expected cross-account include rejection, got %v", err)
		}
	})
}
