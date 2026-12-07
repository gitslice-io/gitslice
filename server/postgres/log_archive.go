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
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const defaultLogCompactionBatchSize = 100

// SetLogObjectStore configures object storage for offloading completed
// check_run_logs, automation_run_logs, blame_snapshots, patchset payloads, and
// automation_runs spec/data blobs out of SQL.
func (d *DB) SetLogObjectStore(store objectstore.Store) {
	if d == nil {
		return
	}
	d.logObjects = store
	if d.checks != nil {
		d.checks.objects = store
	}
	if d.automations != nil {
		d.automations.objects = store
	}
	if d.blames != nil {
		d.blames.objects = store
	}
	if d.changesets != nil {
		d.changesets.objects = store
	}
}

// CompactRunLogs archives up to batchSize terminal check runs and up to
// batchSize final automation runs that still have rows in check_run_logs or
// automation_run_logs, deleting the archived SQL rows once written to object
// storage.
func (d *DB) CompactRunLogs(ctx context.Context, batchSize int) (storage.LogCompactionStats, error) {
	var stats storage.LogCompactionStats
	if d == nil || d.logObjects == nil {
		return stats, nil
	}
	if batchSize <= 0 {
		batchSize = defaultLogCompactionBatchSize
	}

	if d.checks != nil {
		checkStats, err := d.checks.compactTerminalRunLogsBatch(ctx, batchSize)
		stats.Add(checkStats)
		if err != nil {
			return stats, err
		}
	}
	if d.automations != nil {
		autoStats, err := d.automations.compactFinalRunLogsBatch(ctx, batchSize)
		stats.Add(autoStats)
		if err != nil {
			return stats, err
		}
	}
	return stats, nil
}

// tryStoreTerminalCheckLogDirectly writes a single-chunk log for an already
// terminal check run (e.g., user-uploaded local container checks) directly to
// object storage without ever inserting into check_run_logs.
func (s *CheckStore) tryStoreTerminalCheckLogDirectly(ctx context.Context, runID string, seq int64, stream, chunk string) (handled bool, inserted bool, err error) {
	if s.objects == nil {
		return false, false, nil
	}
	var (
		status      string
		objectKey   string
		archivedSeq int64
	)
	if err := s.db.QueryRowContext(ctx, `
		select status, log_object_key, log_archived_seq
		from check_runs
		where id = $1
	`, runID).Scan(&status, &objectKey, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return true, false, storage.ErrNotFound
		}
		return false, false, err
	}
	// Duplicate delivery of an already-archived sequence number is a no-op.
	if archivedSeq > 0 && seq <= archivedSeq {
		return true, false, nil
	}
	if seq != 1 || objectKey != "" || archivedSeq != 0 || !model.IsTerminalCheckRunStatus(status) {
		return false, false, nil
	}
	key := storage.CheckRunLogObjectKey(runID, seq)
	entry := storage.ArchivedLogEntry{
		Seq:       seq,
		Stream:    stream,
		Chunk:     chunk,
		CreatedAt: time.Now().UTC(),
	}
	if _, _, err := storage.WriteArchivedLogs(ctx, s.objects, key, []storage.ArchivedLogEntry{entry}); err != nil {
		// Fall back to SQL so logs are never lost on transient object-store errors;
		// the background compactor will archive the row later.
		slog.Warn("direct check log object-store write failed; falling back to SQL",
			"run_id", runID, "error", err)
		return false, false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		update check_runs
		set log_object_key = $2, log_archived_seq = $3
		where id = $1 and log_object_key = '' and log_archived_seq = 0
	`, runID, key, seq)
	if err != nil {
		return false, false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, true, nil
	}
	return false, false, nil
}

func (s *CheckStore) compactCheckRunLogs(ctx context.Context, runID string) (rowsDeleted, rawBytes, compressedBytes int64, compacted bool, err error) {
	if s.objects == nil {
		return 0, 0, 0, false, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return 0, 0, 0, false, nil
	}
	var (
		existingKey string
		archivedSeq int64
	)
	if err := s.db.QueryRowContext(ctx, `
		select log_object_key, log_archived_seq
		from check_runs
		where id = $1
	`, runID).Scan(&existingKey, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}

	sqlEntries, err := s.readSQLCheckRunLogEntries(ctx, runID)
	if err != nil {
		return 0, 0, 0, false, err
	}
	if len(sqlEntries) == 0 {
		return 0, 0, 0, false, nil
	}
	maxSQLSeq := sqlEntries[len(sqlEntries)-1].Seq

	var baseEntries []storage.ArchivedLogEntry
	if existingKey != "" {
		baseEntries, err = storage.ReadArchivedLogs(ctx, s.objects, existingKey)
		if err != nil {
			return 0, 0, 0, false, err
		}
	}
	merged := storage.MergeArchivedLogEntries(baseEntries, sqlEntries)
	if len(merged) == 0 {
		return 0, 0, 0, false, nil
	}
	maxArchivedSeq := merged[len(merged)-1].Seq
	if archivedSeq > maxArchivedSeq {
		maxArchivedSeq = archivedSeq
	}

	key := storage.CheckRunLogObjectKey(runID, maxArchivedSeq)
	rawBytes, compressedBytes, err = storage.WriteArchivedLogs(ctx, s.objects, key, merged)
	if err != nil {
		return 0, 0, 0, false, err
	}
	if _, err := s.db.ExecContext(ctx, `
		update check_runs
		set log_object_key = $2,
		    log_archived_seq = case when log_archived_seq > $3 then log_archived_seq else $3 end
		where id = $1
	`, runID, key, maxArchivedSeq); err != nil {
		return 0, 0, 0, false, fmt.Errorf("update check_runs log_object_key for %s: %w", runID, err)
	}
	res, err := s.db.ExecContext(ctx, `
		delete from check_run_logs
		where run_id = $1 and seq <= $2
	`, runID, maxSQLSeq)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("delete compacted check_run_logs for %s: %w", runID, err)
	}
	if existingKey != "" && existingKey != key {
		_ = s.objects.Delete(ctx, existingKey)
	}
	rowsDeleted, _ = res.RowsAffected()
	return rowsDeleted, rawBytes, compressedBytes, true, nil
}

func (s *CheckStore) readSQLCheckRunLogEntries(ctx context.Context, runID string) ([]storage.ArchivedLogEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		select seq, stream, chunk, created_at
		from check_run_logs
		where run_id = $1
		order by seq asc
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.ArchivedLogEntry
	for rows.Next() {
		var e storage.ArchivedLogEntry
		if err := rows.Scan(&e.Seq, &e.Stream, &e.Chunk, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.CreatedAt = e.CreatedAt.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *CheckStore) compactTerminalRunLogsBatch(ctx context.Context, batchSize int) (storage.LogCompactionStats, error) {
	var stats storage.LogCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	runIDs, err := querySlice(ctx, s.db, scanString, `
		select distinct l.run_id
		from check_run_logs l
		join check_runs r on r.id = l.run_id
		where r.status in ('passed', 'failed', 'errored', 'canceled', 'skipped')
		limit $1
	`, batchSize)
	if err != nil {
		return stats, err
	}
	for _, runID := range runIDs {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		deleted, rawBytes, compressedBytes, compacted, err := s.compactCheckRunLogs(ctx, runID)
		if err != nil {
			return stats, err
		}
		if compacted {
			stats.CheckRunsCompacted++
			stats.CheckLogRowsDeleted += deleted
			stats.RawBytesArchived += rawBytes
			stats.CompressedBytesWritten += compressedBytes
		}
	}
	return stats, nil
}

func (s *CheckStore) listArchivedAndSQLCheckRunLogs(ctx context.Context, runID string, afterSeq int64) ([]*corev1.CheckRunLog, bool, error) {
	if s.objects == nil {
		return nil, false, nil
	}
	var (
		objectKey   string
		archivedSeq int64
	)
	if err := s.db.QueryRowContext(ctx, `
		select log_object_key, log_archived_seq
		from check_runs
		where id = $1
	`, runID).Scan(&objectKey, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if objectKey == "" {
		return nil, false, nil
	}

	var out []*corev1.CheckRunLog
	if afterSeq < archivedSeq {
		entries, err := storage.ReadArchivedLogs(ctx, s.objects, objectKey)
		if err != nil {
			return nil, true, err
		}
		for _, e := range entries {
			if e.Seq <= afterSeq {
				continue
			}
			log := &corev1.CheckRunLog{
				RunId:  runID,
				Seq:    e.Seq,
				Stream: e.Stream,
				Chunk:  e.Chunk,
			}
			if !e.CreatedAt.IsZero() {
				log.CreatedAt = e.CreatedAt.UTC().Format(time.RFC3339Nano)
			}
			out = append(out, log)
		}
	}

	sqlAfter := afterSeq
	if archivedSeq > sqlAfter {
		sqlAfter = archivedSeq
	}
	trailing, err := querySlice(ctx, s.db, func(rows *sql.Rows) (*corev1.CheckRunLog, error) {
		return scanCheckRunLog(rows)
	}, `
		select run_id, seq, stream, chunk, created_at
		from check_run_logs
		where run_id = $1 and seq > $2
		order by seq asc
	`, runID, sqlAfter)
	if err != nil {
		return nil, true, err
	}
	out = append(out, trailing...)
	return out, true, nil
}

func (s *AutomationStore) compactAutomationRunLogs(ctx context.Context, runID string) (rowsDeleted, rawBytes, compressedBytes int64, compacted bool, err error) {
	if s.objects == nil {
		return 0, 0, 0, false, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return 0, 0, 0, false, nil
	}
	var (
		existingKey string
		archivedSeq int64
	)
	if err := s.db.QueryRowContext(ctx, `
		select log_object_key, log_archived_seq
		from automation_runs
		where id = $1
	`, runID).Scan(&existingKey, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}

	sqlEntries, err := s.readSQLAutomationRunLogEntries(ctx, runID)
	if err != nil {
		return 0, 0, 0, false, err
	}
	if len(sqlEntries) == 0 {
		return 0, 0, 0, false, nil
	}
	maxSQLSeq := sqlEntries[len(sqlEntries)-1].Seq

	var baseEntries []storage.ArchivedLogEntry
	if existingKey != "" {
		baseEntries, err = storage.ReadArchivedLogs(ctx, s.objects, existingKey)
		if err != nil {
			return 0, 0, 0, false, err
		}
	}
	merged := storage.MergeArchivedLogEntries(baseEntries, sqlEntries)
	if len(merged) == 0 {
		return 0, 0, 0, false, nil
	}
	maxArchivedSeq := merged[len(merged)-1].Seq
	if archivedSeq > maxArchivedSeq {
		maxArchivedSeq = archivedSeq
	}

	key := storage.AutomationRunLogObjectKey(runID, maxArchivedSeq)
	rawBytes, compressedBytes, err = storage.WriteArchivedLogs(ctx, s.objects, key, merged)
	if err != nil {
		return 0, 0, 0, false, err
	}
	if _, err := s.db.ExecContext(ctx, `
		update automation_runs
		set log_object_key = $2,
		    log_archived_seq = case when log_archived_seq > $3 then log_archived_seq else $3 end
		where id = $1
	`, runID, key, maxArchivedSeq); err != nil {
		return 0, 0, 0, false, fmt.Errorf("update automation_runs log_object_key for %s: %w", runID, err)
	}
	res, err := s.db.ExecContext(ctx, `
		delete from automation_run_logs
		where run_id = $1 and seq <= $2
	`, runID, maxSQLSeq)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("delete compacted automation_run_logs for %s: %w", runID, err)
	}
	if existingKey != "" && existingKey != key {
		_ = s.objects.Delete(ctx, existingKey)
	}
	rowsDeleted, _ = res.RowsAffected()
	return rowsDeleted, rawBytes, compressedBytes, true, nil
}

func (s *AutomationStore) readSQLAutomationRunLogEntries(ctx context.Context, runID string) ([]storage.ArchivedLogEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		select seq, stream, chunk, created_at
		from automation_run_logs
		where run_id = $1
		order by seq asc
	`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.ArchivedLogEntry
	for rows.Next() {
		var e storage.ArchivedLogEntry
		if err := rows.Scan(&e.Seq, &e.Stream, &e.Chunk, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.CreatedAt = e.CreatedAt.UTC()
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *AutomationStore) compactFinalRunLogsBatch(ctx context.Context, batchSize int) (storage.LogCompactionStats, error) {
	var stats storage.LogCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	runIDs, err := querySlice(ctx, s.db, scanString, `
		select distinct l.run_id
		from automation_run_logs l
		join automation_runs r on r.id = l.run_id
		where r.status in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out')
		limit $1
	`, batchSize)
	if err != nil {
		return stats, err
	}
	for _, runID := range runIDs {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		deleted, rawBytes, compressedBytes, compacted, err := s.compactAutomationRunLogs(ctx, runID)
		if err != nil {
			return stats, err
		}
		if compacted {
			stats.AutomationRunsCompacted++
			stats.AutomationLogRowsDeleted += deleted
			stats.RawBytesArchived += rawBytes
			stats.CompressedBytesWritten += compressedBytes
		}
	}
	return stats, nil
}

func (s *AutomationStore) listArchivedAndSQLAutomationRunLogs(ctx context.Context, runID string, afterSeq int64, limit int) ([]storage.AutomationRunLog, bool, error) {
	if s.objects == nil {
		return nil, false, nil
	}
	var (
		objectKey   string
		archivedSeq int64
	)
	if err := s.db.QueryRowContext(ctx, `
		select log_object_key, log_archived_seq
		from automation_runs
		where id = $1
	`, runID).Scan(&objectKey, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, true, nil
		}
		return nil, false, err
	}
	if objectKey == "" {
		return nil, false, nil
	}

	var out []storage.AutomationRunLog
	if afterSeq < archivedSeq {
		entries, err := storage.ReadArchivedLogs(ctx, s.objects, objectKey)
		if err != nil {
			return nil, true, err
		}
		for _, e := range entries {
			if e.Seq <= afterSeq {
				continue
			}
			out = append(out, storage.AutomationRunLog{
				RunID:     runID,
				Seq:       e.Seq,
				Stream:    e.Stream,
				Chunk:     e.Chunk,
				CreatedAt: e.CreatedAt,
			})
			if len(out) >= limit {
				return out, true, nil
			}
		}
	}

	remaining := limit - len(out)
	if remaining <= 0 {
		return out, true, nil
	}
	sqlAfter := afterSeq
	if archivedSeq > sqlAfter {
		sqlAfter = archivedSeq
	}
	rows, err := s.db.QueryContext(ctx, `
		select run_id, seq, stream, chunk, created_at
		from automation_run_logs
		where run_id = $1 and seq > $2
		order by seq asc
		limit $3
	`, runID, sqlAfter, remaining)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	for rows.Next() {
		var log storage.AutomationRunLog
		if err := rows.Scan(&log.RunID, &log.Seq, &log.Stream, &log.Chunk, &log.CreatedAt); err != nil {
			return nil, true, err
		}
		out = append(out, log)
	}
	return out, true, rows.Err()
}
