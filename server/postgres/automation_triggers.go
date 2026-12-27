package postgres

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func syncScheduleUpsertSQL(d sqldb.Dialect) string {
	d = dialectOrDefault(d)
	if isMySQLDialect(d) {
		// MySQL evaluates ON DUPLICATE KEY UPDATE assignments left-to-right:
		// next_fire_at and schedule_gen MUST be evaluated before cron_expr and
		// timezone are overwritten so unchanged schedules preserve their
		// current next_fire_at even under concurrent claims.
		return `
			insert into automation_schedules(
				account, folder, automation_id, cron_expr, timezone, next_fire_at, definition_commit_id, schedule_gen, updated_at
			) values ($1, $2, $3, $4, $5, $6, $7, 1, $8)
			on duplicate key update
				folder = values(folder),
				next_fire_at = case
					when cron_expr = values(cron_expr) and timezone = values(timezone)
					then next_fire_at
					else values(next_fire_at)
				end,
				schedule_gen = case
					when cron_expr = values(cron_expr) and timezone = values(timezone)
					then schedule_gen
					else schedule_gen + 1
				end,
				cron_expr = values(cron_expr),
				timezone = values(timezone),
				definition_commit_id = values(definition_commit_id),
				updated_at = values(updated_at)
		`
	}
	return `
		insert into automation_schedules(
			account, folder, automation_id, cron_expr, timezone, next_fire_at, definition_commit_id, schedule_gen, updated_at
		) values ($1, $2, $3, $4, $5, $6, $7, 1, $8)
		on conflict (account, automation_id) do update set
			folder = excluded.folder,
			next_fire_at = case
				when automation_schedules.cron_expr = excluded.cron_expr and automation_schedules.timezone = excluded.timezone
				then automation_schedules.next_fire_at
				else excluded.next_fire_at
			end,
			schedule_gen = case
				when automation_schedules.cron_expr = excluded.cron_expr and automation_schedules.timezone = excluded.timezone
				then automation_schedules.schedule_gen
				else automation_schedules.schedule_gen + 1
			end,
			cron_expr = excluded.cron_expr,
			timezone = excluded.timezone,
			definition_commit_id = excluded.definition_commit_id,
			updated_at = excluded.updated_at
	`
}

func syncFolderSchedulesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, account, folder string, schedules []storage.AutomationSchedule, now time.Time) error {
	existing := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `
		select automation_id
		from automation_schedules
		where account = $1 and folder = $2
		order by automation_id asc
		for update
	`, account, folder)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		existing[id] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	keep := map[string]bool{}
	upsert := syncScheduleUpsertSQL(d)
	for _, sc := range schedules {
		id := strings.TrimSpace(sc.AutomationID)
		if id == "" {
			continue
		}
		keep[id] = true
		tz := strings.TrimSpace(sc.Timezone)
		if tz == "" {
			tz = "UTC"
		}
		nextFire := sc.NextFireAt.UTC().Truncate(time.Microsecond)
		if _, err := tx.ExecContext(ctx, upsert, account, folder, id, sc.CronExpr, tz, nextFire, sc.DefinitionCommitID, now); err != nil {
			return err
		}
	}
	for id := range existing {
		if keep[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			delete from automation_schedules where account = $1 and folder = $2 and automation_id = $3
		`, account, folder, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *AutomationStore) SyncFolderSchedules(ctx context.Context, account, folder string, schedules []storage.AutomationSchedule) error {
	account = strings.TrimSpace(account)
	folder = strings.TrimSpace(folder)
	if account == "" || folder == "" {
		return nil
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	d := dialectForDB(s.db)
	_, err := inTx(ctx, s.db, func(tx *sql.Tx) (struct{}, error) {
		if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, account); err != nil {
			return struct{}{}, err
		}
		if err := syncFolderSchedulesTx(ctx, tx, d, account, folder, schedules, now); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	return err
}

func (s *AutomationStore) ClaimDueSchedules(ctx context.Context, now time.Time, limit int, nextFireFn func(storage.AutomationSchedule) (time.Time, error)) ([]storage.AutomationSchedule, error) {
	if limit <= 0 {
		limit = 50
	}
	now = now.UTC().Truncate(time.Microsecond)
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]storage.AutomationSchedule, error) {
		rows, err := tx.QueryContext(ctx, `
			select account, folder, automation_id, cron_expr, timezone, next_fire_at, last_fired_at, definition_commit_id, schedule_gen, updated_at
			from automation_schedules
			where next_fire_at <= $1
			order by next_fire_at asc
			limit $2
			for update skip locked
		`, now, limit)
		if err != nil {
			return nil, err
		}
		var due []storage.AutomationSchedule
		for rows.Next() {
			var sc storage.AutomationSchedule
			var lastFired sql.NullTime
			if err := rows.Scan(&sc.Account, &sc.Folder, &sc.AutomationID, &sc.CronExpr, &sc.Timezone, &sc.NextFireAt, &lastFired, &sc.DefinitionCommitID, &sc.ScheduleGen, &sc.UpdatedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if lastFired.Valid {
				sc.LastFiredAt = lastFired.Time.UTC()
			}
			sc.NextFireAt = sc.NextFireAt.UTC().Truncate(time.Microsecond)
			if sc.ScheduleGen <= 0 {
				sc.ScheduleGen = 1
			}
			due = append(due, sc)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if len(due) == 0 {
			return nil, nil
		}
		claimed := make([]storage.AutomationSchedule, 0, len(due))
		for i := range due {
			nextFire := now.Add(15 * time.Minute).UTC().Truncate(time.Microsecond)
			if nextFireFn != nil {
				if computed, cerr := nextFireFn(due[i]); cerr == nil && computed.After(now) {
					nextFire = computed.UTC().Truncate(time.Microsecond)
				}
			}
			res, err := tx.ExecContext(ctx, `
				update automation_schedules
				set last_fired_at = $1, next_fire_at = $2, updated_at = $1
				where account = $3 and automation_id = $4
				  and next_fire_at = $5 and schedule_gen = $6
			`, now, nextFire, due[i].Account, due[i].AutomationID, due[i].NextFireAt, due[i].ScheduleGen)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			due[i].LastFiredAt = now
			claimed = append(claimed, due[i])
		}
		return claimed, nil
	})
}

func (s *AutomationStore) ClaimDueSchedulesWithEvents(
	ctx context.Context,
	now time.Time,
	limit int,
	nextFireFn func(storage.AutomationSchedule) (time.Time, error),
	buildEventFn func(ctx context.Context, sc storage.AutomationSchedule) (*storage.Event, error),
) ([]storage.Event, error) {
	if limit <= 0 {
		limit = 50
	}
	now = now.UTC().Truncate(time.Microsecond)
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]storage.Event, error) {
		rows, err := tx.QueryContext(ctx, `
			select account, folder, automation_id, cron_expr, timezone, next_fire_at, last_fired_at, definition_commit_id, schedule_gen, updated_at
			from automation_schedules
			where next_fire_at <= $1
			order by next_fire_at asc
			limit $2
			for update skip locked
		`, now, limit)
		if err != nil {
			return nil, err
		}
		var due []storage.AutomationSchedule
		for rows.Next() {
			var sc storage.AutomationSchedule
			var lastFired sql.NullTime
			if err := rows.Scan(&sc.Account, &sc.Folder, &sc.AutomationID, &sc.CronExpr, &sc.Timezone, &sc.NextFireAt, &lastFired, &sc.DefinitionCommitID, &sc.ScheduleGen, &sc.UpdatedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if lastFired.Valid {
				sc.LastFiredAt = lastFired.Time.UTC()
			}
			sc.NextFireAt = sc.NextFireAt.UTC().Truncate(time.Microsecond)
			if sc.ScheduleGen <= 0 {
				sc.ScheduleGen = 1
			}
			due = append(due, sc)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
		if len(due) == 0 {
			return nil, nil
		}
		emitted := make([]storage.Event, 0, len(due))
		for i := range due {
			sc := due[i]
			if buildEventFn == nil {
				continue
			}
			ev, berr := buildEventFn(ctx, sc)
			if berr != nil {
				slog.WarnContext(ctx, "skip schedule claim due to event build error", "account", sc.Account, "automation", sc.AutomationID, "error", berr)
				continue
			}
			if ev == nil {
				continue
			}
			if ev.ID == "" {
				ev.ID = storage.ScheduleFireEventID(sc.Account, sc.AutomationID, sc.ScheduleGen, sc.CronExpr, sc.Timezone, sc.NextFireAt)
			}
			nextFire := now.Add(15 * time.Minute).UTC().Truncate(time.Microsecond)
			if nextFireFn != nil {
				if computed, cerr := nextFireFn(sc); cerr == nil && computed.After(now) {
					nextFire = computed.UTC().Truncate(time.Microsecond)
				}
			}
			// Conditional advancement on expected next_fire_at + schedule_gen
			// survives concurrent claimers even under TiDB SKIP LOCKED quirk #69720.
			res, err := tx.ExecContext(ctx, `
				update automation_schedules
				set last_fired_at = $1, next_fire_at = $2, updated_at = $1
				where account = $3 and automation_id = $4
				  and next_fire_at = $5 and schedule_gen = $6
			`, now, nextFire, sc.Account, sc.AutomationID, sc.NextFireAt, sc.ScheduleGen)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				continue
			}
			insertedEv, inserted, err := appendEventIdempotentTx(ctx, s.db, tx, *ev)
			if err != nil {
				return nil, err
			}
			if inserted && insertedEv != nil {
				emitted = append(emitted, *insertedEv)
			}
		}
		return emitted, nil
	})
}

func syncFolderInboundWebhooksTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, account, folder string, webhooks []storage.InboundWebhook, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `
		select automation_id from inbound_webhooks where account = $1 and folder = $2
	`, account, folder)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		existing[id] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	keep := map[string]bool{}
	upsert := upsertDoUpdateValuesSQL(
		d,
		"inbound_webhooks",
		[]string{"account", "folder", "automation_id", "secret_name", "signature_header", "signature_scheme", "definition_commit_id", "updated_at"},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8"},
		[]string{"account", "automation_id"},
		[]string{"folder", "secret_name", "signature_header", "signature_scheme", "definition_commit_id", "updated_at"},
		nil,
	)
	for _, wh := range webhooks {
		id := strings.TrimSpace(wh.AutomationID)
		if id == "" {
			continue
		}
		keep[id] = true
		if _, err := tx.ExecContext(ctx, upsert, account, folder, id, wh.SecretName, wh.SignatureHeader, wh.SignatureScheme, wh.DefinitionCommitID, now); err != nil {
			return err
		}
	}
	for id := range existing {
		if keep[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			delete from inbound_webhooks where account = $1 and folder = $2 and automation_id = $3
		`, account, folder, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *AutomationStore) SyncFolderInboundWebhooks(ctx context.Context, account, folder string, webhooks []storage.InboundWebhook) error {
	account = strings.TrimSpace(account)
	folder = strings.TrimSpace(folder)
	if account == "" || folder == "" {
		return nil
	}
	now := time.Now().UTC()
	d := dialectForDB(s.db)
	_, err := inTx(ctx, s.db, func(tx *sql.Tx) (struct{}, error) {
		if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, account); err != nil {
			return struct{}{}, err
		}
		if err := syncFolderInboundWebhooksTx(ctx, tx, d, account, folder, webhooks, now); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
	return err
}

func (s *AutomationStore) GetInboundWebhook(ctx context.Context, account, automationID string) (*storage.InboundWebhook, error) {
	var wh storage.InboundWebhook
	err := s.db.QueryRowContext(ctx, `
		select account, folder, automation_id, secret_name, signature_header, signature_scheme, definition_commit_id, updated_at
		from inbound_webhooks
		where account = $1 and automation_id = $2
	`, strings.TrimSpace(account), strings.TrimSpace(automationID)).Scan(
		&wh.Account, &wh.Folder, &wh.AutomationID, &wh.SecretName, &wh.SignatureHeader, &wh.SignatureScheme, &wh.DefinitionCommitID, &wh.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &wh, nil
}

func (s *AutomationStore) ListTriggerFolders(ctx context.Context, account string) ([]storage.TriggerFolder, error) {
	account = strings.TrimSpace(account)
	var (
		rows *sql.Rows
		err  error
	)
	if account != "" {
		rows, err = s.db.QueryContext(ctx, `
			select account, folder from automation_schedules where account = $1
			union
			select account, folder from inbound_webhooks where account = $2
			union
			select account, folder from automation_definitions where account = $3
			union
			select account, folder from automation_definition_problems where account = $4
			order by account asc, folder asc
		`, account, account, account, account)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			select account, folder from automation_schedules
			union
			select account, folder from inbound_webhooks
			union
			select account, folder from automation_definitions
			union
			select account, folder from automation_definition_problems
			order by account asc, folder asc
		`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.TriggerFolder
	for rows.Next() {
		var tf storage.TriggerFolder
		if err := rows.Scan(&tf.Account, &tf.Folder); err != nil {
			return nil, err
		}
		out = append(out, tf)
	}
	return out, rows.Err()
}
