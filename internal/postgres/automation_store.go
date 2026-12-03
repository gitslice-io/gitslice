package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/storage"
)

// AutomationStore keeps automation runs (design/34_automations.md).
type AutomationStore struct {
	db *sql.DB
}

const automationRunColumns = `automation_runs.id, accounts.slug, automation_runs.automation_id, automation_runs.folder, automation_runs.action,
	automation_runs.event_id, automation_runs.event_kind, automation_runs.triggered_by, automation_runs.triggered_by_kind,
	automation_runs.changeset_id, automation_runs.patchset_id, automation_runs.commit_id,
	automation_runs.target_ref, automation_runs.definition_commit_id, automation_runs.spec, automation_runs.payload, automation_runs.state,
	automation_runs.status, automation_runs.attempt, automation_runs.max_attempts, automation_runs.error, automation_runs.response_status,
	automation_runs.lease_until, automation_runs.next_attempt_at, automation_runs.deadline, automation_runs.created_at,
	automation_runs.started_at, automation_runs.finished_at, automation_runs.updated_at,
	automation_runs.concurrency_group, automation_runs.details_url,
	automation_runs.template_id, automation_runs.template_commit_id,
	automation_runs.parent_run_id, automation_runs.step_index, automation_runs.step_id, automation_runs.outputs,
	automation_runs.runs_on`

const automationRunFrom = ` from automation_runs join accounts on accounts.id = automation_runs.account_id `

func scanAutomationRun(row scanner) (*storage.AutomationRun, error) {
	var run storage.AutomationRun
	var state, outputsRaw []byte
	var lease, started, finished, deadline sql.NullTime
	if err := row.Scan(&run.ID, &run.Account, &run.AutomationID, &run.Folder, &run.Action,
		&run.EventID, &run.EventKind, &run.TriggeredBy, &run.TriggeredByKind,
		&run.ChangesetID, &run.PatchsetID, &run.CommitID,
		&run.TargetRef, &run.DefinitionCommitID, &run.Spec, &run.Payload, &state,
		&run.Status, &run.Attempt, &run.MaxAttempts, &run.Error, &run.ResponseStatus,
		&lease, &run.NextAttemptAt, &deadline, &run.CreatedAt,
		&started, &finished, &run.UpdatedAt,
		&run.ConcurrencyGroup, &run.DetailsURL,
		&run.TemplateID, &run.TemplateCommitID,
		&run.ParentRunID, &run.StepIndex, &run.StepID, &outputsRaw,
		&run.RunsOn); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	run.State = state
	run.LeaseUntil = lease.Time
	run.StartedAt = started.Time
	run.FinishedAt = finished.Time
	run.Deadline = deadline.Time
	if len(outputsRaw) > 0 {
		var parsed map[string]string
		if err := json.Unmarshal(outputsRaw, &parsed); err == nil && len(parsed) > 0 {
			run.Outputs = parsed
		}
	}
	return &run, nil
}

func (s *AutomationStore) queryRuns(ctx context.Context, q dbtx, query string, args ...any) ([]storage.AutomationRun, error) {
	return querySlice(ctx, q, func(rows *sql.Rows) (storage.AutomationRun, error) {
		run, err := scanAutomationRun(rows)
		if err != nil {
			return storage.AutomationRun{}, err
		}
		return *run, nil
	}, query, args...)
}

func (s *AutomationStore) CreateAutomationRuns(ctx context.Context, runs []storage.AutomationRun) ([]storage.AutomationRun, error) {
	if len(runs) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var ids []string
	for _, run := range runs {
		id := run.ID
		if id == "" {
			if id, err = objectid.RandomID("arun"); err != nil {
				return nil, err
			}
		}
		status := run.Status
		if status == "" {
			status = storage.AutomationRunQueued
		}
		maxAttempts := run.MaxAttempts
		if maxAttempts < 1 {
			maxAttempts = 1
		}
		var state any
		if len(run.State) > 0 {
			state = run.State
		}
		var outputsJSON []byte
		if len(run.Outputs) > 0 {
			outputsJSON, _ = json.Marshal(run.Outputs)
		}
		res, err := tx.ExecContext(ctx, `
			insert into automation_runs(id, account_id, automation_id, folder, action, event_id, event_kind, triggered_by, triggered_by_kind,
				changeset_id, patchset_id, commit_id, target_ref, definition_commit_id, spec, payload, state, status, max_attempts, error, finished_at,
				concurrency_group, details_url, template_id, template_commit_id, parent_run_id, step_index, step_id, outputs, runs_on)
			select $1, accounts.id, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
				case when $18 in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out') then now() end,
				$21, $22, $23, $24, $25, $26, $27, $28, $29
			from accounts where accounts.slug = $2
			on conflict (account_id, automation_id, event_id) do nothing
		`, id, run.Account, run.AutomationID, run.Folder, run.Action, run.EventID, run.EventKind, run.TriggeredBy, run.TriggeredByKind,
			run.ChangesetID, run.PatchsetID, run.CommitID, run.TargetRef, run.DefinitionCommitID, jsonOrEmpty(run.Spec), jsonOrEmpty(run.Payload), state, status, maxAttempts, run.Error,
			run.ConcurrencyGroup, run.DetailsURL, run.TemplateID, run.TemplateCommitID, run.ParentRunID, run.StepIndex, run.StepID, jsonOrEmpty(outputsJSON), run.RunsOn)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			ids = append(ids, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id = any($1) order by automation_runs.automation_id`, ids)
}

func jsonOrEmpty(data []byte) []byte {
	if len(data) == 0 {
		return []byte("{}")
	}
	return data
}

func (s *AutomationStore) GetAutomationRun(ctx context.Context, id string) (*storage.AutomationRun, error) {
	return scanAutomationRun(s.db.QueryRowContext(ctx, `select `+automationRunColumns+automationRunFrom+`where automation_runs.id = $1`, strings.TrimSpace(id)))
}

func (s *AutomationStore) ListAutomationRuns(ctx context.Context, f storage.AutomationRunFilter) ([]storage.AutomationRun, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if f.ParentRunID != "" {
		return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
			where automation_runs.parent_run_id = $1
			order by automation_runs.step_index asc, automation_runs.created_at asc, automation_runs.id asc
			limit $2`, f.ParentRunID, limit)
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where automation_runs.parent_run_id = ''
		  and ($1 = '' or accounts.slug = $1)
		  and ($2 = '' or automation_runs.automation_id = $2)
		  and ($3 = '' or automation_runs.changeset_id = $3)
		order by automation_runs.created_at desc, automation_runs.id desc
		limit $4`, f.Account, f.AutomationID, f.ChangesetID, limit)
}

func (s *AutomationStore) ClaimAutomationRun(ctx context.Context, id string, lease time.Duration) (*storage.AutomationRun, error) {
	now := time.Now().UTC()
	leaseUntil := now.Add(lease)
	row := s.db.QueryRowContext(ctx, `
		with claimed as (
			update automation_runs
			set status = 'running', attempt = attempt + 1, lease_until = $2,
			    started_at = coalesce(started_at, $3), error = '', updated_at = $3
			where id = $1 and status = 'queued'
			returning *
		)
		select `+strings.ReplaceAll(automationRunColumns, "automation_runs.", "claimed.")+`
		from claimed join accounts on accounts.id = claimed.account_id
	`, strings.TrimSpace(id), leaseUntil, now)
	run, err := scanAutomationRun(row)
	if errors.Is(err, storage.ErrNotFound) {
		if _, getErr := s.GetAutomationRun(ctx, id); getErr != nil {
			return nil, getErr
		}
		return nil, storage.ErrConflict
	}
	return run, err
}

func (s *AutomationStore) ExtendAutomationRunLease(ctx context.Context, id string, lease time.Duration) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `
		update automation_runs set lease_until = $2, updated_at = $3
		where id = $1 and status = 'running'
	`, strings.TrimSpace(id), now.Add(lease), now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrConflict
	}
	return nil
}

func (s *AutomationStore) UpdateAutomationRun(ctx context.Context, id string, from []string, u storage.AutomationRunUpdate) (*storage.AutomationRun, error) {
	var next, deadline, leaseUntil any
	if !u.NextAttemptAt.IsZero() {
		next = u.NextAttemptAt
	}
	if !u.Deadline.IsZero() {
		deadline = u.Deadline
	}
	if !u.LeaseUntil.IsZero() {
		leaseUntil = u.LeaseUntil
	}
	row := s.db.QueryRowContext(ctx, `
		with updated as (
			update automation_runs
			set status = $3,
			    error = $4,
			    response_status = case when $5 <> 0 then $5 else response_status end,
			    next_attempt_at = coalesce($6, next_attempt_at),
			    deadline = coalesce($7, deadline),
			    lease_until = case when $3 = 'running' then coalesce($8, lease_until) end,
			    finished_at = case when $3 in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out') then now() end,
			    updated_at = now()
			where id = $1 and status = any($2)
			returning *
		)
		select `+strings.ReplaceAll(automationRunColumns, "automation_runs.", "updated.")+`
		from updated join accounts on accounts.id = updated.account_id
	`, strings.TrimSpace(id), from, u.Status, u.Error, u.ResponseStatus, next, deadline, leaseUntil)
	run, err := scanAutomationRun(row)
	if errors.Is(err, storage.ErrNotFound) {
		if _, getErr := s.GetAutomationRun(ctx, id); getErr != nil {
			return nil, getErr
		}
		return nil, storage.ErrConflict
	}
	return run, err
}

func (s *AutomationStore) ClaimDueAutomationRuns(ctx context.Context, limit int, hold time.Duration) ([]storage.AutomationRun, error) {
	now := time.Now().UTC()
	holdUntil := now.Add(hold)
	return s.queryRuns(ctx, s.db, `
		with due as (
			select id from automation_runs
			where status = 'queued' and runs_on = '' and next_attempt_at <= $3
			order by next_attempt_at, created_at
			limit $1
			for update skip locked
		), held as (
			update automation_runs set next_attempt_at = $2, updated_at = $3
			where id in (select id from due)
			returning *
		)
		select `+strings.ReplaceAll(automationRunColumns, "automation_runs.", "held.")+`
		from held join accounts on accounts.id = held.account_id
		order by held.created_at`, limit, holdUntil, now)
}

func (s *AutomationStore) ExpiredAutomationRuns(ctx context.Context, limit int) ([]storage.AutomationRun, error) {
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where (automation_runs.status = 'running' and (automation_runs.lease_until is null or automation_runs.lease_until < now()))
		   or (automation_runs.status = 'waiting' and automation_runs.deadline < now())
		order by automation_runs.updated_at
		limit $1`, limit)
}

func (s *AutomationStore) WaitingPipelineRuns(ctx context.Context, limit int) ([]storage.AutomationRun, error) {
	if limit <= 0 {
		limit = 50
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where automation_runs.status = 'waiting'
		  and automation_runs.action = 'steps'
		  and (automation_runs.deadline is null or automation_runs.deadline >= now())
		order by automation_runs.updated_at
		limit $1`, limit)
}

func (s *AutomationStore) OpenAutomationRuns(ctx context.Context, account, automationID, changesetID string) ([]storage.AutomationRun, error) {
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where accounts.slug = $1 and automation_runs.automation_id = $2
		  and ($3 = '' or automation_runs.changeset_id = $3)
		  and automation_runs.status in ('queued', 'running', 'waiting')
		order by automation_runs.created_at`, account, automationID, changesetID)
}

func (s *AutomationStore) OpenAutomationRunsInGroup(ctx context.Context, account, group string) ([]storage.AutomationRun, error) {
	if group == "" {
		return nil, nil
	}
	return s.queryRuns(ctx, s.db, `select `+automationRunColumns+automationRunFrom+`
		where accounts.slug = $1 and automation_runs.concurrency_group = $2
		  and automation_runs.status in ('queued', 'running', 'waiting')
		order by automation_runs.created_at`, account, group)
}

func (s *AutomationStore) SetAutomationRunDetailsURL(ctx context.Context, id, url string) error {
	res, err := s.db.ExecContext(ctx, `
		update automation_runs set details_url = $2, updated_at = now()
		where id = $1 and status in ('queued', 'running', 'waiting')
	`, strings.TrimSpace(id), url)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrConflict
	}
	return nil
}

func (s *AutomationStore) SetAutomationRunOutput(ctx context.Context, id, key, value string) error {
	runID := strings.TrimSpace(id)
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var rawOutputs []byte
		err := tx.QueryRowContext(ctx, `
			select coalesce(outputs, '{}'::jsonb)
			from automation_runs
			where id = $1 and status in ('queued', 'running', 'waiting')
			for update
		`, runID).Scan(&rawOutputs)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrConflict
		}
		if err != nil {
			return err
		}
		outputs := map[string]string{}
		if len(rawOutputs) > 0 {
			if err := json.Unmarshal(rawOutputs, &outputs); err != nil {
				return err
			}
		}
		if outputs == nil {
			outputs = map[string]string{}
		}
		outputs[key] = value
		encoded, err := json.Marshal(outputs)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			update automation_runs
			set outputs = $2, updated_at = $3
			where id = $1
		`, runID, encoded, time.Now().UTC())
		return err
	})
}

func (s *AutomationStore) CountActiveAutomationRuns(ctx context.Context, account string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		select count(*) from automation_runs join accounts on accounts.id = automation_runs.account_id
		where accounts.slug = $1 and automation_runs.status in ('running', 'waiting')
	`, account).Scan(&n)
	return n, err
}

func (s *AutomationStore) CountActiveAutomationRunsByAction(ctx context.Context, account, action string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		select count(*) from automation_runs join accounts on accounts.id = automation_runs.account_id
		where accounts.slug = $1 and automation_runs.action = $2 and automation_runs.status in ('running', 'waiting')
	`, account, action).Scan(&n)
	return n, err
}

func (s *AutomationStore) SetAutomationRunState(ctx context.Context, id string, state []byte) error {
	var value any
	if len(state) > 0 {
		value = state
	}
	res, err := s.db.ExecContext(ctx, `
		update automation_runs set state = $2, updated_at = now()
		where id = $1 and status in ('queued', 'running', 'waiting')
	`, strings.TrimSpace(id), value)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrConflict
	}
	return nil
}

func (s *AutomationStore) AppendAutomationRunLog(ctx context.Context, id, stream, chunk string) (int64, error) {
	id = strings.TrimSpace(id)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	defer tx.Rollback()

	var lockedID string
	if err := tx.QueryRowContext(ctx, `
		select id from automation_runs where id = $1 `+rowLockNoKeyUpdate(), id).Scan(&lockedID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("append automation run log: %w", storage.ErrNotFound)
		}
		return 0, fmt.Errorf("append automation run log: %w", err)
	}

	var seq int64
	if err := tx.QueryRowContext(ctx, `
		insert into automation_run_logs(run_id, seq, stream, chunk)
		select $1, coalesce(max(seq), 0) + 1, $2, $3 from automation_run_logs where run_id = $1
		returning seq
	`, id, stream, chunk).Scan(&seq); err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("append automation run log: %w", err)
	}
	return seq, nil
}

func (s *AutomationStore) ListAutomationRunLogs(ctx context.Context, id string, afterSeq int64, limit int) ([]storage.AutomationRunLog, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.QueryContext(ctx, `
		select run_id, seq, stream, chunk, created_at from automation_run_logs
		where run_id = $1 and seq > $2 order by seq limit $3
	`, strings.TrimSpace(id), afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.AutomationRunLog
	for rows.Next() {
		var log storage.AutomationRunLog
		if err := rows.Scan(&log.RunID, &log.Seq, &log.Stream, &log.Chunk, &log.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, log)
	}
	return out, rows.Err()
}

func (s *AutomationStore) HasAutomationFiles(ctx context.Context) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		select exists(select 1 from current_path_entities where path like '%/.gitslice/automations.yaml')
	`).Scan(&exists)
	return exists, err
}

func (s *AutomationStore) PruneAutomationRuns(ctx context.Context, before time.Time) error {
	if _, err := s.db.ExecContext(ctx, `
		delete from automation_runs
		where status in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out') and finished_at < $1
	`, before); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `delete from automation_artifacts where expires_at < now()`); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `delete from automation_caches where expires_at < $1`, time.Now().UTC())
	return err
}
