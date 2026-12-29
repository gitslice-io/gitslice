package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

const defaultLogCompactionBatchSize = 100

// SetLogObjectStore configures object storage for offloading completed
// workflow_run_logs, blame_snapshots, and patchset payloads out of SQL.
func (d *DB) SetLogObjectStore(store objectstore.Store) {
	if d == nil {
		return
	}
	d.logObjects = store
	if d.workflows != nil {
		d.workflows.objects = store
	}
	if d.blames != nil {
		d.blames.objects = store
	}
	if d.changesets != nil {
		d.changesets.objects = store
	}
}

// CompactRunLogs archives up to batchSize completed workflow runs that still
// have rows in workflow_run_logs, deleting the archived SQL rows once written
// to object storage.
func (d *DB) CompactRunLogs(ctx context.Context, batchSize int) (storage.LogCompactionStats, error) {
	var stats storage.LogCompactionStats
	if d == nil || d.logObjects == nil || d.workflows == nil {
		return stats, nil
	}
	if batchSize <= 0 {
		batchSize = defaultLogCompactionBatchSize
	}
	return d.workflows.compactCompletedRunLogsBatch(ctx, batchSize)
}

func (s *WorkflowV2Store) compactWorkflowRunLogs(ctx context.Context, runID string) (rowsDeleted, rawBytes, compressedBytes int64, compacted bool, err error) {
	if s.objects == nil {
		return 0, 0, 0, false, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return 0, 0, 0, false, nil
	}
	var existingKey sql.NullString
	var archivedSeq int64
	if err := s.db.QueryRowContext(ctx, `
		select log_object_key, log_archived_seq
		from workflow_runs
		where id = $1
	`, runID).Scan(&existingKey, &archivedSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}

	sqlEntries, err := s.readSQLWorkflowRunLogEntries(ctx, runID)
	if err != nil {
		return 0, 0, 0, false, err
	}
	if len(sqlEntries) == 0 {
		return 0, 0, 0, false, nil
	}
	maxSQLSeq := sqlEntries[len(sqlEntries)-1].Seq

	var baseEntries []storage.ArchivedLogEntry
	if existingKey.Valid && existingKey.String != "" {
		baseEntries, err = storage.ReadArchivedLogs(ctx, s.objects, existingKey.String)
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

	key := storage.WorkflowRunLogObjectKey(runID, maxArchivedSeq)
	rawBytes, compressedBytes, err = storage.WriteArchivedLogs(ctx, s.objects, key, merged)
	if err != nil {
		return 0, 0, 0, false, err
	}
	if _, err := s.db.ExecContext(ctx, `
		update workflow_runs
		set log_object_key = $2,
		    log_archived_seq = case when log_archived_seq > $3 then log_archived_seq else $3 end
		where id = $1
	`, runID, key, maxArchivedSeq); err != nil {
		return 0, 0, 0, false, fmt.Errorf("update workflow_runs log_object_key for %s: %w", runID, err)
	}
	res, err := s.db.ExecContext(ctx, `
		delete from workflow_run_logs
		where run_id = $1 and seq <= $2
	`, runID, maxSQLSeq)
	if err != nil {
		return 0, 0, 0, false, fmt.Errorf("delete compacted workflow_run_logs for %s: %w", runID, err)
	}
	if existingKey.Valid && existingKey.String != "" && existingKey.String != key {
		_ = s.objects.Delete(ctx, existingKey.String)
	}
	rowsDeleted, _ = res.RowsAffected()
	return rowsDeleted, rawBytes, compressedBytes, true, nil
}

func (s *WorkflowV2Store) readSQLWorkflowRunLogEntries(ctx context.Context, runID string) ([]storage.ArchivedLogEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		select seq, stream, chunk, created_at
		from workflow_run_logs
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

func (s *WorkflowV2Store) compactCompletedRunLogsBatch(ctx context.Context, batchSize int) (storage.LogCompactionStats, error) {
	var stats storage.LogCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	runIDs, err := querySlice(ctx, s.db, scanString, `
		select distinct l.run_id
		from workflow_run_logs l
		join workflow_runs r on r.id = l.run_id
		where r.phase = 'completed'
		limit $1
	`, batchSize)
	if err != nil {
		return stats, err
	}
	for _, runID := range runIDs {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		deleted, rawBytes, compressedBytes, compacted, err := s.compactWorkflowRunLogs(ctx, runID)
		if err != nil {
			return stats, err
		}
		if compacted {
			stats.WorkflowRunsCompacted++
			stats.WorkflowLogRowsDeleted += deleted
			stats.RawBytesArchived += rawBytes
			stats.CompressedBytesWritten += compressedBytes
		}
	}
	return stats, nil
}
