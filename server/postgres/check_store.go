package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

// CheckStore is the PostgreSQL implementation of storage.CheckStore.
type CheckStore struct {
	db       *sql.DB
	readPool *sql.DB
	objects  objectstore.Store
}

func (s *CheckStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

func (s *CheckStore) CreateCheckRun(ctx context.Context, in storage.CheckRunInput) (*corev1.CheckRun, error) {
	changesetID := strings.TrimSpace(in.ChangesetID)
	patchsetID := strings.TrimSpace(in.PatchsetID)
	checkName := strings.TrimSpace(in.CheckName)
	daemonID := strings.TrimSpace(in.DaemonID)
	provenance := normalizeCheckRunProvenance(in.Provenance)
	status, err := model.NormalizeCheckRunStatus(in.Status)
	if err != nil {
		return nil, err
	}
	if changesetID == "" {
		return nil, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	if patchsetID == "" {
		return nil, fmt.Errorf("%w: patchset_id is required", storage.ErrInvalid)
	}
	if checkName == "" {
		return nil, fmt.Errorf("%w: check_name is required", storage.ErrInvalid)
	}

	runID, err := inTx(ctx, s.db, func(tx *sql.Tx) (string, error) {
		if err := lockPatchsetForChangesetTx(ctx, tx, changesetID, patchsetID); err != nil {
			return "", err
		}
		attempts, err := querySlice(ctx, tx, func(rows *sql.Rows) (int32, error) {
			var prev int32
			err := rows.Scan(&prev)
			return prev, err
		}, `
			select attempt
			from check_runs
			where patchset_id = $1 and check_name = $2 and is_preview = $3 and superseded_by_run_id is null
			for update
		`, patchsetID, checkName, in.IsPreview)
		if err != nil {
			return "", err
		}
		attempt := int32(1)
		for _, prev := range attempts {
			if prev >= attempt {
				attempt = prev + 1
			}
		}

		runID, err := objectid.RandomID("run")
		if err != nil {
			return "", err
		}
		var (
			startedExpr  = "null"
			finishedExpr = "null"
			durationExpr = "null"
		)
		if status == "running" || model.IsTerminalCheckRunStatus(status) {
			startedExpr = "now()"
		}
		if model.IsTerminalCheckRunStatus(status) {
			finishedExpr = "now()"
			durationExpr = "0"
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			insert into check_runs(id, changeset_id, patchset_id, check_name, daemon_id, provenance, attempt, status, started_at, finished_at, duration_ms, automation_run_id, is_preview)
			values ($1, $2, $3, $4, nullif($5, ''), $6, $7, $8, %s, %s, %s, nullif($9, ''), $10)
		`, startedExpr, finishedExpr, durationExpr), runID, changesetID, patchsetID, checkName, daemonID, provenance, attempt, status, strings.TrimSpace(in.AutomationRunID), in.IsPreview); err != nil {
			return "", err
		}
		if attempt > 1 {
			if _, err := tx.ExecContext(ctx, `
				update check_runs
				set superseded_by_run_id = $1,
				    claimed_by = null,
				    lease_expires_at = null,
				    updated_at = now()
				where patchset_id = $2 and check_name = $3 and is_preview = $4 and superseded_by_run_id is null and id <> $1
			`, runID, patchsetID, checkName, in.IsPreview); err != nil {
				return "", err
			}
		}
		return runID, nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetCheckRun(ctx, runID)
}

const checkRunSelectColumns = `check_runs.id, check_runs.changeset_id, check_runs.patchset_id, check_runs.check_name, coalesce(check_runs.daemon_id, ''), coalesce(nullif(d.label, ''), d.name, ''), check_runs.provenance,
		       check_runs.attempt, check_runs.status, check_runs.exit_code, coalesce(check_runs.summary, ''), check_runs.started_at, check_runs.finished_at, check_runs.duration_ms, check_runs.created_at, coalesce(check_runs.automation_run_id, ''), coalesce(check_runs.details_url, ''), check_runs.annotations, check_runs.metrics, check_runs.is_preview`

const checkRunFrom = ` from check_runs left join agent_daemons d on d.id = check_runs.daemon_id `

func (s *CheckStore) GetCheckRun(ctx context.Context, runID string) (*corev1.CheckRun, error) {
	row := s.db.QueryRowContext(ctx, `
		select `+checkRunSelectColumns+checkRunFrom+`
		where check_runs.id = $1
	`, strings.TrimSpace(runID))
	return scanCheckRun(row)
}

func (s *CheckStore) ListCheckRuns(ctx context.Context, changesetID, patchsetID string) ([]*corev1.CheckRun, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" && patchsetID == "" {
		return nil, fmt.Errorf("%w: changeset_id or patchset_id is required", storage.ErrInvalid)
	}
	return querySlice(ctx, s.db, func(rows *sql.Rows) (*corev1.CheckRun, error) {
		return scanCheckRun(rows)
	}, `
		select `+checkRunSelectColumns+checkRunFrom+`
		where check_runs.superseded_by_run_id is null
		  and ($1 = '' or check_runs.changeset_id = $1)
		  and ($2 = '' or check_runs.patchset_id = $2)
		order by check_runs.patchset_id asc, check_runs.check_name asc, check_runs.attempt asc
	`, changesetID, patchsetID)
}

func (s *CheckStore) ListCheckRunStatusesByPatchsets(ctx context.Context, patchsetIDs []string) (map[string][]storage.CheckRunStatusRow, error) {
	cleaned := make([]string, 0, len(patchsetIDs))
	seen := make(map[string]struct{}, len(patchsetIDs))
	for _, raw := range patchsetIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cleaned = append(cleaned, id)
	}
	out := make(map[string][]storage.CheckRunStatusRow, len(cleaned))
	if len(cleaned) == 0 {
		return out, nil
	}
	if err := sqldb.ChunkSlice(cleaned, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.readDB().QueryContext(ctx, `
			select patchset_id, check_name, status, provenance
			from check_runs
			where superseded_by_run_id is null
			  and is_preview = false
			  and patchset_id in (`+inSQL+`)
			order by patchset_id asc, check_name asc, attempt asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row storage.CheckRunStatusRow
			if err := rows.Scan(&row.PatchsetID, &row.CheckName, &row.Status, &row.Provenance); err != nil {
				return err
			}
			out[row.PatchsetID] = append(out[row.PatchsetID], row)
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *CheckStore) ListRunsByDaemonStatus(ctx context.Context, daemonID, status string) ([]*corev1.CheckRun, error) {
	daemonID = strings.TrimSpace(daemonID)
	normalizedStatus, err := model.NormalizeCheckRunStatus(status)
	if err != nil {
		return nil, err
	}
	if daemonID == "" {
		return nil, fmt.Errorf("%w: daemon_id is required", storage.ErrInvalid)
	}
	return querySlice(ctx, s.db, func(rows *sql.Rows) (*corev1.CheckRun, error) {
		return scanCheckRun(rows)
	}, `
		select `+checkRunSelectColumns+checkRunFrom+`
		where check_runs.superseded_by_run_id is null
		  and check_runs.daemon_id = $1
		  and check_runs.status = $2
		order by check_runs.created_at asc, check_runs.id asc
	`, daemonID, normalizedStatus)
}

const staleActiveCheckRunWindow = 2 * time.Hour

func (s *CheckStore) ListDaemonCheckRunsSince(ctx context.Context, daemonIDs []string, since time.Time, limit int) ([]*corev1.CheckRun, error) {
	cleaned := make([]string, 0, len(daemonIDs))
	seen := make(map[string]struct{}, len(daemonIDs))
	for _, raw := range daemonIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		cleaned = append(cleaned, id)
	}
	if len(cleaned) == 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 20000 {
		limit = 5000
	}
	now := time.Now().UTC()
	activeCutoff := now.Add(-staleActiveCheckRunWindow)
	inSQL, inArgs := inClauseStrings(1, cleaned)
	sinceIdx := len(inArgs) + 1
	nowIdx := len(inArgs) + 2
	cutoffIdx := len(inArgs) + 3
	limitIdx := len(inArgs) + 4
	args := append(inArgs, since.UTC(), now, activeCutoff, limit)
	// Split windowed history and older live active runs into two index-backed
	// branches joined with UNION ALL:
	// - Branch 1 range-scans check_runs_daemon_created_idx (daemon_id, created_at DESC)
	//   and stops as soon as it gathers `limit` recent rows.
	// - Branch 2 uses check_runs_daemon_status_idx (daemon_id, status) to include
	//   any still-active (non-superseded, live-leased or recently updated) runs
	//   that started before `since`, while excluding ancient orphaned/superseded rows.
	return querySlice(ctx, s.readDB(), func(rows *sql.Rows) (*corev1.CheckRun, error) {
		var (
			r          corev1.CheckRun
			daemonID   sql.NullString
			durationMs sql.NullInt64
			createdAt  time.Time
			startedAt  sql.NullTime
			finishedAt sql.NullTime
		)
		if err := rows.Scan(
			&r.Id,
			&r.ChangesetId,
			&r.PatchsetId,
			&r.CheckName,
			&daemonID,
			&r.Status,
			&durationMs,
			&createdAt,
			&startedAt,
			&finishedAt,
		); err != nil {
			return nil, err
		}
		r.DaemonId = daemonID.String
		if durationMs.Valid {
			r.DurationMs = durationMs.Int64
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		if startedAt.Valid {
			r.StartedAt = startedAt.Time.UTC().Format(time.RFC3339Nano)
		}
		if finishedAt.Valid {
			r.FinishedAt = finishedAt.Time.UTC().Format(time.RFC3339Nano)
		}
		return &r, nil
	}, fmt.Sprintf(`
		(
			select id, changeset_id, patchset_id, check_name, daemon_id, status, duration_ms, created_at, started_at, finished_at
			from check_runs
			where daemon_id in (%s)
			  and created_at >= $%d
			  and (
			    status not in ('queued', 'running')
			    or (superseded_by_run_id is null and (lease_expires_at > $%d or updated_at >= $%d))
			  )
			order by created_at desc, id desc
			limit $%d
		)
		union all
		(
			select id, changeset_id, patchset_id, check_name, daemon_id, status, duration_ms, created_at, started_at, finished_at
			from check_runs
			where daemon_id in (%s)
			  and status in ('queued', 'running')
			  and superseded_by_run_id is null
			  and created_at < $%d
			  and (lease_expires_at > $%d or updated_at >= $%d)
		)
		order by created_at desc, id desc
		limit $%d
	`, inSQL, sinceIdx, nowIdx, cutoffIdx, limitIdx, inSQL, sinceIdx, nowIdx, cutoffIdx, limitIdx), args...)
}

func (s *CheckStore) CancelOpenCheckRunsBeforePatchset(ctx context.Context, changesetID, currentPatchsetID string) ([]*corev1.CheckRun, error) {
	changesetID = strings.TrimSpace(changesetID)
	currentPatchsetID = strings.TrimSpace(currentPatchsetID)
	if changesetID == "" {
		return nil, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	return inTx(ctx, s.db, func(tx *sql.Tx) ([]*corev1.CheckRun, error) {
		if currentPatchsetID != "" {
			if err := requirePatchsetForChangeset(ctx, tx, changesetID, currentPatchsetID); err != nil {
				return nil, err
			}
		} else {
			var exists bool
			if err := tx.QueryRowContext(ctx, `select exists(select 1 from changesets where id = $1)`, changesetID).Scan(&exists); err != nil {
				return nil, err
			}
			if !exists {
				return nil, storage.ErrNotFound
			}
		}
		summary := "superseded by newer patchset"
		if currentPatchsetID == "" {
			summary = "changeset abandoned"
		}
		now := time.Now().UTC()
		type openRun struct {
			id        string
			startedAt sql.NullTime
		}
		openRuns, err := querySlice(ctx, tx, func(rows *sql.Rows) (openRun, error) {
			var r openRun
			err := rows.Scan(&r.id, &r.startedAt)
			return r, err
		}, `
			select id, started_at
			from check_runs
			where changeset_id = $1
			  and ($2 = '' or patchset_id <> $2)
			  and superseded_by_run_id is null
			  and status in ('queued', 'running')
			for update
		`, changesetID, currentPatchsetID)
		if err != nil {
			return nil, err
		}
		if len(openRuns) == 0 {
			return nil, nil
		}
		canceledIDs := make([]string, 0, len(openRuns))
		for _, r := range openRuns {
			startedAt := now
			if r.startedAt.Valid {
				startedAt = r.startedAt.Time
			}
			durationMs := now.Sub(startedAt).Milliseconds()
			if durationMs < 0 {
				durationMs = 0
			}
			if _, err := tx.ExecContext(ctx, `
				update check_runs
				set status = 'canceled',
				    exit_code = -1,
				    summary = $2,
				    claimed_by = null,
				    lease_expires_at = null,
				    started_at = $3,
				    finished_at = $4,
				    duration_ms = $5,
				    updated_at = $4
				where id = $1
			`, r.id, summary, startedAt, now, durationMs); err != nil {
				return nil, err
			}
			canceledIDs = append(canceledIDs, r.id)
		}
		inSQL, inArgs := inClauseStrings(1, canceledIDs)
		return querySlice(ctx, tx, func(rows *sql.Rows) (*corev1.CheckRun, error) {
			return scanCheckRun(rows)
		}, `
			select `+checkRunSelectColumns+checkRunFrom+`
			where check_runs.id in (`+inSQL+`)
		`, inArgs...)
	})
}

func (s *CheckStore) UpdateCheckRunStatus(ctx context.Context, runID, status string, exitCode int32, summary string) (*corev1.CheckRun, error) {
	status, err := model.NormalizeCheckRunStatus(status)
	if err != nil {
		return nil, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, fmt.Errorf("%w: run_id is required", storage.ErrInvalid)
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var run struct {
			ChangesetID     string
			PatchsetID      string
			CheckName       string
			Status          string
			SupersededByRun sql.NullString
			StartedAt       sql.NullTime
			FinishedAt      sql.NullTime
			DurationMs      sql.NullInt64
			ExitCode        sql.NullInt32
			Summary         string
			IsPreview       bool
			AutomationRunID string
		}
		err := tx.QueryRowContext(ctx, `
			select changeset_id, patchset_id, check_name, status, superseded_by_run_id,
			       started_at, finished_at, duration_ms, exit_code, coalesce(summary, ''),
			       is_preview, coalesce(automation_run_id, '')
			from check_runs
			where id = $1
			for update
		`, runID).Scan(
			&run.ChangesetID,
			&run.PatchsetID,
			&run.CheckName,
			&run.Status,
			&run.SupersededByRun,
			&run.StartedAt,
			&run.FinishedAt,
			&run.DurationMs,
			&run.ExitCode,
			&run.Summary,
			&run.IsPreview,
			&run.AutomationRunID,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		if err != nil {
			return err
		}
		if model.IsTerminalCheckRunStatus(run.Status) ||
			(run.Status == "running" && status == "queued") ||
			(run.SupersededByRun.Valid && status != "canceled") {
			return storage.ErrConflict
		}

		now := time.Now().UTC()
		terminal := model.IsTerminalCheckRunStatus(status)
		nextExitCode := run.ExitCode
		nextSummary := run.Summary
		nextStartedAt := run.StartedAt
		nextFinishedAt := run.FinishedAt
		nextDurationMs := run.DurationMs

		if status == "running" || terminal {
			if !nextStartedAt.Valid {
				nextStartedAt = sql.NullTime{Time: now, Valid: true}
			}
		}
		if terminal {
			nextExitCode = sql.NullInt32{Int32: exitCode, Valid: true}
			nextSummary = strings.TrimSpace(summary)
			nextFinishedAt = sql.NullTime{Time: now, Valid: true}
			dur := now.Sub(nextStartedAt.Time).Milliseconds()
			if dur < 0 {
				dur = 0
			}
			nextDurationMs = sql.NullInt64{Int64: dur, Valid: true}
		}

		if _, err := tx.ExecContext(ctx, `
			update check_runs
			set status = $2,
			    exit_code = $3,
			    summary = $4,
			    started_at = $5,
			    finished_at = $6,
			    duration_ms = $7,
			    updated_at = $8
			where id = $1
		`, runID, status, nextExitCode, nextSummary, nextStartedAt, nextFinishedAt, nextDurationMs, now); err != nil {
			return err
		}
		if resultStatus, ok := model.TerminalCheckResultStatus(status); ok {
			isPreview := run.IsPreview
			if !isPreview && run.AutomationRunID != "" {
				var autoPreview bool
				if perr := tx.QueryRowContext(ctx, `select is_preview from automation_runs where id = $1`, run.AutomationRunID).Scan(&autoPreview); perr == nil && autoPreview {
					isPreview = true
				}
			}
			if isPreview {
				return nil
			}
			reportedBy, err := checkRunReporterSubject(ctx, tx, runID)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
				dialectForDB(s.db),
				"check_results",
				[]string{"changeset_id", "patchset_id", "check_name", "status", "reported_by", "created_at", "updated_at"},
				[]string{"$1", "$2", "$3", "$4", "$5", "now()", "now()"},
				[]string{"changeset_id", "patchset_id", "check_name"},
				[]string{"status", "reported_by"},
				map[string]string{"updated_at": "now()"},
			), run.ChangesetID, run.PatchsetID, run.CheckName, resultStatus, reportedBy)
			if err != nil {
				return err
			}
			return clearRequirementBlockTx(ctx, tx, run.ChangesetID, run.PatchsetID)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if s.objects != nil && model.IsTerminalCheckRunStatus(status) {
		if _, _, _, _, cerr := s.compactCheckRunLogs(ctx, runID); cerr != nil {
			slog.Warn("inline check log compaction failed; will retry in background",
				"run_id", runID, "error", cerr)
		}
	}
	return s.GetCheckRun(ctx, runID)
}

func (s *CheckStore) AppendCheckRunLog(ctx context.Context, runID string, seq int64, stream, chunk string) (bool, error) {
	runID = strings.TrimSpace(runID)
	stream = strings.ToLower(strings.TrimSpace(stream))
	if runID == "" {
		return false, fmt.Errorf("%w: run_id is required", storage.ErrInvalid)
	}
	if seq <= 0 {
		return false, fmt.Errorf("%w: seq must be positive", storage.ErrInvalid)
	}
	if stream != "stdout" && stream != "stderr" {
		return false, fmt.Errorf("%w: stream must be stdout or stderr", storage.ErrInvalid)
	}
	if handled, inserted, err := s.tryStoreTerminalCheckLogDirectly(ctx, runID, seq, stream, chunk); handled || err != nil {
		return inserted, err
	}
	id, err := objectid.RandomID("log")
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"check_run_logs",
		[]string{"id", "run_id", "seq", "stream", "chunk"},
		[]string{"$1", "$2", "$3", "$4", "$5"},
		[]string{"run_id", "seq"},
	), id, runID, seq, stream, chunk)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		return true, nil
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `select exists(select 1 from check_runs where id = $1)`, runID).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, storage.ErrNotFound
	}
	return false, nil
}

func (s *CheckStore) ListCheckRunLogs(ctx context.Context, runID string, afterSeq int64) ([]*corev1.CheckRunLog, error) {
	runID = strings.TrimSpace(runID)
	if logs, handled, err := s.listArchivedAndSQLCheckRunLogs(ctx, runID, afterSeq); handled || err != nil {
		return logs, err
	}
	return querySlice(ctx, s.db, func(rows *sql.Rows) (*corev1.CheckRunLog, error) {
		return scanCheckRunLog(rows)
	}, `
		select run_id, seq, stream, chunk, created_at
		from check_run_logs
		where run_id = $1 and seq > $2
		order by seq asc
	`, runID, afterSeq)
}

func requirePatchsetForChangeset(ctx context.Context, q dbtx, changesetID, patchsetID string) error {
	var ok bool
	if err := q.QueryRowContext(ctx, `
		select exists(
			select 1 from patchsets where id = $1 and changeset_id = $2
		)
	`, patchsetID, changesetID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return storage.ErrNotFound
	}
	return nil
}

// lockPatchsetForChangesetTx serializes concurrent check-run creation for the
// same patchset using a standard row lock on patchsets instead of a
// PostgreSQL advisory lock.
func lockPatchsetForChangesetTx(ctx context.Context, tx *sql.Tx, changesetID, patchsetID string) error {
	var id string
	err := tx.QueryRowContext(ctx, `
		select id
		from patchsets
		where id = $1 and changeset_id = $2
		for update
	`, patchsetID, changesetID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ErrNotFound
	}
	return err
}

func checkRunReporterSubject(ctx context.Context, q dbtx, runID string) (string, error) {
	var subjectID sql.NullString
	err := q.QueryRowContext(ctx, `
		select coalesce(daemon_subject.subject_id, daemon_id_subject.id, changesets.author_subject_id)
		from check_runs
		left join agent_daemons daemon_subject on daemon_subject.id = check_runs.daemon_id
		left join subjects daemon_id_subject on daemon_id_subject.id = check_runs.daemon_id
		left join changesets on changesets.id = check_runs.changeset_id
		where check_runs.id = $1
	`, runID).Scan(&subjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", storage.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !subjectID.Valid || strings.TrimSpace(subjectID.String) == "" {
		return "", storage.ErrNotFound
	}
	return subjectID.String, nil
}

func scanCheckRun(row scanner) (*corev1.CheckRun, error) {
	var (
		run                   corev1.CheckRun
		exitCode              sql.NullInt64
		startedAt, finishedAt sql.NullTime
		durationMS            sql.NullInt64
		createdAt             time.Time
	)
	var annotations, metricsRaw []byte
	if err := row.Scan(&run.Id, &run.ChangesetId, &run.PatchsetId, &run.CheckName, &run.DaemonId, &run.DaemonName, &run.Provenance, &run.Attempt, &run.Status, &exitCode, &run.Summary, &startedAt, &finishedAt, &durationMS, &createdAt, &run.AutomationRunId, &run.DetailsUrl, &annotations, &metricsRaw, &run.IsPreview); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	if exitCode.Valid {
		run.ExitCode = int32(exitCode.Int64)
	}
	if startedAt.Valid {
		run.StartedAt = startedAt.Time.UTC().Format(time.RFC3339Nano)
	}
	if finishedAt.Valid {
		run.FinishedAt = finishedAt.Time.UTC().Format(time.RFC3339Nano)
	}
	if durationMS.Valid {
		run.DurationMs = durationMS.Int64
	}
	run.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if run.AutomationRunId != "" && run.DaemonId == "" {
		// An automation reported it itself. Stored as ci, so the provenance
		// column's check stays as it is. A check an automation launched on a
		// daemon stays ci.
		run.Provenance = "automation"
	}
	run.Annotations = storage.CheckAnnotationsProto(annotations)
	run.Metrics = storage.UnmarshalRunMetrics(metricsRaw)
	return &run, nil
}

func (s *CheckStore) SetCheckRunMetrics(ctx context.Context, runID string, metrics *corev1.RunMetrics) error {
	raw, err := storage.MarshalRunMetrics(metrics)
	if err != nil {
		return err
	}
	if len(raw) == 0 {
		return nil
	}
	id := strings.TrimSpace(runID)
	if id == "" {
		return fmt.Errorf("%w: run_id is required", storage.ErrInvalid)
	}
	res, err := s.db.ExecContext(ctx, `
		update check_runs
		set metrics = $2, updated_at = now()
		where id = $1
	`, id, raw)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrNotFound
	}
	return nil
}

func (s *CheckStore) SetCheckRunDetails(ctx context.Context, runID string, details storage.CheckRunDetails) (*corev1.CheckRun, error) {
	annotations, err := storage.MarshalCheckAnnotations(details.Annotations)
	if err != nil {
		return nil, err
	}
	id := strings.TrimSpace(runID)
	res, err := s.db.ExecContext(ctx, `
		update check_runs
		set details_url = $2, summary = $3, annotations = $4, updated_at = now()
		where id = $1 and status in ('queued', 'running')
	`, id, details.DetailsURL, details.Summary, annotations)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, getErr := s.GetCheckRun(ctx, id); getErr != nil {
			return nil, getErr
		}
		return nil, storage.ErrConflict
	}
	return s.GetCheckRun(ctx, id)
}

func (s *CheckStore) AllowPatchsetSecrets(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetSecretAllowance, bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" {
		return storage.PatchsetSecretAllowance{}, false, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	if patchsetID == "" {
		return storage.PatchsetSecretAllowance{}, false, fmt.Errorf("%w: patchset_id is required", storage.ErrInvalid)
	}
	if allowedBySubjectID == "" {
		return storage.PatchsetSecretAllowance{}, false, fmt.Errorf("%w: allowed_by_subject_id is required", storage.ErrInvalid)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	defer tx.Rollback()

	if err := requirePatchsetForChangeset(ctx, tx, changesetID, patchsetID); err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}

	attr := resolveAttributionQuery(ctx, tx, allowedBySubjectID)
	res, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"patchset_secret_allowances",
		[]string{
			"changeset_id", "patchset_id", "allowed_by_subject_id",
			"acting_subject_id", "controller_subject_id", "key_id", "daemon_id", "conversation_id",
		},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8"},
		[]string{"changeset_id", "patchset_id"},
	), changesetID, patchsetID, allowedBySubjectID,
		attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
	)
	if err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	created := affected > 0
	var out storage.PatchsetSecretAllowance
	err = tx.QueryRowContext(ctx, `
		select changeset_id, patchset_id, allowed_by_subject_id, created_at,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id
		from patchset_secret_allowances
		where changeset_id = $1 and patchset_id = $2
	`, changesetID, patchsetID).Scan(
		&out.ChangesetID, &out.PatchsetID, &out.AllowedBySubjectID, &out.CreatedAt,
		&out.Attribution.ActingSubjectID, &out.Attribution.ControllerSubjectID, &out.Attribution.KeyID, &out.Attribution.DaemonID, &out.Attribution.ConversationID,
	)
	if err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return storage.PatchsetSecretAllowance{}, false, err
	}
	if out.Attribution.ActingSubjectID == "" {
		out.Attribution.ActingSubjectID = out.AllowedBySubjectID
	}
	out.Attribution = out.Attribution.Normalize()
	out.CreatedAt = out.CreatedAt.UTC()
	return out, created, nil
}

func (s *CheckStore) GetPatchsetSecretAllowance(ctx context.Context, changesetID, patchsetID string) (storage.PatchsetSecretAllowance, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetSecretAllowance{}, fmt.Errorf("%w: changeset_id and patchset_id are required", storage.ErrInvalid)
	}
	var out storage.PatchsetSecretAllowance
	err := s.db.QueryRowContext(ctx, `
		select changeset_id, patchset_id, allowed_by_subject_id, created_at,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id
		from patchset_secret_allowances
		where changeset_id = $1 and patchset_id = $2
	`, changesetID, patchsetID).Scan(
		&out.ChangesetID, &out.PatchsetID, &out.AllowedBySubjectID, &out.CreatedAt,
		&out.Attribution.ActingSubjectID, &out.Attribution.ControllerSubjectID, &out.Attribution.KeyID, &out.Attribution.DaemonID, &out.Attribution.ConversationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.PatchsetSecretAllowance{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.PatchsetSecretAllowance{}, err
	}
	if out.Attribution.ActingSubjectID == "" {
		out.Attribution.ActingSubjectID = out.AllowedBySubjectID
	}
	out.Attribution = out.Attribution.Normalize()
	out.CreatedAt = out.CreatedAt.UTC()
	return out, nil
}

func (s *CheckStore) ApprovePatchsetCI(ctx context.Context, changesetID, patchsetID, allowedBySubjectID string) (storage.PatchsetCIAllowance, bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	allowedBySubjectID = strings.TrimSpace(allowedBySubjectID)
	if changesetID == "" {
		return storage.PatchsetCIAllowance{}, false, fmt.Errorf("%w: changeset_id is required", storage.ErrInvalid)
	}
	if patchsetID == "" {
		return storage.PatchsetCIAllowance{}, false, fmt.Errorf("%w: patchset_id is required", storage.ErrInvalid)
	}
	if allowedBySubjectID == "" {
		return storage.PatchsetCIAllowance{}, false, fmt.Errorf("%w: allowed_by_subject_id is required", storage.ErrInvalid)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	defer tx.Rollback()

	if err := requirePatchsetForChangeset(ctx, tx, changesetID, patchsetID); err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}

	attr := resolveAttributionQuery(ctx, tx, allowedBySubjectID)
	res, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"patchset_ci_allowances",
		[]string{
			"changeset_id", "patchset_id", "allowed_by_subject_id",
			"acting_subject_id", "controller_subject_id", "key_id", "daemon_id", "conversation_id",
		},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8"},
		[]string{"changeset_id", "patchset_id"},
	), changesetID, patchsetID, allowedBySubjectID,
		attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
	)
	if err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	created := affected > 0
	var out storage.PatchsetCIAllowance
	err = tx.QueryRowContext(ctx, `
		select changeset_id, patchset_id, allowed_by_subject_id, created_at,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id
		from patchset_ci_allowances
		where changeset_id = $1 and patchset_id = $2
	`, changesetID, patchsetID).Scan(
		&out.ChangesetID, &out.PatchsetID, &out.AllowedBySubjectID, &out.CreatedAt,
		&out.Attribution.ActingSubjectID, &out.Attribution.ControllerSubjectID, &out.Attribution.KeyID, &out.Attribution.DaemonID, &out.Attribution.ConversationID,
	)
	if err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return storage.PatchsetCIAllowance{}, false, err
	}
	if out.Attribution.ActingSubjectID == "" {
		out.Attribution.ActingSubjectID = out.AllowedBySubjectID
	}
	out.Attribution = out.Attribution.Normalize()
	out.CreatedAt = out.CreatedAt.UTC()
	return out, created, nil
}

func (s *CheckStore) GetPatchsetCIAllowance(ctx context.Context, changesetID, patchsetID string) (storage.PatchsetCIAllowance, error) {
	changesetID = strings.TrimSpace(changesetID)
	patchsetID = strings.TrimSpace(patchsetID)
	if changesetID == "" || patchsetID == "" {
		return storage.PatchsetCIAllowance{}, fmt.Errorf("%w: changeset_id and patchset_id are required", storage.ErrInvalid)
	}
	var out storage.PatchsetCIAllowance
	err := s.db.QueryRowContext(ctx, `
		select changeset_id, patchset_id, allowed_by_subject_id, created_at,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id
		from patchset_ci_allowances
		where changeset_id = $1 and patchset_id = $2
	`, changesetID, patchsetID).Scan(
		&out.ChangesetID, &out.PatchsetID, &out.AllowedBySubjectID, &out.CreatedAt,
		&out.Attribution.ActingSubjectID, &out.Attribution.ControllerSubjectID, &out.Attribution.KeyID, &out.Attribution.DaemonID, &out.Attribution.ConversationID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.PatchsetCIAllowance{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.PatchsetCIAllowance{}, err
	}
	if out.Attribution.ActingSubjectID == "" {
		out.Attribution.ActingSubjectID = out.AllowedBySubjectID
	}
	out.Attribution = out.Attribution.Normalize()
	out.CreatedAt = out.CreatedAt.UTC()
	return out, nil
}

func scanCheckRunLog(row scanner) (*corev1.CheckRunLog, error) {
	var (
		log       corev1.CheckRunLog
		createdAt time.Time
	)
	if err := row.Scan(&log.RunId, &log.Seq, &log.Stream, &log.Chunk, &createdAt); err != nil {
		return nil, err
	}
	log.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	return &log, nil
}

func normalizeCheckRunProvenance(provenance string) string {
	provenance = strings.ToLower(strings.TrimSpace(provenance))
	if provenance == "ci" || provenance == "automation" || provenance == "trigger" {
		return "ci"
	}
	return "self"
}
