package configvalidate

import (
	"strings"
	"testing"

	configv1 "gitslice.io/gitslice/proto/config/v1"
)

func TestValidateWorkflowFileAndConfigV1SyncedFields(t *testing.T) {
	wfYAML := []byte(`version: 1
display_name: "Nightly Agent Audit"
description: "Audit repository configs nightly"
slice: acme/core
enabled: true
local_ci: off
on: [schedule, manual]
schedule:
  cron: "0 3 * * *"
  timezone: UTC
filter:
  slices: ["acme/core"]
  actor_roles: ["admin"]
action:
  agent:
    runs_on: [agent-box]
    harness: claude
    model: claude-sonnet-4-6
    role: writer
    write_paths: ["docs/**"]
    prompt: "Review docs consistency"
`)
	res := ValidateFile("/acme/ops/.gitslice/workflows/nightly-audit.yaml", configv1.ConfigKind_CONFIG_KIND_UNSPECIFIED, wfYAML, Options{IncludeParsed: true})
	if !res.GetValid() || len(res.GetIssues()) != 0 {
		t.Fatalf("ValidateFile(workflow) invalid: %+v", res.GetIssues())
	}
	if res.GetKind() != configv1.ConfigKind_CONFIG_KIND_AUTOMATIONS {
		t.Fatalf("kind = %v, want CONFIG_KIND_AUTOMATIONS", res.GetKind())
	}
	parsed := res.GetAutomations()
	if parsed == nil {
		t.Fatal("expected parsed AutomationsFile")
	}
	auto := parsed.GetAutomations()["nightly-audit"]
	if auto == nil {
		t.Fatalf("missing nightly-audit entry: %+v", parsed.GetAutomations())
	}
	if auto.GetDisplayName() != "Nightly Agent Audit" || auto.GetSlice() != "acme/core" || auto.GetLocalCi() != "off" {
		t.Fatalf("unexpected synced metadata: display=%q slice=%q local_ci=%q", auto.GetDisplayName(), auto.GetSlice(), auto.GetLocalCi())
	}
	if auto.Enabled == nil || !auto.GetEnabled() {
		t.Fatalf("expected enabled=true pointer, got %v", auto.Enabled)
	}
	if auto.GetSchedule().GetCron() != "0 3 * * *" || auto.GetSchedule().GetTimezone() != "UTC" {
		t.Fatalf("unexpected schedule proto: %+v", auto.GetSchedule())
	}
	if len(auto.GetFilter().GetSlices()) != 1 || auto.GetFilter().GetSlices()[0] != "acme/core" {
		t.Fatalf("unexpected filter proto: %+v", auto.GetFilter())
	}
	if auto.GetAction().GetAgent() == nil || auto.GetAction().GetAgent().GetHarness() != "claude" {
		t.Fatalf("unexpected agent action proto: %+v", auto.GetAction())
	}
}

func TestValidateFilesDetectsCrossFileDuplicateWorkflowID(t *testing.T) {
	resp := ValidateFiles([]*configv1.ConfigFileInput{
		{
			Path: "/acme/ops/.gitslice/config.yaml",
			Content: []byte(`version: 1
automations:
  deploy:
    on: [manual]
    action:
      bash:
        run: echo from-config
`),
		},
		{
			Path: "/acme/ops/.gitslice/workflows/deploy.yaml",
			Content: []byte(`version: 1
on: [manual]
action:
  bash:
    run: echo from-workflow
`),
		},
	}, Options{})
	if resp.GetValid() || resp.GetErrorCount() == 0 {
		t.Fatalf("expected cross-file duplicate validation error, got %+v", resp)
	}
	foundDup := false
	for _, iss := range resp.GetIssues() {
		if iss.GetEntry() == "deploy" && strings.Contains(iss.GetMessage(), "duplicate definition") {
			foundDup = true
		}
	}
	if !foundDup {
		t.Fatalf("expected duplicate definition issue for 'deploy', got %+v", resp.GetIssues())
	}
}
