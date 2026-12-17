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
        runs_on: [local-dev, prod-agents]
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
	if ag.RunsOnKey() != "local-dev,prod-agents" {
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

func TestParseAgentActionSandboxFields(t *testing.T) {
	t.Run("valid image allowed_hosts and warm_cache false", func(t *testing.T) {
		raw := `
version: 1
automations:
  sandboxed:
    on: [manual]
    action:
      agent:
        runs_on: [dev]
        prompt: run checks
        image: "  ghcr.io/acme/agent-sandbox:v1.2  "
        allowed_hosts:
          - "  Registry.NPMJS.org  "
          - "*.GitHub.com"
          - "registry.npmjs.org"
          - "*.github.com"
          - "pypi.org"
        warm_cache: false
`
		f, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		ag := f.Automations["sandboxed"].Action.Agent
		if ag.Image != "ghcr.io/acme/agent-sandbox:v1.2" {
			t.Fatalf("Image = %q, want ghcr.io/acme/agent-sandbox:v1.2", ag.Image)
		}
		wantHosts := []string{"registry.npmjs.org", "*.github.com", "pypi.org"}
		if len(ag.AllowedHosts) != len(wantHosts) {
			t.Fatalf("AllowedHosts = %v, want %v", ag.AllowedHosts, wantHosts)
		}
		for i, want := range wantHosts {
			if ag.AllowedHosts[i] != want {
				t.Fatalf("AllowedHosts[%d] = %q, want %q", i, ag.AllowedHosts[i], want)
			}
		}
		if ag.WarmCache == nil || *ag.WarmCache {
			t.Fatalf("WarmCache = %v, want *false", ag.WarmCache)
		}
	})

	t.Run("warm_cache omitted is nil and warm_cache true is non-nil", func(t *testing.T) {
		raw := `
version: 1
automations:
  default-cache:
    on: [manual]
    action:
      agent:
        runs_on: [dev]
        prompt: hi
  explicit-true:
    on: [manual]
    action:
      agent:
        runs_on: [dev]
        prompt: hi
        warm_cache: true
`
		f, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if f.Automations["default-cache"].Action.Agent.WarmCache != nil {
			t.Fatalf("default WarmCache = %v, want nil", f.Automations["default-cache"].Action.Agent.WarmCache)
		}
		wc := f.Automations["explicit-true"].Action.Agent.WarmCache
		if wc == nil || !*wc {
			t.Fatalf("explicit WarmCache = %v, want *true", wc)
		}
	})

	t.Run("allowed_hosts max 32 boundary", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("version: 1\nautomations:\n  ok:\n    on: [manual]\n    action:\n      agent:\n        runs_on: [dev]\n        prompt: hi\n        allowed_hosts:\n")
		for i := 0; i < MaxAgentAllowedHosts; i++ {
			b.WriteString("          - h")
			b.WriteString(strings.Repeat("a", 1))
			b.WriteByte(byte('0' + i/10))
			b.WriteByte(byte('0' + i%10))
			b.WriteString(".example.com\n")
		}
		f, err := Parse([]byte(b.String()))
		if err != nil {
			t.Fatalf("Parse(32 allowed_hosts): %v", err)
		}
		if len(f.Automations["ok"].Action.Agent.AllowedHosts) != MaxAgentAllowedHosts {
			t.Fatalf("len(AllowedHosts) = %d, want %d", len(f.Automations["ok"].Action.Agent.AllowedHosts), MaxAgentAllowedHosts)
		}

		b.WriteString("          - extra.example.com\n")
		if _, err := Parse([]byte(b.String())); err == nil {
			t.Fatal("expected error for 33 allowed_hosts entries")
		}
	})

	t.Run("invalid image refs", func(t *testing.T) {
		badImages := []string{
			"--privileged",
			"node:22 evil",
			"node:22\\n",
			"node:22\\x00",
			"ghcr.io/acme/../evil:latest",
			"ghcr.io/acme/img:bad tag",
		}
		for _, img := range badImages {
			raw := "version: 1\nautomations:\n  bad:\n    on: [manual]\n    action:\n      agent:\n        runs_on: [dev]\n        prompt: hi\n        image: \"" + img + "\"\n"
			if _, err := Parse([]byte(raw)); err == nil {
				t.Errorf("expected error for invalid image %q", img)
			}
		}
	})

	t.Run("invalid allowed_hosts", func(t *testing.T) {
		badHosts := []string{
			`""`,
			`"   "`,
			`"https://registry.npmjs.org"`,
			`"http://example.com"`,
			`"registry.npmjs.org/pkg"`,
			`"registry.npmjs.org:443"`,
			`"registry .npmjs.org"`,
			`"registry.npmjs.org\n"`,
			`"registry.npmjs.org\t"`,
			`"registry.npmjs.org\x00"`,
			`"*"`,
			`"*."`,
			`"*.com"`,
			`"*.*"`,
			`"*.*.github.com"`,
			`"foo.*.github.com"`,
			`"*github.com"`,
			`"foo*.github.com"`,
			`"*..github.com"`,
			`".github.com"`,
			`"github.com."`,
			`"foo..bar.com"`,
			`"-bad.example.com"`,
			`"bad-.example.com"`,
			`"bad_host.example.com"`,
		}
		for _, h := range badHosts {
			raw := "version: 1\nautomations:\n  bad:\n    on: [manual]\n    action:\n      agent:\n        runs_on: [dev]\n        prompt: hi\n        allowed_hosts: [" + h + "]\n"
			if _, err := Parse([]byte(raw)); err == nil {
				t.Errorf("expected error for invalid allowed_hosts entry %s", h)
			}
		}
	})

	t.Run("enabled flag and default writer role", func(t *testing.T) {
		raw := `
version: 1
automations:
  active-agent:
    on: [manual]
    action:
      agent:
        runs_on: [dev]
        prompt: fix
  paused-agent:
    enabled: false
    on: [schedule]
    schedule:
      cron: "0 * * * *"
    action:
      agent:
        runs_on: [dev]
        prompt: audit
`
		f, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		active := f.Automations["active-agent"]
		if !active.IsEnabled() {
			t.Fatalf("active-agent.IsEnabled() = false, want true")
		}
		if active.Action.Agent.Role != "writer" {
			t.Fatalf("default agent role = %q, want writer", active.Action.Agent.Role)
		}
		paused := f.Automations["paused-agent"]
		if paused.IsEnabled() {
			t.Fatalf("paused-agent.IsEnabled() = true, want false")
		}
	})
}

func TestParseUsesRefDepotSyntax(t *testing.T) {
	depotRef, err := ParseUsesRef("//acme/templates/deploy@v1.2.0")
	if err != nil {
		t.Fatalf("ParseUsesRef(//...): %v", err)
	}
	legacyRef, err := ParseUsesRef("/acme/templates/deploy@v1.2.0")
	if err != nil {
		t.Fatalf("ParseUsesRef(/...): %v", err)
	}
	if depotRef.Account != "acme" || depotRef.Folder != "/acme/templates" || depotRef.Name != "deploy" || depotRef.ID != "templates/deploy" || depotRef.Pin != "v1.2.0" || depotRef.PinKind != "tag" {
		t.Fatalf("depotRef = %+v", depotRef)
	}
	if depotRef.Account != legacyRef.Account || depotRef.Folder != legacyRef.Folder || depotRef.Name != legacyRef.Name || depotRef.ID != legacyRef.ID || depotRef.Pin != legacyRef.Pin {
		t.Fatalf("depotRef != legacyRef: %+v vs %+v", depotRef, legacyRef)
	}

	if _, err := ParseUsesRef("acme/templates/deploy"); err == nil || !strings.Contains(err.Error(), "//<account>/...") {
		t.Fatalf("ParseUsesRef(relative) err = %v, want //<account>/... hint", err)
	}
}

func TestParseAgentActionDepotWritePathsAndSlice(t *testing.T) {
	raw := `
version: 1
automations:
  depot-agent:
    on: [manual]
    action:
      agent:
        runs_on: [dev]
        slice: acme:app
        write_paths:
          - "//acme/app/src/**"
          - "/acme/app/src/**"
          - "//acme/app/tests/**"
          - "docs/**"
        prompt: fix tests
`
	f, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	ag := f.Automations["depot-agent"].Action.Agent
	if ag.Slice != "acme/app" {
		t.Fatalf("Slice = %q, want acme/app", ag.Slice)
	}
	wantWritePaths := []string{"/acme/app/src/**", "/acme/app/tests/**", "docs/**"}
	if len(ag.WritePaths) != len(wantWritePaths) {
		t.Fatalf("WritePaths = %v, want %v", ag.WritePaths, wantWritePaths)
	}
	for i, want := range wantWritePaths {
		if ag.WritePaths[i] != want {
			t.Fatalf("WritePaths[%d] = %q, want %q", i, ag.WritePaths[i], want)
		}
	}

	for _, bad := range []string{`"//"`, `"/"`, `"//acme/../other/**"`} {
		badYAML := "version: 1\nautomations:\n  bad:\n    on: [manual]\n    action:\n      agent:\n        runs_on: [dev]\n        write_paths: [" + bad + "]\n        prompt: hi\n"
		if _, err := Parse([]byte(badYAML)); err == nil {
			t.Errorf("expected error for invalid write_paths %s", bad)
		}
	}
}
