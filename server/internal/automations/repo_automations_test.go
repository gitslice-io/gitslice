package automations

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func hasRepoAutomationsFile(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, ".gitslice", "config.yaml")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, ".gitslice", "automations.yaml")); err == nil {
		return true
	}
	return false
}

// TestRepositoryAutomationsFilesParse keeps the repository's own automations
// files valid. When run inside the full gitslice:home umbrella checkout, it
// also validates the sibling web/, workers/, and ops/ automations.
func TestRepositoryAutomationsFilesParse(t *testing.T) {
	if !hasRepoAutomationsFile("../../..") {
		t.Skip("repo .gitslice/config.yaml not present in standalone server slice")
	}
	requiredDirs := []string{
		"../../..",
	}
	optionalSiblingDirs := []string{
		"../../../../web",
		"../../../../workers",
		"../../../../workers/agents",
		"../../../../workers/automation-dispatch",
		"../../../../workers/doorbell",
		"../../../../workers/edge-cache",
		"../../../../ops",
	}
	dirs := append([]string(nil), requiredDirs...)
	for _, d := range optionalSiblingDirs {
		if hasRepoAutomationsFile(d) {
			dirs = append(dirs, d)
		}
	}
	for _, d := range dirs {
		file, p := loadRepoAutomationsFile(t, d)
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
	autoDirs := []string{
		"../../..",
		"../../../../ops",
		"../../../../workers",
	}
	runbooks := 0
	for _, dir := range autoDirs {
		if !hasRepoAutomationsFile(dir) {
			continue
		}
		file, _ := loadRepoAutomationsFile(t, dir)
		for name, a := range file.Automations {
			if !slices.Contains(a.Secrets, "OPS_WEBHOOK_URL") && !slices.Contains(a.Secrets, "OPS_WEBHOOK_QUERY") {
				continue
			}
			runbooks++
			if name == "deploy-dispatcher-images" {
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
