package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func (s *AutomationStore) SyncFolderSchedules(ctx context.Context, account, folder string, schedules []storage.AutomationSchedule) error {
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
		type existingRow struct {
			cronExpr   string
			timezone   string
			nextFireAt time.Time
		}
		existing := map[string]existingRow{}
		rows, err := tx.QueryContext(ctx, `
			select automation_id, cron_expr, timezone, next_fire_at
			from automation_schedules
			where account = $1 and folder = $2
		`, account, folder)
		if err != nil {
			return struct{}{}, err
		}
		for rows.Next() {
			var id, expr, tz string
			var nextFire time.Time
			if err := rows.Scan(&id, &expr, &tz, &nextFire); err != nil {
				_ = rows.Close()
				return struct{}{}, err
			}
			existing[id] = existingRow{cronExpr: expr, timezone: tz, nextFireAt: nextFire}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return struct{}{}, err
		}
		_ = rows.Close()

		keep := map[string]bool{}
		upsert := upsertDoUpdateValuesSQL(
			d,
			"automation_schedules",
			[]string{"account", "folder", "automation_id", "cron_expr", "timezone", "next_fire_at", "definition_commit_id", "updated_at"},
			[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8"},
			[]string{"account", "automation_id"},
			[]string{"folder", "cron_expr", "timezone", "next_fire_at", "definition_commit_id", "updated_at"},
			nil,
		)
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
			nextFire := sc.NextFireAt.UTC()
			if prev, ok := existing[id]; ok && prev.cronExpr == sc.CronExpr && prev.timezone == tz && !prev.nextFireAt.IsZero() {
				nextFire = prev.nextFireAt.UTC()
			}
			if _, err := tx.ExecContext(ctx, upsert, account, folder, id, sc.CronExpr, tz, nextFire, sc.DefinitionCommitID, now); err != nil {
				return struct{}{}, err
			}
		}
		for id := range existing {
			if keep[id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				delete from automation_schedules where account = $1 and folder = $2 and automation_id = $3
			`, account, folder, id); err != nil {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	return err
}

func (s *AutomationStore) ClaimDueSchedules(ctx context.Context, now time.Time, limit int, nextFireFn func(storage.AutomationSchedule) (time.Time, error)) ([]storage.AutomationSchedule, error) {
	if limit <= 0 {
		limit = 50
	}
	now = now.UTC()
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]storage.AutomationSchedule, error) {
		rows, err := tx.QueryContext(ctx, `
			select account, folder, automation_id, cron_expr, timezone, next_fire_at, last_fired_at, definition_commit_id, updated_at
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
			if err := rows.Scan(&sc.Account, &sc.Folder, &sc.AutomationID, &sc.CronExpr, &sc.Timezone, &sc.NextFireAt, &lastFired, &sc.DefinitionCommitID, &sc.UpdatedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if lastFired.Valid {
				sc.LastFiredAt = lastFired.Time.UTC()
			}
			sc.NextFireAt = sc.NextFireAt.UTC()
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
		for i := range due {
			nextFire := now.Add(15 * time.Minute)
			if nextFireFn != nil {
				if computed, cerr := nextFireFn(due[i]); cerr == nil && computed.After(now) {
					nextFire = computed.UTC()
				}
			}
			if _, err := tx.ExecContext(ctx, `
				update automation_schedules
				set last_fired_at = $1, next_fire_at = $2, updated_at = $1
				where account = $3 and automation_id = $4
			`, now, nextFire, due[i].Account, due[i].AutomationID); err != nil {
				return nil, err
			}
			due[i].LastFiredAt = now
		}
		return due, nil
	})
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
		rows, err := tx.QueryContext(ctx, `
			select automation_id from inbound_webhooks where account = $1 and folder = $2
		`, account, folder)
		if err != nil {
			return struct{}{}, err
		}
		existing := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return struct{}{}, err
			}
			existing[id] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return struct{}{}, err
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
				return struct{}{}, err
			}
		}
		for id := range existing {
			if keep[id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				delete from inbound_webhooks where account = $1 and folder = $2 and automation_id = $3
			`, account, folder, id); err != nil {
				return struct{}{}, err
			}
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
			order by account asc, folder asc
		`, account, account)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			select account, folder from automation_schedules
			union
			select account, folder from inbound_webhooks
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
