package automations

import (
	"context"
	"testing"
)

type validateTestTree map[string]map[string]string

func (m validateTestTree) ReadFile(_ context.Context, rootTreeID, path string) ([]byte, error) {
	if files, ok := m[rootTreeID]; ok {
		if body, ok := files[path]; ok {
			return []byte(body), nil
		}
	}
	return nil, ErrNotFound
}

const sampleValidateConfigTemplateYAML = `version: 1
description: Validate .gitslice/ configuration files using a pinned gs CLI release (as error or warning)
inputs:
  gs_version:
    type: string
    default: latest
    pattern: "^(latest|v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?)$"
  severity:
    type: choice
    options: [error, warn]
    default: error
  target:
    type: choice
    options: [local, server, both]
    default: local
  path:
    type: string
    default: "."
  kind:
    type: choice
    options: [all, automations, checks, owners, merge, template]
    default: all
  strict_server:
    type: boolean
    default: false
network: [gitslice.io, api.gitslice.io]
timeout: 5m
action:
  bash:
    runtime: base
    size: lite
    checkout: folder
    script: scripts/validate-config.sh
`

func TestValidateConfigTemplateBinding(t *testing.T) {
	tree := validateTestTree{
		"tree-main": {
			"/gitslice/automations/validate-config.yaml": sampleValidateConfigTemplateYAML,
		},
	}
	ref, err := ParseUsesRef("/gitslice/automations/validate-config")
	if err != nil {
		t.Fatalf("ParseUsesRef: %v", err)
	}
	loaded, err := ResolveTemplate(context.Background(), tree, nil, "gitslice", "commit-1", "tree-main", ref)
	if err != nil {
		t.Fatalf("ResolveTemplate: %v", err)
	}
	if loaded.Automation.Action.Kind != ActionBash || loaded.Automation.Action.Bash == nil || loaded.Automation.Action.Bash.Script != "scripts/validate-config.sh" {
		t.Fatalf("unexpected template action: %+v", loaded.Automation.Action)
	}

	// Default inputs bind cleanly for a same-account caller.
	caller := Automation{
		On: []string{EventChangesetUpdated},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{Ref: "/gitslice/automations/validate-config"},
		},
	}
	bound, err := BindTemplate(caller, "gitslice", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate default: %v", err)
	}
	if bound.Inputs["gs_version"] != "latest" || bound.Inputs["severity"] != "error" || bound.Inputs["target"] != "local" || bound.Inputs["path"] != "." || bound.Inputs["kind"] != "all" {
		t.Fatalf("unexpected default inputs: %+v", bound.Inputs)
	}

	// Cross-account caller with pinned CLI version and warn mode.
	crossCaller := Automation{
		On:      []string{EventChangesetUpdated},
		Network: []string{"gitslice.io", "api.gitslice.io"},
		Action: Action{
			Kind: ActionUses,
			Uses: &UsesAction{
				Ref: "/gitslice/automations/validate-config@v2.0.0",
				With: map[string]string{
					"gs_version": "v0.5.0",
					"severity":   "warn",
					"target":     "both",
					"path":       "services/billing",
					"kind":       "automations",
				},
			},
		},
	}
	boundCross, err := BindTemplate(crossCaller, "acme", loaded, nil, nil)
	if err != nil {
		t.Fatalf("BindTemplate cross-account: %v", err)
	}
	if boundCross.Inputs["gs_version"] != "v0.5.0" || boundCross.Inputs["severity"] != "warn" || boundCross.Inputs["target"] != "both" {
		t.Fatalf("unexpected bound cross-account inputs: %+v", boundCross.Inputs)
	}

	// Invalid gs_version and invalid severity must be rejected.
	badVersionCaller := crossCaller
	badVersionCaller.Action.Uses = &UsesAction{
		Ref:  "/gitslice/automations/validate-config@v2.0.0",
		With: map[string]string{"gs_version": "../evil"},
	}
	if _, err := BindTemplate(badVersionCaller, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid gs_version")
	}

	badSeverityCaller := crossCaller
	badSeverityCaller.Action.Uses = &UsesAction{
		Ref:  "/gitslice/automations/validate-config@v2.0.0",
		With: map[string]string{"severity": "fatal"},
	}
	if _, err := BindTemplate(badSeverityCaller, "acme", loaded, nil, nil); err == nil {
		t.Fatal("expected BindTemplate to reject invalid severity")
	}
}
