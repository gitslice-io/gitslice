package automations

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type mapTreeWithDir map[string]string

func (m mapTreeWithDir) ReadFile(_ context.Context, _, p string) ([]byte, error) {
	if s, ok := m[p]; ok {
		return []byte(s), nil
	}
	return nil, ErrNotFound
}

func (m mapTreeWithDir) ListDir(_ context.Context, _, dirPath string) ([]string, error) {
	prefix := strings.TrimRight(dirPath, "/") + "/"
	var out []string
	for p := range m {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		if rest != "" && !strings.Contains(rest, "/") {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	sort.Strings(out)
	return out, nil
}

func TestUnifiedConfigAndSplitAutomationsResolution(t *testing.T) {
	ctx := context.Background()
	tree := mapTreeWithDir{
		"/acme/.gitslice/config.yaml": `version: 1
checks:
  unit:
    run: go test ./...
    image: golang:1.24
    paths: ["**/*.go"]
automations:
  notify:
    on: [push]
    action:
      bash:
        run: echo pushed
        runs_on: [prod-vm]
`,
		"/acme/.gitslice/automations/nightly.yaml": `version: 1
on: [schedule]
schedule:
  cron: "0 2 * * *"
action:
  bash:
    run: echo nightly
    runs_on: [prod-vm]
`,
		// Subfolder uses legacy automations.yaml fallback.
		"/acme/legacy/.gitslice/automations.yaml": `version: 1
automations:
  legacy-lint:
    on: [changeset.created, changeset.updated]
    required: true
    checks: [legacy-lint]
    action:
      bash:
        image: alpine
        run: echo lint
`,
	}

	// 1. Resolve changeset.updated on /acme/app/main.go -> matches checks.unit from config.yaml.
	matches, problems, err := Resolve(ctx, tree, "tree-1", Event{
		Kind:    EventChangesetUpdated,
		Account: "acme",
		Ref:     DefaultRef,
		Changes: []Change{{Path: "/acme/app/main.go", Kind: ChangeModified}},
	})
	if err != nil {
		t.Fatalf("Resolve(changeset.updated): %v", err)
	}
	if len(problems) != 0 {
		t.Fatalf("unexpected problems: %+v", problems)
	}
	if len(matches) != 1 || matches[0].ID != "unit" || !matches[0].Automation.Required {
		t.Fatalf("matches = %+v, want [unit (required=true)]", matches)
	}
	if matches[0].ConfigFile != "/acme/.gitslice/config.yaml" {
		t.Fatalf("ConfigFile = %q, want /acme/.gitslice/config.yaml", matches[0].ConfigFile)
	}

	// 2. List at /acme/legacy -> sees config.yaml checks+automations, split nightly.yaml, and flags legacy automations.yaml as a migration problem!
	listed, listProblems, err := List(ctx, tree, "tree-1", "acme", "/acme/legacy")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listProblems) != 1 || listProblems[0].File != "/acme/legacy/.gitslice/automations.yaml" || !strings.Contains(listProblems[0].Message, "migrate into .gitslice/config.yaml") {
		t.Fatalf("listProblems = %+v, want migration problem for legacy automations.yaml", listProblems)
	}
	gotByID := map[string]string{}
	for _, m := range listed {
		gotByID[m.ID] = m.ConfigFile
	}
	wantByID := map[string]string{
		"unit":    "/acme/.gitslice/config.yaml",
		"notify":  "/acme/.gitslice/config.yaml",
		"nightly": "/acme/.gitslice/automations/nightly.yaml",
	}
	if len(gotByID) != len(wantByID) {
		t.Fatalf("List got %+v, want %+v", gotByID, wantByID)
	}
	for id, wantFile := range wantByID {
		if gotByID[id] != wantFile {
			t.Fatalf("List[%q] ConfigFile = %q, want %q (all=%+v)", id, gotByID[id], wantFile, gotByID)
		}
	}

	// 3. RequiredForChanges picks up checks.unit (config.yaml) and ignores legacy automations.yaml.
	reqChecks, err := RequiredForChanges(ctx, tree, "tree-1", "acme", DefaultRef, []Change{{Path: "/acme/legacy/a.go", Kind: ChangeModified}})
	if err != nil {
		t.Fatalf("RequiredForChanges: %v", err)
	}
	if strings.Join(reqChecks, ",") != "unit" {
		t.Fatalf("RequiredForChanges = %v, want [unit]", reqChecks)
	}

	// 4. TriggerProjector matches config.yaml and split automations (not legacy automations.yaml), and syncs schedules.
	mem := memory.New()
	engine := NewEngine(Stores{Automations: mem.Automations, Auth: mem.Auth}, Options{Tree: tree})
	tp := engine.NewTriggerProjector()
	if tp.Version() < 4 {
		t.Fatalf("TriggerProjectorVersion = %d, want >= 4", tp.Version())
	}
	for _, p := range []string{
		"/acme/.gitslice/config.yaml",
		"/acme/.gitslice/automations/nightly.yaml",
	} {
		if !tp.MatchPath(p) {
			t.Fatalf("TriggerProjector.MatchPath(%q) = false, want true", p)
		}
	}
	if tp.MatchPath("/acme/legacy/.gitslice/automations.yaml") {
		t.Fatal("TriggerProjector.MatchPath(legacy automations.yaml) = true, want false")
	}
	if err := tp.Project(ctx, projector.ProjectRequest{
		Account:      "acme",
		Ref:          DefaultRef,
		CommitID:     "commit-1",
		RootTreeID:   "tree-1",
		ChangedPaths: []string{"/acme/.gitslice/config.yaml", "/acme/.gitslice/automations/nightly.yaml"},
	}); err != nil {
		t.Fatalf("TriggerProjector.Project: %v", err)
	}
	due, err := mem.Automations.ClaimDueSchedules(ctx, time.Now().UTC().Add(48*time.Hour), 10, func(sc storage.AutomationSchedule) (time.Time, error) {
		return NextScheduleFire(ScheduleSpec{Cron: sc.CronExpr, Timezone: sc.Timezone}, time.Now().UTC().Add(48*time.Hour))
	})
	if err != nil {
		t.Fatalf("ClaimDueSchedules: %v", err)
	}
	if len(due) != 1 || due[0].AutomationID != "nightly" || due[0].CronExpr != "0 2 * * *" {
		t.Fatalf("schedules = %+v, want [nightly 0 2 * * *]", due)
	}
}
