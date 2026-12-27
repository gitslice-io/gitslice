package automationspec

import (
	"context"
	"strings"
	"testing"

	"gitslice.io/gitslice/contracts/gitslicecfg"
)

func TestStandaloneWorkflowFileParsingAndIsolation(t *testing.T) {
	// Path helpers cover .yaml and .yml under .gitslice/workflows/.
	for _, p := range []string{
		".gitslice/workflows/deploy.yaml",
		"/acme/.gitslice/workflows/daily-audit.yml",
		"/acme/ops/.gitslice/workflows/rollback.yaml",
	} {
		if !gitslicecfg.IsWorkflowPath(p) {
			t.Fatalf("IsWorkflowPath(%q) = false, want true", p)
		}
		if !IsConfigPath(p) {
			t.Fatalf("IsConfigPath(%q) = false, want true", p)
		}
	}
	if got := gitslicecfg.ConfigDir("/acme/ops/.gitslice/workflows/deploy.yaml", gitslicecfg.UnifiedConfigName); got != "/acme/ops" {
		t.Fatalf("ConfigDir(workflow) = %q, want /acme/ops", got)
	}
	if got := gitslicecfg.WorkflowName("/acme/ops/.gitslice/workflows/deploy.yml"); got != "deploy" {
		t.Fatalf("WorkflowName = %q, want deploy", got)
	}
	if gitslicecfg.IsWorkflowPath("/acme/.gitslice/workflows/nested/a.yaml") {
		t.Fatal("IsWorkflowPath matched nested path")
	}

	tree := fakeSplitTree{
		files: map[string]string{
			"/acme/ops/.gitslice/Dockerfile": "FROM golang:1.24\n",
			"/acme/ops/.gitslice/config.yaml": `version: 1
defaults:
  runs_on: [ci-default]
  image: golang:1.24
  timeout: 15m
services:
  pg:
    image: postgres:16
checks:
  unit:
    run: "go test ./..."
automations:
  legacy-auto:
    on: [manual]
    action:
      bash:
        run: "echo legacy"
`,
			"/acme/ops/.gitslice/workflows/deploy.yaml": `version: 1
display_name: "Deploy Production"
description: "Roll out prod VM"
slice: acme/web
on: [push, manual]
action:
  bash:
    run: "./deploy.sh"
`,
			"/acme/ops/.gitslice/workflows/nightly.yml": `version: 1
display_name: "Nightly Cleanup"
on: [schedule, manual]
schedule:
  cron: "0 4 * * *"
  timezone: UTC
run: "echo nightly"
`,
		},
		dirs: map[string][]string{
			"/acme/ops/.gitslice/workflows": {
				"/acme/ops/.gitslice/workflows/deploy.yaml",
				"/acme/ops/.gitslice/workflows/nightly.yml",
			},
		},
	}

	loaded, err := LoadFolder(context.Background(), tree, "tree1", "acme", "/acme/ops", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder: %v", err)
	}
	if !loaded.Found || !loaded.HasDockerfile || len(loaded.Problems) != 0 {
		t.Fatalf("unexpected LoadFolder metadata: found=%v df=%v problems=%+v", loaded.Found, loaded.HasDockerfile, loaded.Problems)
	}
	if len(loaded.File.Automations) != 4 {
		t.Fatalf("len(Automations) = %d, want 4: %+v", len(loaded.File.Automations), loaded.File.Automations)
	}

	// Verify SourceOrigin values.
	if got := loaded.File.Automations["unit"].SourceOrigin; got != SourceOriginChecks {
		t.Fatalf("unit.SourceOrigin = %q, want %q", got, SourceOriginChecks)
	}
	if got := loaded.File.Automations["legacy-auto"].SourceOrigin; got != SourceOriginAutomations {
		t.Fatalf("legacy-auto.SourceOrigin = %q, want %q", got, SourceOriginAutomations)
	}
	deploy := loaded.File.Automations["deploy"]
	if deploy.SourceOrigin != SourceOriginWorkflowFile {
		t.Fatalf("deploy.SourceOrigin = %q, want %q", deploy.SourceOrigin, SourceOriginWorkflowFile)
	}
	if deploy.DisplayName != "Deploy Production" || deploy.Slice != "acme/web" {
		t.Fatalf("deploy metadata = display=%q slice=%q", deploy.DisplayName, deploy.Slice)
	}
	// Self-contained workflow MUST NOT inherit config.yaml defaults.
	if len(deploy.Action.Bash.RunsOn) != 0 || deploy.Action.Bash.Image != "" {
		t.Fatalf("standalone workflow inherited config.yaml defaults: runs_on=%v image=%q", deploy.Action.Bash.RunsOn, deploy.Action.Bash.Image)
	}
	// Self-contained workflow MUST NOT inherit neighboring .gitslice/Dockerfile.
	ApplyFolderDockerfileDefault(&deploy, loaded.HasDockerfile)
	if deploy.Action.Bash.Build != nil {
		t.Fatalf("standalone workflow inherited neighboring .gitslice/Dockerfile: %+v", deploy.Action.Bash.Build)
	}
	// Whereas a workflow from config.yaml without explicit image/runs_on DOES inherit .gitslice/Dockerfile.
	plainCfg, _, err := ParseConfig([]byte(`version: 1
automations:
  plain:
    on: [manual]
    action:
      bash:
        run: "echo hi"
`))
	if err != nil {
		t.Fatal(err)
	}
	plain := plainCfg.Automations["plain"]
	ApplyFolderDockerfileDefault(&plain, true)
	if plain.Action.Bash.Build == nil || plain.Action.Bash.Build.Dockerfile != DockerfileName {
		t.Fatalf("config.yaml automation did not inherit .gitslice/Dockerfile: %+v", plain.Action.Bash.Build)
	}

	// Bash shorthand in standalone workflow requires explicit on: and does NOT default required: true.
	nightly := loaded.File.Automations["nightly"]
	if nightly.Required || nightly.SourceOrigin != SourceOriginWorkflowFile || nightly.Action.Kind != ActionBash {
		t.Fatalf("unexpected nightly workflow: %+v", nightly)
	}

	// Reject multi-automation wrapper inside .gitslice/workflows/.
	if _, _, err := ParseWorkflowPartial("bad", []byte("version: 1\nautomations:\n  foo:\n    on: [manual]\n    action:\n      bash:\n        run: true\n")); err == nil || !strings.Contains(err.Error(), "single workflow") {
		t.Fatalf("expected wrapper rejection, got %v", err)
	}
}

func TestDuplicateIDDisablingAndCrossAccountSliceValidation(t *testing.T) {
	// 1. Duplicate between checks: and automations: in config.yaml disables BOTH.
	file, probs, present, err := ParseConfigPartial([]byte(`version: 1
checks:
  dup:
    image: golang:1.24
    run: "go test ./..."
automations:
  dup:
    on: [manual]
    action:
      bash:
        run: "echo dup"
  keep:
    on: [manual]
    action:
      bash:
        run: "echo keep"
`))
	if err != nil || !present {
		t.Fatalf("ParseConfigPartial: err=%v present=%v", err, present)
	}
	if _, exists := file.Automations["dup"]; exists {
		t.Fatal("ambiguous duplicate ID 'dup' should be disabled (removed from Automations)")
	}
	if _, exists := file.Automations["keep"]; !exists {
		t.Fatal("non-duplicate 'keep' should remain active")
	}
	if len(probs) != 1 || probs[0].Name != "dup" || !strings.Contains(probs[0].Message, "disabled") {
		t.Fatalf("unexpected duplicate problems: %+v", probs)
	}

	// 2. Duplicate across config.yaml and .gitslice/workflows/deploy.yaml disables BOTH,
	//    and cross-account slice: metadata is disabled with a problem.
	tree := fakeSplitTree{
		files: map[string]string{
			"/acme/app/.gitslice/config.yaml": `version: 1
automations:
  deploy:
    on: [manual]
    action:
      bash:
        run: "echo from-config"
  healthy:
    on: [manual]
    action:
      bash:
        run: "echo ok"
`,
			"/acme/app/.gitslice/workflows/deploy.yaml": `version: 1
on: [manual]
action:
  bash:
    run: "echo from-workflow"
`,
			"/acme/app/.gitslice/workflows/wrong-acct.yaml": `version: 1
slice: otherorg/web
on: [manual]
action:
  bash:
    run: "echo bad-slice"
`,
		},
		dirs: map[string][]string{
			"/acme/app/.gitslice/workflows": {
				"/acme/app/.gitslice/workflows/deploy.yaml",
				"/acme/app/.gitslice/workflows/wrong-acct.yaml",
			},
		},
	}

	loaded, err := LoadFolder(context.Background(), tree, "tree1", "acme", "/acme/app", ErrNotFound)
	if err != nil {
		t.Fatalf("LoadFolder: %v", err)
	}
	if _, exists := loaded.File.Automations["deploy"]; exists {
		t.Fatal("cross-file duplicate 'deploy' must be disabled, not first-wins")
	}
	if _, exists := loaded.File.Automations["wrong-acct"]; exists {
		t.Fatal("cross-account slice workflow 'wrong-acct' must be disabled")
	}
	if _, exists := loaded.File.Automations["healthy"]; !exists {
		t.Fatal("sibling 'healthy' must remain usable")
	}
	if len(loaded.Problems) != 2 {
		t.Fatalf("expected 2 problems (duplicate + cross-account slice), got %+v", loaded.Problems)
	}
}
