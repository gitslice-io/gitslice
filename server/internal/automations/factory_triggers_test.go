package automations

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/projector"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestResolveIssueFiltersAndRenderConcurrencyGroup(t *testing.T) {
	tree := mapTree{
		"/acme/app/.gitslice/automations.yaml": `
version: 1
automations:
  auto-fix:
    on: [issue.labeled]
    filter:
      labels: [auto-fix, urgent]
      slices: [acme/app]
      actor_roles: [admin, writer]
    concurrency_group: "issue-{{event.issue.number}}"
    action:
      bash:
        run: echo fixing
`,
	}
	ctx := context.Background()

	// Matching label + slice + role -> fires.
	matches, problems, err := Resolve(ctx, tree, "root", Event{
		Kind:          EventIssueLabeled,
		Account:       "acme",
		Ref:           DefaultRef,
		Folders:       []string{"/acme/app"},
		Labels:        []string{"Auto-Fix"},
		SliceFullName: "acme/app",
		ActorRole:     "writer",
	})
	if err != nil || len(problems) > 0 {
		t.Fatalf("Resolve(match) err=%v problems=%+v", err, problems)
	}
	if len(matches) != 1 || matches[0].ID != "app/auto-fix" {
		t.Fatalf("matches = %+v, want [app/auto-fix]", matches)
	}

	// Non-matching label -> skipped.
	matches, _, err = Resolve(ctx, tree, "root", Event{
		Kind:          EventIssueLabeled,
		Account:       "acme",
		Ref:           DefaultRef,
		Folders:       []string{"/acme/app"},
		Labels:        []string{"wontfix"},
		SliceFullName: "acme/app",
		ActorRole:     "writer",
	})
	if err != nil || len(matches) != 0 {
		t.Fatalf("Resolve(wrong label) = (%+v, %v), want empty", matches, err)
	}

	// Non-matching actor role -> skipped.
	matches, _, err = Resolve(ctx, tree, "root", Event{
		Kind:          EventIssueLabeled,
		Account:       "acme",
		Ref:           DefaultRef,
		Folders:       []string{"/acme/app"},
		Labels:        []string{"auto-fix"},
		SliceFullName: "acme/app",
		ActorRole:     "reader",
	})
	if err != nil || len(matches) != 0 {
		t.Fatalf("Resolve(wrong role) = (%+v, %v), want empty", matches, err)
	}

	// Verify concurrency_group template expansion.
	rendered := renderConcurrencyGroup("issue-{{event.issue.number}}-{{event.slice.full_name}}", map[string]any{
		"issue": map[string]any{"number": float64(42)},
		"slice": map[string]any{"full_name": "acme/app"},
	})
	if rendered != "issue-42-acme-app" {
		t.Fatalf("renderConcurrencyGroup = %q, want issue-42-acme-app", rendered)
	}
}

func TestScheduleSyncTickAndFanOut(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	slice := mem.PutSlice(ref, []string{"/acme/app"}, "private")

	tree := mapTree{
		"/acme/app/.gitslice/automations.yaml": `
version: 1
automations:
  nightly:
    on: [schedule]
    schedule:
      cron: "0 9 * * *"
      timezone: UTC
    action:
      bash:
        run: echo nightly
  sentry-hook:
    on: [webhook]
    webhook:
      secret: SENTRY_SECRET
      signature_scheme: hmac-sha256
    action:
      bash:
        run: echo sentry
`,
	}

	var emitted []storage.Event
	engine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Changesets:  mem.Changesets,
		Slices:      mem.Slices,
		Repository:  mem.Repository,
		Checks:      mem.Checks,
		Issues:      mem.Issues,
	}, Options{
		Tree: tree,
		EmitEvent: func(_ context.Context, ev storage.Event) {
			emitted = append(emitted, ev)
		},
	})

	// Project .gitslice/automations.yaml via TriggerProjector -> syncs schedules & webhooks.
	if err := engine.NewTriggerProjector().Project(ctx, projector.ProjectRequest{
		Ref:          DefaultRef,
		CommitID:     "commit_1",
		RootTreeID:   "tree_1",
		ChangedPaths: []string{"/acme/app/.gitslice/automations.yaml"},
	}); err != nil {
		t.Fatalf("TriggerProjector.Project: %v", err)
	}
	_ = slice

	// Verify inbound webhook was registered.
	wh, err := mem.Automations.GetInboundWebhook(ctx, "acme", "app/sentry-hook")
	if err != nil {
		t.Fatalf("GetInboundWebhook: %v", err)
	}
	if wh.SecretName != "SENTRY_SECRET" || wh.SignatureScheme != WebhookSchemeHMACSHA256 {
		t.Fatalf("wh = %+v", wh)
	}

	// Fast-forward schedule next_fire_at into the past to test TickSchedules.
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme/app", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme/app",
		AutomationID: "app/nightly",
		CronExpr:     "*/15 * * * *",
		Timezone:     "UTC",
		NextFireAt:   time.Now().UTC().Add(-time.Minute),
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules: %v", err)
	}

	if fired := engine.TickSchedules(ctx); fired != 1 {
		t.Fatalf("TickSchedules fired = %d, want 1", fired)
	}
	if len(emitted) != 1 || emitted[0].Kind != storage.EventSchedule {
		t.Fatalf("emitted = %+v, want 1 schedule event", emitted)
	}
	// Calling TickSchedules again immediately must not double-fire.
	if fired := engine.TickSchedules(ctx); fired != 0 {
		t.Fatalf("second TickSchedules fired = %d, want 0", fired)
	}

	// Feed the emitted schedule event back into FanOut -> queues a run for app/nightly.
	emitted[0].ID = "ev_sched_1"
	env, _ := json.Marshal(map[string]any{"event": EventSchedule})
	if err := engine.FanOut(ctx, emitted[0], storage.EventEntities{}, env); err != nil {
		t.Fatalf("FanOut(schedule): %v", err)
	}
	runs, err := mem.Automations.ListAutomationRuns(ctx, storage.AutomationRunFilter{Account: "acme"})
	if err != nil {
		t.Fatalf("ListAutomationRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].AutomationID != "app/nightly" || runs[0].EventKind != EventSchedule {
		t.Fatalf("runs = %+v, want 1 run for app/nightly", runs)
	}
}

func TestTriggerProjectorFullReconcilePrunesOrphans(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	tree := mapTree{
		"/acme/active/.gitslice/automations.yaml": `
version: 1
automations:
  hook:
    on: [webhook]
    webhook:
      secret: ACTIVE_SECRET
    action:
      bash:
        run: echo active
`,
	}
	if err := mem.Automations.SyncFolderInboundWebhooks(ctx, "acme", "/acme/orphan", []storage.InboundWebhook{{
		Account:      "acme",
		Folder:       "/acme/orphan",
		AutomationID: "orphan/old-hook",
		SecretName:   "OLD_SECRET",
	}}); err != nil {
		t.Fatalf("seed orphan webhook: %v", err)
	}

	engine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
		Repository:  mem.Repository,
	}, Options{Tree: tree})

	if err := engine.NewTriggerProjector().Project(ctx, projector.ProjectRequest{
		Ref:          DefaultRef,
		CommitID:     "commit_full",
		RootTreeID:   "tree_full",
		Full:         true,
		ChangedPaths: []string{"/acme/active/.gitslice/automations.yaml"},
	}); err != nil {
		t.Fatalf("TriggerProjector.Project(full): %v", err)
	}

	if _, err := mem.Automations.GetInboundWebhook(ctx, "acme", "orphan/old-hook"); err == nil {
		t.Fatal("expected orphaned webhook to be pruned during full reconcile")
	}
	wh, err := mem.Automations.GetInboundWebhook(ctx, "acme", "active/hook")
	if err != nil || wh.SecretName != "ACTIVE_SECRET" {
		t.Fatalf("active webhook = (%+v, %v), want ACTIVE_SECRET", wh, err)
	}
}
