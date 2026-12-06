package automations

import (
	"context"
	"testing"
)

const sampleGitHubActionsCITemplateYAML = `version: 1
description: Wait for GitHub Actions check runs on a mirrored changeset commit and report a Gitslice check
inputs:
  check_name:
    type: string
    default: github-ci
    pattern: "^[A-Za-z0-9][A-Za-z0-9._/-]{0,63}$"
  checks:
    type: string
    default: ""
  repo:
    type: string
    default: ""
    pattern: "^(|[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)$"
  poll_interval_seconds:
    type: number
    default: "15"
  startup_timeout_seconds:
    type: number
    default: "120"
  timeout_seconds:
    type: number
    default: "840"
  if_no_checks:
    type: choice
    options: [fail, pass]
    default: fail
  severity:
    type: choice
    options: [error, warn]
    default: error
secrets: [GITHUB_TOKEN]
network: [api.github.com]
timeout: 15m
action:
  bash:
    runtime: base
    size: lite
    checkout: none
    script: scripts/github-actions-ci.sh
`

func TestGitHubActionsCITemplateBinding(t *testing.T) {
	tree := validateTestTree{
		"tree-main": {
			"/gitslice/automations/github-actions-ci.yaml": sampleGitHubActionsCITemplateYAML,
		},
	}
	ref, err := ParseUsesRef("/gitslice/automations/github-actions-ci")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	loaded, err := ResolveTemplate(context.Background(), tree, nil, "gitslice", "commit-1", "tree-main", ref)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if loaded.Automation.Action.Kind != ActionBash || loaded.Automation.Action.Bash == nil || loaded.Automation.Action.Bash.Script != "scripts/github-actions-ci.sh" {
		t.Fatalf("unexpected template action: %+v", loaded.Automation.Action)
	}

	// Same-account caller with aliased secret and owned check name.
	caller := Automation{
		On:             []string{EventChangesetMirrored},
		Checks:         []string{"github-ci"},
		Secrets:        []string{"GITHUB_MIRROR_TOKEN"},
		SecretBindings: map[string]string{"GITHUB_TOKEN": "GITHUB_MIRROR_TOKEN"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{Ref: "/gitslice/automations/github-actions-ci"},
		},
	}
	bound, err := BindTemplate(caller, "gitslice", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate same-account: %v", err)
	}
	if len(bound.Automation.Checks) != 1 || bound.Automation.Checks[0] != "github-ci" {
		t.Fatalf("bound.Automation.Checks = %+v, want [github-ci]", bound.Automation.Checks)
	}
	if bound.Automation.SecretBindings["GITHUB_TOKEN"] != "GITHUB_MIRROR_TOKEN" {
		t.Fatalf("secret bindings = %+v", bound.Automation.SecretBindings)
	}
	if bound.Inputs["check_name"] != "github-ci" || bound.Inputs["severity"] != "error" || bound.Inputs["if_no_checks"] != "fail" {
		t.Fatalf("unexpected default inputs: %+v", bound.Inputs)
	}

	// Cross-account caller must allow api.github.com and bind GITHUB_TOKEN.
	crossCaller := Automation{
		On:      []string{EventChangesetMirrored},
		Checks:  []string{"gh-actions"},
		Secrets: []string{"GITHUB_TOKEN"},
		Network: []string{"api.github.com"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{
				Ref: "/gitslice/automations/github-actions-ci@v2.0.0",
				With: map[string]string{
					"check_name":   "gh-actions",
					"checks":       "test,lint",
					"severity":     "warn",
					"if_no_checks": "pass",
				},
			},
		},
	}
	boundCross, err := BindTemplate(crossCaller, "acme", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate cross-account: %v", err)
	}
	if len(boundCross.Automation.Checks) != 1 || boundCross.Automation.Checks[0] != "gh-actions" {
		t.Fatalf("cross bound Checks = %+v", boundCross.Automation.Checks)
	}
	if boundCross.Inputs["checks"] != "test,lint" || boundCross.Inputs["severity"] != "warn" || boundCross.Inputs["if_no_checks"] != "pass" {
		t.Fatalf("cross bound Inputs = %+v", boundCross.Inputs)
	}

	// Missing secret or network host must be rejected.
	noSecret := crossCaller
	noSecret.Secrets = nil
	if _, err := BindTemplate(noSecret, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject missing GITHUB_TOKEN secret")
	}

	noNetwork := crossCaller
	noNetwork.Network = nil
	if _, err := BindTemplate(noNetwork, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject missing api.github.com network allowlist")
	}

	// Invalid check_name and repo format must be rejected.
	badCheck := crossCaller
	badCheck.Action.Uses = &UsesAction{
		Ref:  "/gitslice/automations/github-actions-ci@v2.0.0",
		With: map[string]string{"check_name": "../bad"},
	}
	if _, err := BindTemplate(badCheck, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid check_name")
	}

	badRepo := crossCaller
	badRepo.Action.Uses = &UsesAction{
		Ref:  "/gitslice/automations/github-actions-ci@v2.0.0",
		With: map[string]string{"repo": "not-a-repo"},
	}
	if _, err := BindTemplate(badRepo, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid repo override")
	}
}
