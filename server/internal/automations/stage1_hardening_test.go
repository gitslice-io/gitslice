package automations

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type failingAccountRefAuth struct {
	storage.RoleLookupStore
	refs map[string]string
	errs map[string]error
}

func (a *failingAccountRefAuth) AccountDefaultTargetRef(_ context.Context, slug string) (string, error) {
	if err := a.errs[slug]; err != nil {
		return "", err
	}
	if ref, ok := a.refs[slug]; ok {
		return ref, nil
	}
	return storage.DefaultTargetRef, nil
}

func TestTickSchedulesResolvesAccountRefAndNeverFallsBackOnError(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()

	auth := &failingAccountRefAuth{
		RoleLookupStore: mem.Auth,
		refs: map[string]string{
			"acme": storage.AccountMainRef("acme"),
		},
		errs: map[string]error{
			"flaky": errors.New("db timeout resolving default_target_ref"),
		},
	}

	dueAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "nightly",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules(acme): %v", err)
	}
	if err := mem.Automations.SyncFolderSchedules(ctx, "flaky", "/flaky", []storage.AutomationSchedule{{
		Account:      "flaky",
		Folder:       "/flaky",
		AutomationID: "nightly",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules(flaky): %v", err)
	}

	nudged := 0
	engine := NewEngine(Stores{
		Auth:        auth,
		Automations: mem.Automations,
		Repository:  mem.Repository,
	}, Options{
		NudgeDispatcher: func() { nudged++ },
	})

	// First tick: acme succeeds on refs/accounts/acme/main; flaky errors and MUST NOT
	// fall back to refs/global/main or advance next_fire_at.
	if fired := engine.TickSchedules(ctx); fired != 1 {
		t.Fatalf("first TickSchedules fired = %d, want 1", fired)
	}
	if nudged != 1 {
		t.Fatalf("nudged = %d, want 1", nudged)
	}
	events, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("ClaimEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("claimed events = %d, want 1", len(events))
	}
	if events[0].TargetRef != storage.AccountMainRef("acme") {
		t.Fatalf("schedule event target_ref = %q, want %q", events[0].TargetRef, storage.AccountMainRef("acme"))
	}
	wantID := storage.ScheduleFireEventID("acme", "nightly", 1, "0 9 * * *", "UTC", dueAt)
	if events[0].ID != wantID {
		t.Fatalf("schedule event ID = %q, want deterministic %q", events[0].ID, wantID)
	}

	// Once auth recovers for flaky, the next tick picks up the un-advanced schedule
	// on flaky's authoritative ref.
	delete(auth.errs, "flaky")
	auth.refs["flaky"] = storage.AccountMainRef("flaky")
	if fired := engine.TickSchedules(ctx); fired != 1 {
		t.Fatalf("second TickSchedules after recovery fired = %d, want 1", fired)
	}
	events2, err := mem.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("ClaimEvents(2): %v", err)
	}
	if len(events2) != 1 || events2[0].TargetRef != storage.AccountMainRef("flaky") {
		t.Fatalf("recovered event = %+v, want refs/accounts/flaky/main", events2)
	}
}

func TestSyncFolderSchedulesPreservesAdvancedNextFireAt(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()

	dueAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "daily",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("initial SyncFolderSchedules: %v", err)
	}

	// Claim advances next_fire_at into the future.
	now := time.Now().UTC().Truncate(time.Microsecond)
	future := now.Add(24 * time.Hour)
	claimed, err := mem.Automations.ClaimDueSchedules(ctx, now, 10, func(storage.AutomationSchedule) (time.Time, error) {
		return future, nil
	})
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimDueSchedules = (%+v, %v), want 1", claimed, err)
	}

	// Projector re-syncs with unchanged cron/timezone and a stale/due NextFireAt:
	// must NOT clobber the already-advanced future next_fire_at.
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "daily",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("re-sync SyncFolderSchedules(unchanged): %v", err)
	}
	again, err := mem.Automations.ClaimDueSchedules(ctx, now.Add(time.Minute), 10, nil)
	if err != nil || len(again) != 0 {
		t.Fatalf("ClaimDueSchedules after unchanged re-sync = (%+v, %v), want 0", again, err)
	}

	// Changing cron expression updates next_fire_at and increments schedule_gen.
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "daily",
		CronExpr:     "*/15 * * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("re-sync SyncFolderSchedules(changed): %v", err)
	}
	updated, err := mem.Automations.ClaimDueSchedules(ctx, now.Add(time.Minute), 10, nil)
	if err != nil || len(updated) != 1 {
		t.Fatalf("ClaimDueSchedules after changed cron = (%+v, %v), want 1", updated, err)
	}
	if updated[0].ScheduleGen != 2 {
		t.Fatalf("ScheduleGen after cron change = %d, want 2", updated[0].ScheduleGen)
	}
}

func TestConcurrentScheduleClaimFiresOnce(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	dueAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	if err := mem.Automations.SyncFolderSchedules(ctx, "acme", "/acme", []storage.AutomationSchedule{{
		Account:      "acme",
		Folder:       "/acme",
		AutomationID: "nightly",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules: %v", err)
	}
	engine := NewEngine(Stores{
		Auth:        mem.Auth,
		Automations: mem.Automations,
	}, Options{NudgeDispatcher: func() {}})

	var wg sync.WaitGroup
	var mu sync.Mutex
	totalFired := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n := engine.TickSchedules(ctx)
			mu.Lock()
			totalFired += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	if totalFired != 1 {
		t.Fatalf("concurrent TickSchedules totalFired = %d, want 1", totalFired)
	}
}

func TestDescribeDoesNotSwallowAccountRefError(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	auth := &failingAccountRefAuth{
		RoleLookupStore: mem.Auth,
		errs: map[string]error{
			"acme": errors.New("ref lookup unavailable"),
		},
	}
	engine := NewEngine(Stores{
		Auth:        auth,
		Automations: mem.Automations,
		Repository:  mem.Repository,
	}, Options{})
	_, err := engine.describe(ctx, storage.Event{
		Kind: storage.EventSchedule,
		Data: `{"account":"acme","folder":"/acme","automation_id":"nightly"}`,
	}, storage.EventEntities{})
	if err == nil {
		t.Fatal("expected describe() to return error when AccountDefaultTargetRef fails, got nil")
	}
}

func TestDisabledRequiredCheckAlignedAcrossResolveRequiredAndCheckSkipped(t *testing.T) {
	ctx := context.Background()
	tree := mapTree{
		"/acme/svc/.gitslice/config.yaml": `
version: 1
automations:
  disabled-req:
    enabled: false
    required: true
    on: [changeset.created, changeset.updated]
    checks: [disabled-check]
    action:
      bash:
        run: echo disabled
  enabled-req:
    required: true
    on: [changeset.created, changeset.updated]
    checks: [active-check]
    action:
      bash:
        run: echo active
`,
	}
	changes := []Change{{Path: "/acme/svc/main.go", Kind: ChangeModified}}
	ref := storage.AccountMainRef("acme")

	// Resolve must skip disabled-req.
	matches, problems, err := Resolve(ctx, tree, "root", Event{
		Kind:    EventChangesetCreated,
		Account: "acme",
		Ref:     ref,
		Changes: changes,
	})
	if err != nil || len(problems) > 0 {
		t.Fatalf("Resolve err=%v problems=%+v", err, problems)
	}
	if len(matches) != 1 || matches[0].ID != "svc/enabled-req" {
		t.Fatalf("Resolve matches = %+v, want only [svc/enabled-req]", matches)
	}

	// RequiredForChanges must NOT include disabled-req's check.
	reqChecks, err := RequiredForChanges(ctx, tree, "root", "acme", ref, changes)
	if err != nil {
		t.Fatalf("RequiredForChanges: %v", err)
	}
	if len(reqChecks) != 1 || reqChecks[0] != "svc/active-check" {
		t.Fatalf("RequiredForChanges = %v, want [svc/active-check]", reqChecks)
	}

	// CheckSkipped must mark disabled-check as skipped=true, declared=true so
	// disabled definitions never leave unrunnable required check obligations.
	skipped, declared, err := CheckSkipped(ctx, tree, "root", "acme", ref, "svc/disabled-check", changes)
	if err != nil {
		t.Fatalf("CheckSkipped(disabled): %v", err)
	}
	if !skipped || !declared {
		t.Fatalf("CheckSkipped(disabled) = (skipped=%v, declared=%v), want (true, true)", skipped, declared)
	}

	// Active check must NOT be skipped.
	skipped, declared, err = CheckSkipped(ctx, tree, "root", "acme", ref, "svc/active-check", changes)
	if err != nil {
		t.Fatalf("CheckSkipped(active): %v", err)
	}
	if skipped || !declared {
		t.Fatalf("CheckSkipped(active) = (skipped=%v, declared=%v), want (false, true)", skipped, declared)
	}
}

func TestRerunWithActorProvenanceNo200LimitAndBlocksPipelineChild(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	engine := NewEngine(Stores{Automations: mem.Automations}, Options{})

	created, err := mem.Automations.CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			Account:            "acme",
			AutomationID:       "app/deploy",
			Folder:             "/acme/app",
			ConfigFile:         "/acme/app/.gitslice/config.yaml",
			Action:             ActionBash,
			EventID:            "evt_orig",
			EventKind:          EventManual,
			TriggeredBy:        "alice",
			TriggeredByKind:    "human",
			RunnerDaemonID:     "daemon_old",
			Status:             storage.AutomationRunFailed,
			Spec:               []byte(`{"name":"deploy","automation":{"action":{"kind":"bash","bash":{"run":"echo hi"}}}}`),
			Payload:            []byte(`{"id":"evt_orig","sender":{"username":"alice","kind":"human","subject_id":"subj_alice"}}`),
			IsPreview:          true,
			PreviewChangesetID: "cs_1",
			PreviewPatchsetID:  "ps_1",
		},
		{
			Account:      "acme",
			AutomationID: "app/pipe",
			Folder:       "/acme/app",
			Action:       ActionBash,
			EventID:      "arun_parent:step:1",
			EventKind:    EventManual,
			ParentRunID:  "arun_parent",
			StepIndex:    1,
			StepID:       "build",
			Status:       storage.AutomationRunFailed,
			Spec:         []byte(`{}`),
		},
	})
	if err != nil || len(created) != 2 {
		t.Fatalf("seed runs: %v", err)
	}
	var orig, child storage.AutomationRun
	for _, r := range created {
		if r.ParentRunID == "" {
			orig = r
		} else {
			child = r
		}
	}

	// Standalone pipeline child rerun must be rejected.
	if _, err := engine.RerunWithActor(ctx, child, RerunOptions{ActorSubjectID: "subj_bob", TriggeredBy: "bob", TriggeredByKind: "human"}); err == nil {
		t.Fatal("expected error rerunning standalone pipeline child run")
	}

	// Rerun records rerun_of, actual requesting principal, clears runner_daemon_id,
	// preserves preview & config_file provenance, and works well past 200 reruns.
	const totalReruns = 205
	for i := range totalReruns {
		again, err := engine.RerunWithActor(ctx, orig, RerunOptions{
			ActorSubjectID:  "subj_bob",
			TriggeredBy:     "bob",
			TriggeredByKind: "human",
		})
		if err != nil {
			t.Fatalf("rerun #%d failed: %v", i+1, err)
		}
		if again.RerunOf != orig.ID {
			t.Fatalf("rerun #%d RerunOf = %q, want %q", i+1, again.RerunOf, orig.ID)
		}
		if again.TriggeredBy != "bob" || again.TriggeredByKind != "human" {
			t.Fatalf("rerun #%d actor = (%q, %q), want (bob, human)", i+1, again.TriggeredBy, again.TriggeredByKind)
		}
		if again.RunnerDaemonID != "" {
			t.Fatalf("rerun #%d RunnerDaemonID = %q, want empty", i+1, again.RunnerDaemonID)
		}
		if !again.IsPreview || again.ConfigFile != "/acme/app/.gitslice/config.yaml" {
			t.Fatalf("rerun #%d lost provenance: is_preview=%v config_file=%q", i+1, again.IsPreview, again.ConfigFile)
		}
		if fmt.Sprintf("%s", again.EventID) == orig.EventID {
			t.Fatalf("rerun #%d reused original event_id", i+1)
		}
	}
}
