package automationspec

import (
	"context"
	"testing"
)

type fakeSplitTree struct {
	files map[string]string
	dirs  map[string][]string
}

func (f fakeSplitTree) ReadFile(_ context.Context, _, logicalPath string) ([]byte, error) {
	v, ok := f.files[logicalPath]
	if !ok {
		return nil, ErrNotFound
	}
	return []byte(v), nil
}

func (f fakeSplitTree) ListDir(_ context.Context, _, dirPath string) ([]string, error) {
	entries, ok := f.dirs[dirPath]
	if !ok {
		return nil, ErrNotFound
	}
	return entries, nil
}

func TestUnifiedConfigChecksAutomationsAndSplitFiles(t *testing.T) {
	doc := []byte(`version: 1
owners:
  - paths: ["**"]
    owners: ["slices"]
defaults:
  timeout: "10m"
services:
  postgres:
    image: postgres:16
checks:
  unit:
    paths: ["**/*.go"]
    image: golang:1.25
    run: "go test ./..."
  optional-lint:
    paths: ["**/*.go"]
    required: false
    image: golang:1.25
    run: "go vet ./..."
automations:
  release:
    on: [manual]
    action:
      bash:
        runs_on: [prod-vm]
        run: "./release.sh"
`)
	parsed, present, err := ParseConfig(doc)
	if err != nil || !present || parsed == nil {
		t.Fatalf("ParseConfig = (%+v, %v, %v)", parsed, present, err)
	}
	if len(parsed.Automations) != 3 {
		t.Fatalf("len(Automations) = %d, want 3", len(parsed.Automations))
	}
	unit := parsed.Automations["unit"]
	if !unit.Required || unit.Action.Kind != ActionBash || unit.Action.Bash == nil || unit.Action.Bash.Run != "go test ./..." {
		t.Fatalf("unexpected unit check: %+v", unit)
	}
	if len(unit.On) != 2 || unit.On[0] != EventChangesetCreated || unit.On[1] != EventChangesetUpdated {
		t.Fatalf("unexpected unit.On = %v", unit.On)
	}
	if parsed.Automations["optional-lint"].Required {
		t.Fatal("expected optional-lint required=false")
	}

	// Duplicate name across checks and automations is flagged as a problem.
	_, probs, present, err := ParseConfigPartial([]byte(`version: 1
checks:
  dup:
    image: golang:1.25
    run: "go test ./..."
automations:
  dup:
    on: [manual]
    action:
      bash:
        runs_on: [prod-vm]
        run: "true"
`))
	if err != nil || !present || len(probs) != 1 {
		t.Fatalf("expected 1 duplicate problem, got probs=%+v err=%v", probs, err)
	}

	// Absent automation sections returns present=false.
	if f, ok, err := ParseConfig([]byte("version: 1\nowners: []\n")); err != nil || ok || f != nil {
		t.Fatalf("ParseConfig(absent) = (%+v, %v, %v)", f, ok, err)
	}

	// ResolveChangesetBash reads config.yaml + split .gitslice/automations/*.yaml and ignores legacy automations.yaml.
	tree := fakeSplitTree{
		files: map[string]string{
			"/acme/.gitslice/config.yaml": `version: 1
automations:
  root-check:
    on: [changeset.created]
    action:
      bash:
        image: alpine:3.20
        run: "echo root"
`,
			"/acme/.gitslice/automations.yaml": `version: 1
automations:
  root-legacy-ignored:
    on: [changeset.created]
    action:
      bash:
        image: alpine:3.20
        run: "echo ignored"
`,
			"/acme/app/.gitslice/config.yaml": `version: 1
checks:
  app-unit:
    paths: ["**/*.go"]
    image: golang:1.25
    run: "go test ./..."
`,
			"/acme/app/.gitslice/automations/extra-check.yaml": `version: 1
paths: ["**/*.go"]
image: golang:1.25
run: "go vet ./..."
`,
		},
		dirs: map[string][]string{
			"/acme/app/.gitslice/automations": {
				"/acme/app/.gitslice/automations/extra-check.yaml",
			},
		},
	}

	matches, err := ResolveChangesetBash(context.Background(), tree, "tree1", "acme", DefaultRef, []string{"/acme/app/main.go"})
	if err != nil {
		t.Fatalf("ResolveChangesetBash: %v", err)
	}
	if len(matches) != 3 {
		t.Fatalf("got %d matches, want 3: %+v", len(matches), matches)
	}
	wantIDs := []string{"app/app-unit", "app/extra-check", "root-check"}
	for i, want := range wantIDs {
		if matches[i].ID != want {
			t.Errorf("matches[%d].ID = %q, want %q", i, matches[i].ID, want)
		}
	}
}
