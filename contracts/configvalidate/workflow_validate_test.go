package configvalidate

import (
	"strings"
	"testing"

	configv2 "gitslice.io/gitslice/proto/config/v2"
)

func TestValidateWorkflowFileAndConfigV2SyncedFields(t *testing.T) {
	wfYAML := []byte(`version: 2
name: "Nightly Agent Audit"
description: "Audit repository configs nightly"
slice: acme/core
enabled: true
on:
  schedule:
    cron: "0 3 * * *"
    timezone: UTC
    missed_policy: skip
  manual:
    roles: [admin]
    require_human: true
filter:
  slices: ["acme/core"]
  actor_roles: ["admin"]
runs_on:
  self_hosted: [agent-box]
egress: http-gate
network: [api.anthropic.com]
agent:
  sandbox: container
  image: ghcr.io/acme/dev-agent:v1
  harness: claude
  model: claude-sonnet-4-6
  role: writer
  write_paths: ["docs/**"]
  prompt: "Review docs consistency"
`)
	res := ValidateFile("/acme/ops/.gitslice/workflows/nightly-audit.yaml", configv2.ConfigKind_CONFIG_KIND_UNSPECIFIED, wfYAML, Options{IncludeParsed: true})
	if !res.GetValid() || len(res.GetIssues()) != 0 {
		t.Fatalf("ValidateFile(workflow) invalid: %+v", res.GetIssues())
	}
	if res.GetKind() != configv2.ConfigKind_CONFIG_KIND_WORKFLOW {
		t.Fatalf("kind = %v, want CONFIG_KIND_WORKFLOW", res.GetKind())
	}
	wf := res.GetWorkflow()
	if wf == nil {
		t.Fatal("expected parsed WorkflowFile")
	}
	if wf.GetName() != "Nightly Agent Audit" || wf.GetSlice() != "acme/core" || !wf.GetEnabled() {
		t.Fatalf("unexpected synced metadata: name=%q slice=%q enabled=%v", wf.GetName(), wf.GetSlice(), wf.GetEnabled())
	}
	if wf.GetOn().GetSchedule().GetCron() != "0 3 * * *" || wf.GetOn().GetSchedule().GetTimezone() != "UTC" {
		t.Fatalf("unexpected schedule proto: %+v", wf.GetOn().GetSchedule())
	}
	if wf.GetOn().GetManual() == nil || !wf.GetOn().GetManual().GetRequireHuman() {
		t.Fatalf("unexpected manual trigger proto: %+v", wf.GetOn().GetManual())
	}
	if wf.GetRunsOn().GetTrustClass() != "self_hosted" || len(wf.GetRunsOn().GetSelfHosted().GetTargets()) != 1 {
		t.Fatalf("unexpected runs_on proto: %+v", wf.GetRunsOn())
	}
	if wf.GetExecution().GetAgent() == nil || wf.GetExecution().GetAgent().GetHarness() != "claude" {
		t.Fatalf("unexpected agent spec proto: %+v", wf.GetExecution())
	}
}

func TestValidateFilesDetectsCrossFileDuplicateWorkflowAndCheckIDs(t *testing.T) {
	t.Run("duplicate workflow id across config.yaml checks and workflows/*.yaml", func(t *testing.T) {
		resp := ValidateFiles([]*configv2.ConfigFileInput{
			{
				Path: "/acme/ops/.gitslice/config.yaml",
				Content: []byte(`version: 2
checks:
  deploy:
    runs_on: hosted
    run: echo from-config
`),
			},
			{
				Path: "/acme/ops/.gitslice/workflows/deploy.yaml",
				Content: []byte(`version: 2
on: [manual]
runs_on: hosted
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
	})

	t.Run("duplicate check producer across two distinct workflow files", func(t *testing.T) {
		resp := ValidateFiles([]*configv2.ConfigFileInput{
			{
				Path: "/acme/ops/.gitslice/config.yaml",
				Content: []byte(`version: 2
checks:
  lint:
    runs_on: hosted
    run: echo lint-1
`),
			},
			{
				Path: "/acme/ops/.gitslice/workflows/ci-pipeline.yaml",
				Content: []byte(`version: 2
on: [changeset]
checks:
  lint:
    required: true
    from: workflow
runs_on: hosted
bash:
  run: echo lint-2
`),
			},
		}, Options{})
		if resp.GetValid() || resp.GetErrorCount() == 0 {
			t.Fatalf("expected duplicate check producer error, got %+v", resp)
		}
		foundDup := false
		for _, iss := range resp.GetIssues() {
			if iss.GetEntry() == "lint" && strings.Contains(iss.GetMessage(), "duplicate check producer") {
				foundDup = true
			}
		}
		if !foundDup {
			t.Fatalf("expected duplicate check producer issue for 'lint', got %+v", resp.GetIssues())
		}
	})
}
