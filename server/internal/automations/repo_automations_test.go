package automations

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// TestRepositoryAutomationsFilesParse keeps the repository's own automations
// files valid. When run inside the full gitslice:home umbrella checkout, it
// also validates the sibling web/, workers/, and ops/ automations.
func TestRepositoryAutomationsFilesParse(t *testing.T) {
	if _, err := os.Stat("../../../.gitslice/automations.yaml"); err != nil {
		t.Skip("repo .gitslice/automations.yaml not present in standalone server slice")
	}
	required := []string{
		"../../../.gitslice/automations.yaml",
	}
	optionalSiblings := []string{
		"../../../../web/.gitslice/automations.yaml",
		"../../../../workers/.gitslice/automations.yaml",
		"../../../../workers/agents/.gitslice/automations.yaml",
		"../../../../workers/automation-dispatch/.gitslice/automations.yaml",
		"../../../../workers/doorbell/.gitslice/automations.yaml",
		"../../../../workers/edge-cache/.gitslice/automations.yaml",
		"../../../../ops/.gitslice/automations.yaml",
	}
	paths := append([]string(nil), required...)
	for _, p := range optionalSiblings {
		if _, err := os.Stat(p); err == nil {
			paths = append(paths, p)
		}
	}
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		file, err := Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if len(file.Automations) == 0 {
			t.Fatalf("%s defines no automations", p)
		}
	}
}

// TestRepositoryDeployRunbooksMatchOpsBuild keeps the deployment runbooks
// (automations posting to the ops webhook) aligned with
// /gitslice/ops/automation/cloudbuild.yaml when the sibling ops/ directory is
// present (e.g. in a gitslice:home checkout).
func TestRepositoryDeployRunbooksMatchOpsBuild(t *testing.T) {
	build, err := os.ReadFile("../../../../ops/automation/cloudbuild.yaml")
	if err != nil {
		if os.IsNotExist(err) {
			t.Skip("sibling /gitslice/ops/automation/cloudbuild.yaml not present in this checkout")
		}
		t.Fatal(err)
	}
	autoPaths := []string{
		"../../../.gitslice/automations.yaml",
		"../../../../ops/.gitslice/automations.yaml",
		"../../../../workers/.gitslice/automations.yaml",
	}
	runbooks := 0
	for _, ap := range autoPaths {
		data, err := os.ReadFile(ap)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatal(err)
		}
		file, err := Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", ap, err)
		}
		for name, a := range file.Automations {
			if !slices.Contains(a.Secrets, "OPS_WEBHOOK_URL") && !slices.Contains(a.Secrets, "OPS_WEBHOOK_QUERY") {
				continue
			}
			runbooks++
			if name == "release" {
				if !slices.Equal(a.On, []string{EventTagCreated}) {
					t.Errorf("%s: on = %v, want [tag.created] only", name, a.On)
				}
			} else if name == "deploy-dispatcher-images" {
				if !slices.Equal(a.On, []string{EventPush, EventManual}) || len(a.Paths) == 0 {
					t.Errorf("%s: on = %v paths = %v, want [push manual] with paths filter", name, a.On, a.Paths)
				}
				if a.Manual == nil || len(a.Manual.Roles) == 0 {
					t.Errorf("%s: needs manual.roles", name)
				}
			} else {
				if !slices.Equal(a.On, []string{EventManual}) {
					t.Errorf("%s: on = %v, want [manual] only", name, a.On)
				}
				if a.Manual == nil || len(a.Manual.Roles) == 0 {
					t.Errorf("%s: needs manual.roles", name)
				}
			}
			if a.Action.Worker != "ops/runbook.js" {
				t.Errorf("%s: action must be worker ops/runbook.js", name)
			}
			if !slices.Contains(a.Network, "cloudbuild.googleapis.com") || !slices.Contains(a.Secrets, "OPS_WEBHOOK_QUERY") {
				t.Errorf("%s: the worker needs network [cloudbuild.googleapis.com] and secret OPS_WEBHOOK_QUERY", name)
			}
			if !strings.Contains(string(build), "gitslice/"+name+")") {
				t.Errorf("%s: ops/automation/cloudbuild.yaml has no case for gitslice/%s", name, name)
			}
		}
	}
	if runbooks == 0 {
		t.Fatal("no deployment runbooks found")
	}
}
