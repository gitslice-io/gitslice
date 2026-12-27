package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func TestMigration0114Stage1HardeningValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	pg := findMigration(loadMigrationsFor(defaultDialect), "0114_stage1_automation_hardening.sql")
	pgSQL := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"schedule_gen",
		"config_file",
		"runner_daemon_id",
		"rerun_of",
		"is_preview",
		"preview_changeset_id",
		"preview_patchset_id",
		"check_runs",
	} {
		if !strings.Contains(pgSQL, want) {
			t.Fatalf("postgres 0114 migration missing %q:\n%s", want, pgSQL)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0114_stage1_automation_hardening.sql")
	mySQL := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"schedule_gen",
		"config_file",
		"runner_daemon_id",
		"rerun_of",
		"is_preview",
		"preview_changeset_id",
		"preview_patchset_id",
		"check_runs",
	} {
		if !strings.Contains(mySQL, want) {
			t.Fatalf("mysql 0114 migration missing %q:\n%s", want, mySQL)
		}
	}
	for i, stmt := range my.statements {
		upper := strings.ToUpper(stmt)
		if strings.Contains(upper, "IF NOT EXISTS") {
			t.Fatalf("mysql 0114 statement %d uses unsupported IF NOT EXISTS: %s", i, stmt)
		}
	}
}

func TestSyncScheduleUpsertSQLOrderSafeForPostgresAndMySQL(t *testing.T) {
	pgSQL := syncScheduleUpsertSQL(defaultDialect)
	if !strings.Contains(pgSQL, "on conflict (account, automation_id) do update set") {
		t.Fatalf("postgres upsert missing conflict clause:\n%s", pgSQL)
	}
	if !strings.Contains(pgSQL, "automation_schedules.next_fire_at") || !strings.Contains(pgSQL, "automation_schedules.schedule_gen + 1") {
		t.Fatalf("postgres upsert missing conditional next_fire_at/schedule_gen:\n%s", pgSQL)
	}

	mySQL := syncScheduleUpsertSQL(mysqlDialect)
	if !strings.Contains(mySQL, "on duplicate key update") {
		t.Fatalf("mysql upsert missing on duplicate key update:\n%s", mySQL)
	}
	// MySQL evaluates ON DUPLICATE KEY UPDATE left-to-right: next_fire_at and
	// schedule_gen MUST be updated before cron_expr and timezone are overwritten.
	updateBody := mySQL[strings.Index(mySQL, "on duplicate key update"):]
	nextFireIdx := strings.Index(updateBody, "next_fire_at = case")
	genIdx := strings.Index(updateBody, "schedule_gen = case")
	cronAssignIdx := strings.Index(updateBody, "cron_expr = values(cron_expr),")
	tzAssignIdx := strings.Index(updateBody, "timezone = values(timezone),")
	if nextFireIdx < 0 || genIdx < 0 || cronAssignIdx < 0 || tzAssignIdx < 0 {
		t.Fatalf("mysql upsert missing expected assignments:\n%s", updateBody)
	}
	if nextFireIdx >= cronAssignIdx || nextFireIdx >= tzAssignIdx || genIdx >= cronAssignIdx || genIdx >= tzAssignIdx {
		t.Fatalf("mysql upsert assigns cron_expr/timezone before conditional next_fire_at/schedule_gen:\n%s", updateBody)
	}
}

func TestPostgresTransactionalScheduleClaimAndNonClobberingSync(t *testing.T) {
	ctx, store, _ := newPostgresTestStoreWithObjects(t)

	account := "schedstage1"
	dueAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	if err := store.Automations().SyncFolderSchedules(ctx, account, "/"+account, []storage.AutomationSchedule{{
		Account:      account,
		Folder:       "/" + account,
		AutomationID: "nightly",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("SyncFolderSchedules: %v", err)
	}

	// 1. Failing event build leaves schedule unclaimed (no lost run).
	now := time.Now().UTC().Truncate(time.Microsecond)
	emitted, err := store.Automations().ClaimDueSchedulesWithEvents(ctx, now, 10,
		func(storage.AutomationSchedule) (time.Time, error) { return now.Add(time.Hour), nil },
		func(context.Context, storage.AutomationSchedule) (*storage.Event, error) {
			return nil, errors.New("simulated ref resolution error")
		},
	)
	if err != nil || len(emitted) != 0 {
		t.Fatalf("ClaimDueSchedulesWithEvents(err) = (%+v, %v), want empty, nil", emitted, err)
	}

	// 2. Concurrent claimers fire exactly once and persist the event atomically.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var claimed []storage.Event
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			evs, cerr := store.Automations().ClaimDueSchedulesWithEvents(ctx, now, 10,
				func(storage.AutomationSchedule) (time.Time, error) { return now.Add(time.Hour), nil },
				func(_ context.Context, sc storage.AutomationSchedule) (*storage.Event, error) {
					return &storage.Event{
						ID:             storage.ScheduleFireEventID(sc.Account, sc.AutomationID, sc.ScheduleGen, sc.CronExpr, sc.Timezone, sc.NextFireAt),
						Kind:           storage.EventSchedule,
						TargetRef:      storage.AccountMainRef(sc.Account),
						ActorSubjectID: "system:schedule",
						Data:           `{"account":"schedstage1"}`,
					}, nil
				},
			)
			if cerr != nil {
				t.Errorf("concurrent ClaimDueSchedulesWithEvents: %v", cerr)
				return
			}
			mu.Lock()
			claimed = append(claimed, evs...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(claimed) != 1 {
		t.Fatalf("concurrent claims emitted %d events, want 1", len(claimed))
	}

	// 3. Re-syncing unchanged cron/timezone with stale NextFireAt must NOT clobber next_fire_at.
	if err := store.Automations().SyncFolderSchedules(ctx, account, "/"+account, []storage.AutomationSchedule{{
		Account:      account,
		Folder:       "/" + account,
		AutomationID: "nightly",
		CronExpr:     "0 9 * * *",
		Timezone:     "UTC",
		NextFireAt:   dueAt,
	}}); err != nil {
		t.Fatalf("re-sync unchanged: %v", err)
	}
	afterSync, err := store.Automations().ClaimDueSchedules(ctx, now.Add(time.Minute), 10, nil)
	if err != nil || len(afterSync) != 0 {
		t.Fatalf("ClaimDueSchedules after unchanged re-sync = (%+v, %v), want 0", afterSync, err)
	}
}
