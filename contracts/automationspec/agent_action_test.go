package automationspec

import (
	"strings"
	"testing"
	"time"
)

func TestParseAgentActionYAMLAndRenderTemplate(t *testing.T) {
	raw := `
version: 1
automations:
  auto-fix:
    on: [issue.labeled, manual]
    filter:
      labels: [auto-fix]
    concurrency_group: "issue-{{event.issue.number}}"
    timeout: 30m
    action:
      agent:
        runs_on: [local-dev, "@acme/agents"]
        harness: claude
        model: claude-sonnet-4-6
        slice: acme/app
        role: contributor
        write_paths: ["src/**", "tests/**"]
        max_changesets: 2
        max_turns: 50
        prompt: |
          Fix issue #{{event.issue.number}}: {{event.issue.title}}
          Details: {{event.issue.body}}
`
	f, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse(agent): %v", err)
	}
	a := f.Automations["auto-fix"]
	if a.Action.Kind != ActionAgent || a.Action.Agent == nil {
		t.Fatalf("Action = %+v, want ActionAgent", a.Action)
	}
	ag := a.Action.Agent
	if ag.Harness != "claude" || ag.Role != "contributor" || ag.MaxChangesets != 2 || ag.MaxTurns != 50 {
		t.Fatalf("AgentAction = %+v", ag)
	}
	if a.Timeout != 30*time.Minute {
		t.Fatalf("Timeout = %s, want 30m", a.Timeout)
	}
	if ag.RunsOnKey() != "local-dev,@acme/agents" {
		t.Fatalf("RunsOnKey = %q", ag.RunsOnKey())
	}

	rendered := RenderTemplate(ag.Prompt, map[string]any{
		"issue": map[string]any{
			"number": float64(19),
			"title":  "Fix race in worker",
			"body":   "Observed under -race",
		},
	})
	if !strings.Contains(rendered, "Fix issue #19: Fix race in worker") || !strings.Contains(rendered, "Observed under -race") {
		t.Fatalf("rendered prompt = %q", rendered)
	}

	// Reject admin role for ephemeral agent tokens.
	badAdmin := `
version: 1
automations:
  bad:
    on: [manual]
    action:
      agent:
        runs_on: [dev]
        role: admin
        prompt: hi
`
	if _, err := Parse([]byte(badAdmin)); err == nil {
		t.Fatal("expected error for action.agent.role=admin")
	}

	// Reject missing runs_on.
	badNoRunner := `
version: 1
automations:
  bad:
    on: [manual]
    action:
      agent:
        prompt: hi
`
	if _, err := Parse([]byte(badNoRunner)); err == nil {
		t.Fatal("expected error for missing action.agent.runs_on")
	}
}
