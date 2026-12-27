package automations

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/automationspec"
	"gitslice.io/gitslice/contracts/gitslicecfg"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type stage2FakeTree struct {
	files map[string]string
}

func (f stage2FakeTree) ReadFile(_ context.Context, _, p string) ([]byte, error) {
	if v, ok := f.files[p]; ok {
		return []byte(v), nil
	}
	return nil, ErrNotFound
}

func (f stage2FakeTree) ListDir(_ context.Context, _, dir string) ([]string, error) {
	prefix := strings.TrimRight(dir, "/") + "/"
	var out []string
	for p := range f.files {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		rest := strings.TrimPrefix(p, prefix)
		if rest == "" || strings.Contains(rest, "/") {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	sort.Strings(out)
	return out, nil
}

func TestTriggerProjectorV5AtomicCatalogFailClosedAndOrphanPruning(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "web"}, []string{"/acme/web"}, "public")

	tree := stage2FakeTree{
		files: map[string]string{
			"/acme/.gitslice/workflows/daily-loop.yaml": `version: 1
display_name: "Daily Loop"
on: [schedule, manual]
schedule:
  cron: "0 2 * * *"
  timezone: UTC
action:
  http:
    url: https://hooks.example.com/daily
`,
			"/acme/ops/.gitslice/workflows/deploy.yml": `version: 1
display_name: "Deploy Web"
slice: acme/web
on: [manual, webhook]
webhook:
  secret: DEPLOY_HOOK
action:
  bash:
    runs_on: [prod-vm]
    run: ./deploy.sh
`,
			"/acme/tools/.gitslice/workflows/manual-only.yaml": `version: 1
on: [manual]
action:
  bash:
    run: echo tool
`,
		},
	}

	engine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Slices:      mem.Slices,
	}, Options{Tree: tree})

	tp := engine.NewTriggerProjector()
	if tp.Version() != 5 {
		t.Fatalf("TriggerProjector.Version() = %d, want 5", tp.Version())
	}
	for _, p := range []string{
		"/acme/.gitslice/config.yaml",
		"/acme/.gitslice/automations/ci.yml",
		"/acme/ops/.gitslice/workflows/deploy.yaml",
		"/acme/ops/.gitslice/workflows/deploy.yml",
	} {
		if !tp.MatchPath(p) {
			t.Fatalf("TriggerProjector.MatchPath(%q) = false, want true", p)
		}
	}

	if err := tp.Project(ctx, projector.ProjectRequest{
		Ref:        storage.DefaultTargetRef,
		CommitID:   "sha256:c1",
		RootTreeID: "tree1",
		ChangedPaths: []string{
			"/acme/.gitslice/workflows/daily-loop.yaml",
			"/acme/ops/.gitslice/workflows/deploy.yml",
			"/acme/tools/.gitslice/workflows/manual-only.yaml",
		},
	}); err != nil {
		t.Fatalf("Project(initial): %v", err)
	}

	defs, err := mem.Automations.ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{
		Account:         "acme",
		IncludeDisabled: true,
	})
	if err != nil {
		t.Fatalf("ListAutomationDefinitions: %v", err)
	}
	if len(defs) != 3 {
		t.Fatalf("got %d definitions, want 3: %+v", len(defs), defs)
	}

	// Verify slice metadata resolved in catalog.
	var deployDef *storage.AutomationDefinitionRecord
	for i := range defs {
		if defs[i].AutomationID == "ops/deploy" {
			deployDef = &defs[i]
		}
	}
	if deployDef == nil || deployDef.BindingStatus != storage.BindingStatusResolved || deployDef.TargetSliceHandle != "acme/web" || deployDef.TargetSliceID == "" {
		t.Fatalf("unexpected deploy binding: %+v", deployDef)
	}

	// 1. Re-project with unchanged schedule cron/timezone preserves next_fire_at.
	savedNextFire := defs[0].NextFireAt
	if savedNextFire.IsZero() {
		t.Fatal("expected non-zero NextFireAt for daily-loop")
	}
	// Advance schedule via ClaimDueSchedules to simulate a concurrent fire.
	futureDue := savedNextFire.Add(24 * time.Hour)
	_, err = mem.Automations.ClaimDueSchedules(ctx, savedNextFire.Add(time.Minute), 10, func(storage.AutomationSchedule) (time.Time, error) {
		return futureDue, nil
	})
	if err != nil {
		t.Fatalf("ClaimDueSchedules: %v", err)
	}
	if err := tp.Project(ctx, projector.ProjectRequest{
		Ref:          storage.DefaultTargetRef,
		CommitID:     "sha256:c2",
		RootTreeID:   "tree2",
		ChangedPaths: []string{"/acme/.gitslice/workflows/daily-loop.yaml"},
	}); err != nil {
		t.Fatalf("Project(re-sync unchanged schedule): %v", err)
	}
	afterResync, err := mem.Automations.ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{
		Account: "acme",
		Trigger: EventSchedule,
	})
	if err != nil || len(afterResync) != 1 || !afterResync[0].NextFireAt.Equal(futureDue) {
		t.Fatalf("unchanged schedule re-projection clobbered next_fire_at: got %+v, want %v", afterResync, futureDue)
	}

	// 2. Deterministic YAML parse error in /acme/ops fails closed (removes active webhook + persists problem).
	tree.files["/acme/ops/.gitslice/workflows/deploy.yml"] = "version: 1\nnot_a_valid_field: boom\n"
	if err := tp.Project(ctx, projector.ProjectRequest{
		Ref:          storage.DefaultTargetRef,
		CommitID:     "sha256:c3",
		RootTreeID:   "tree3",
		ChangedPaths: []string{"/acme/ops/.gitslice/workflows/deploy.yml"},
	}); err != nil {
		t.Fatalf("Project(parse error): %v", err)
	}
	if _, err := mem.Automations.GetInboundWebhook(ctx, "acme", "ops/deploy"); err != storage.ErrNotFound {
		t.Fatalf("expected broken workflow to fail closed and clear webhook, got err=%v", err)
	}
	probs, err := mem.Automations.ListAutomationDefinitionProblems(ctx, "acme", "/acme/ops", "")
	if err != nil || len(probs) == 0 {
		t.Fatalf("expected persisted parse problem for /acme/ops, got %+v (err=%v)", probs, err)
	}

	// 3. Full reconcile prunes orphaned definition-only folder (/acme/tools).
	delete(tree.files, "/acme/tools/.gitslice/workflows/manual-only.yaml")
	if err := tp.Project(ctx, projector.ProjectRequest{
		Ref:          storage.DefaultTargetRef,
		CommitID:     "sha256:c4",
		RootTreeID:   "tree4",
		Full:         true,
		ChangedPaths: []string{"/acme/.gitslice/workflows/daily-loop.yaml", "/acme/ops/.gitslice/workflows/deploy.yml"},
	}); err != nil {
		t.Fatalf("Project(full): %v", err)
	}
	remaining, err := mem.Automations.ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{
		Account:         "acme",
		IncludeDisabled: true,
	})
	if err != nil {
		t.Fatalf("ListAutomationDefinitions(after full): %v", err)
	}
	for _, d := range remaining {
		if d.Folder == "/acme/tools" {
			t.Fatalf("orphaned manual-only definition in /acme/tools was not pruned: %+v", d)
		}
	}
}

func TestCatalogShadowParityAgainstVFSEnumeration(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "web"}, []string{"/acme/web"}, "public")

	tree := stage2FakeTree{
		files: map[string]string{
			"/acme/.gitslice/config.yaml": `version: 1
checks:
  root-lint:
    image: golang:1.24
    run: go vet ./...
automations:
  root-loop:
    description: "Daily repo loop"
    on: [schedule, manual]
    schedule:
      cron: "0 1 * * *"
    action:
      http:
        url: https://hooks.example.com/loop
  paused-job:
    enabled: false
    on: [manual]
    action:
      bash:
        run: echo paused
`,
			"/acme/web/.gitslice/config.yaml": `version: 1
automations:
  build:
    on: [changeset.created, changeset.updated, manual]
    required: true
    action:
      bash:
        image: node:22
        run: pnpm build
`,
			"/acme/web/.gitslice/workflows/deploy-web.yaml": `version: 1
display_name: "Deploy Web"
slice: acme/web
on: [push, manual]
action:
  bash:
    runs_on: [prod-vm]
    run: ./deploy.sh
`,
			"/acme/ops/.gitslice/automations/cleanup.yaml": `version: 1
on: [manual]
action:
  bash:
    runs_on: [ops-vm]
    run: ./cleanup.sh
`,
		},
	}

	engine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Slices:      mem.Slices,
	}, Options{Tree: tree})

	var allConfigPaths []string
	for p := range tree.files {
		if IsConfigPath(p) {
			allConfigPaths = append(allConfigPaths, p)
		}
	}
	sort.Strings(allConfigPaths)

	if err := engine.NewTriggerProjector().Project(ctx, projector.ProjectRequest{
		Ref:          storage.DefaultTargetRef,
		CommitID:     "sha256:parity",
		RootTreeID:   "tree-parity",
		Full:         true,
		ChangedPaths: allConfigPaths,
	}); err != nil {
		t.Fatalf("Project: %v", err)
	}

	// Independent VFS enumeration across every folder with config/split/workflow files.
	folderSet := map[string]struct{}{}
	for _, p := range allConfigPaths {
		if f := gitslicecfg.ConfigDir(p, gitslicecfg.UnifiedConfigName); f != "" {
			folderSet[f] = struct{}{}
		}
	}
	type shadowRow struct {
		ID           string
		Folder       string
		ConfigFile   string
		SourceOrigin string
		DisplayName  string
		Slice        string
		Enabled      bool
		Required     bool
		Triggers     []string
		Checks       []string
	}
	var want []shadowRow
	for f := range folderSet {
		loaded, err := automationspec.LoadFolder(ctx, tree, "tree-parity", "acme", f, ErrNotFound)
		if err != nil {
			t.Fatalf("LoadFolder(%s): %v", f, err)
		}
		for name, auto := range loaded.File.Automations {
			id := ID("/acme", f, name)
			trigs := append([]string(nil), auto.On...)
			sort.Strings(trigs)
			var chks []string
			if len(auto.Checks) > 0 {
				for _, c := range auto.Checks {
					chks = append(chks, CheckID(id, c))
				}
			} else if auto.Action.Bash != nil && auto.Action.Bash.UsesDaemonContainer() && HasChangesetTrigger(auto.On) {
				chks = append(chks, id)
			}
			sort.Strings(chks)
			want = append(want, shadowRow{
				ID:           id,
				Folder:       f,
				ConfigFile:   loaded.FileByName[name],
				SourceOrigin: auto.SourceOrigin,
				DisplayName:  auto.DisplayName,
				Slice:        auto.Slice,
				Enabled:      auto.IsEnabled(),
				Required:     auto.Required,
				Triggers:     trigs,
				Checks:       chks,
			})
		}
	}
	sort.Slice(want, func(i, j int) bool { return want[i].ID < want[j].ID })

	catalogRows, err := mem.Automations.ListAutomationDefinitions(ctx, storage.AutomationDefinitionFilter{
		Account:         "acme",
		IncludeDisabled: true,
	})
	if err != nil {
		t.Fatalf("ListAutomationDefinitions: %v", err)
	}
	var got []shadowRow
	for _, rec := range catalogRows {
		trigs := append([]string(nil), rec.Triggers...)
		sort.Strings(trigs)
		var chks []string
		for _, c := range rec.Checks {
			chks = append(chks, c.CheckName)
		}
		sort.Strings(chks)
		got = append(got, shadowRow{
			ID:           rec.AutomationID,
			Folder:       rec.Folder,
			ConfigFile:   rec.ConfigFile,
			SourceOrigin: rec.SourceOrigin,
			DisplayName:  rec.DisplayName,
			Slice:        rec.TargetSliceHandle,
			Enabled:      rec.Enabled,
			Required:     rec.IsRequired,
			Triggers:     trigs,
			Checks:       chks,
		})
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("catalog shadow parity mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}
