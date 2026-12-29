package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const (
	defaultSQLCompactionBatchSize = 100
	sqlPruneSingleKeyChunkSize    = 500
	sqlPruneCompositeKeyChunkSize = 200
)

// CompactSQLStorage runs one bounded maintenance pass across all SQL offload
// and pruning targets:
//  1. Prunes processed outbox rows older than outboxBefore.
//  2. Prunes published/failed pending_publish rows older than pendingBefore.
//  3. Prunes expired sessions, old read/unread notifications, old terminal
//     workflow_runs (and their archived log objects) for closed or orphaned
//     changesets, and old blame_snapshots (and their offloaded objects).
//  4. Offloads remaining blame_snapshots bytea blobs to object storage.
//  5. Offloads remaining patchsets heavy JSONB columns to object storage.
func (d *DB) CompactSQLStorage(ctx context.Context, batchSize int, outboxBefore, pendingBefore time.Time) (storage.SQLCompactionStats, error) {
	var stats storage.SQLCompactionStats
	if d == nil {
		return stats, nil
	}
	if batchSize <= 0 {
		batchSize = defaultSQLCompactionBatchSize
	}
	pruneLimit := batchSize * 10
	if pruneLimit > 2000 {
		pruneLimit = 2000
	}
	now := time.Now().UTC()

	if !outboxBefore.IsZero() {
		deleted, err := d.pruneProcessedOutboxBatch(ctx, outboxBefore, pruneLimit)
		stats.OutboxRowsDeleted += deleted
		if err != nil {
			return stats, err
		}
		deadDeleted, err := d.pruneFailedOutboxBatch(ctx, outboxBefore, pruneLimit)
		stats.OutboxRowsDeleted += deadDeleted
		if err != nil {
			return stats, err
		}
	}
	if !pendingBefore.IsZero() {
		deleted, err := d.pruneFinishedPendingPublishBatch(ctx, pendingBefore, pruneLimit)
		stats.PendingPublishRowsDeleted += deleted
		if err != nil {
			return stats, err
		}
	}
	if deleted, err := d.pruneExpiredSessionsBatch(ctx, now, pruneLimit); err != nil {
		stats.SessionsDeleted += deleted
		return stats, err
	} else {
		stats.SessionsDeleted += deleted
	}
	if deleted, err := d.pruneNotificationsBatch(
		ctx,
		now.Add(-storage.DefaultReadNotificationRetention),
		now.Add(-storage.DefaultUnreadNotificationRetention),
		pruneLimit,
	); err != nil {
		stats.NotificationsDeleted += deleted
		return stats, err
	} else {
		stats.NotificationsDeleted += deleted
	}
	wfCutoff := now.Add(-storage.DefaultWorkflowRunRetention)
	if deleted, err := d.pruneOldWorkflowRunsBatch(ctx, wfCutoff, batchSize); err != nil {
		stats.WorkflowRunsDeleted += deleted
		return stats, err
	} else {
		stats.WorkflowRunsDeleted += deleted
	}
	if deleted, err := d.pruneOldBlameSnapshotsBatch(ctx, now.Add(-storage.DefaultBlameSnapshotRetention), batchSize); err != nil {
		stats.BlameSnapshotsDeleted += deleted
		return stats, err
	} else {
		stats.BlameSnapshotsDeleted += deleted
	}
	if d.landQueue != nil {
		if _, err := d.landQueue.PruneTerminalLandQueueEntries(ctx, now.Add(-storage.DefaultLandQueueRetention), pruneLimit); err != nil {
			return stats, err
		}
	}
	if d.logObjects == nil {
		return stats, nil
	}

	if d.blames != nil {
		blameStats, err := d.blames.compactBlameSnapshotsBatch(ctx, batchSize)
		stats.Add(blameStats)
		if err != nil {
			return stats, err
		}
	}
	if d.changesets != nil {
		psStats, err := d.changesets.compactPatchsetPayloadsBatch(ctx, batchSize)
		stats.Add(psStats)
		if err != nil {
			return stats, err
		}
	}
	return stats, nil
}

func (d *DB) pruneProcessedOutboxBatch(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	rows, err := d.db.QueryContext(ctx, `
		select id
		from outbox
		where processed_at is not null
		  and processed_at < $1
		order by processed_at asc, id asc
		limit $2
	`, before.UTC(), limit)
	if err != nil {
		return 0, err
	}
	var ids []any
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res, err := d.db.ExecContext(ctx, `delete from outbox where id in (`+sqldb.InClause(1, len(ids))+`)`, ids...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (d *DB) pruneFailedOutboxBatch(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	rows, err := d.db.QueryContext(ctx, `
		select id
		from outbox
		where failed_at is not null
		  and failed_at < $1
		order by failed_at asc, id asc
		limit $2
	`, before.UTC(), limit)
	if err != nil {
		return 0, err
	}
	var ids []any
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	res, err := d.db.ExecContext(ctx, `delete from outbox where id in (`+sqldb.InClause(1, len(ids))+`)`, ids...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (d *DB) pruneFinishedPendingPublishBatch(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	ids, err := querySlice(ctx, d.db, scanString, `
		select id
		from pending_publish
		where status in ('published', 'failed')
		  and updated_at < $1
		order by updated_at asc
		limit $2
	`, before.UTC(), limit)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	res, err := d.db.ExecContext(ctx, `delete from pending_publish where id in (`+inSQL+`)`, inArgs...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (d *DB) pruneExpiredSessionsBatch(ctx context.Context, now time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	cutoff := now.UTC()
	ids, err := querySlice(ctx, d.db, scanString, `
		select id
		from sessions
		where expires_at < $1
		order by expires_at asc
		limit $2
	`, cutoff, limit)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	var deleted int64
	err = sqldb.ChunkSlice(ids, sqlPruneSingleKeyChunkSize, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := make([]any, 0, 1+len(inArgs))
		args = append(args, cutoff)
		args = append(args, inArgs...)
		res, err := d.db.ExecContext(ctx, `delete from sessions where expires_at < $1 and id in (`+inSQL+`)`, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted += n
		return nil
	})
	return deleted, err
}

func (d *DB) pruneNotificationsBatch(ctx context.Context, readBefore, unreadBefore time.Time, limit int) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var deleted int64
	if !unreadBefore.IsZero() {
		cutoff := unreadBefore.UTC()
		ids, err := querySlice(ctx, d.db, scanString, `
			select id
			from notifications
			where created_at < $1
			order by created_at asc
			limit $2
		`, cutoff, limit)
		if err != nil {
			return deleted, err
		}
		if len(ids) > 0 {
			if err := sqldb.ChunkSlice(ids, sqlPruneSingleKeyChunkSize, func(chunk []string) error {
				inSQL, inArgs := inClauseStrings(2, chunk)
				args := make([]any, 0, 1+len(inArgs))
				args = append(args, cutoff)
				args = append(args, inArgs...)
				res, err := d.db.ExecContext(ctx, `delete from notifications where created_at < $1 and id in (`+inSQL+`)`, args...)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				deleted += n
				return nil
			}); err != nil {
				return deleted, err
			}
		}
	}
	remaining := limit - int(deleted)
	if remaining <= 0 || readBefore.IsZero() {
		return deleted, nil
	}
	cutoff := readBefore.UTC()
	ids, err := querySlice(ctx, d.db, scanString, `
		select id
		from notifications
		where read_at is not null
		  and created_at < $1
		order by created_at asc
		limit $2
	`, cutoff, remaining)
	if err != nil || len(ids) == 0 {
		return deleted, err
	}
	err = sqldb.ChunkSlice(ids, sqlPruneSingleKeyChunkSize, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := make([]any, 0, 1+len(inArgs))
		args = append(args, cutoff)
		args = append(args, inArgs...)
		res, err := d.db.ExecContext(ctx, `delete from notifications where read_at is not null and created_at < $1 and id in (`+inSQL+`)`, args...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted += n
		return nil
	})
	return deleted, err
}

func (d *DB) pruneOldWorkflowRunsBatch(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 || before.IsZero() {
		return 0, nil
	}
	cutoff := before.UTC()
	type wfCandidate struct {
		id           string
		logObjectKey string
	}
	candidates, err := querySlice(ctx, d.db, func(rows *sql.Rows) (wfCandidate, error) {
		var c wfCandidate
		var lk sql.NullString
		err := rows.Scan(&c.id, &lk)
		c.logObjectKey = lk.String
		return c, err
	}, `
		select wr.id, wr.log_object_key
		from workflow_runs wr
		left join changesets c on c.id = wr.changeset_id
		where wr.phase = 'completed'
		  and coalesce(wr.finished_at, wr.updated_at) < $1
		  and (wr.changeset_id is null or c.id is null or lower(c.status) in ('submitted', 'abandoned', 'discarded', 'terminal_discarded', 'terminal-discarded'))
		order by coalesce(wr.finished_at, wr.updated_at) asc
		limit $2
	`, cutoff, limit)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	ids := make([]string, 0, len(candidates))
	logKeys := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.id)
		if c.logObjectKey != "" && c.logObjectKey != storage.EmptyObjectKeySentinel {
			logKeys = append(logKeys, c.logObjectKey)
		}
	}
	if err := storage.DeleteArchivedObjects(ctx, d.logObjects, logKeys); err != nil {
		return 0, err
	}
	var deleted int64
	if err := execInTx(ctx, d.db, func(tx *sql.Tx) error {
		deleted = 0
		if err := sqldb.ChunkSlice(ids, sqlPruneSingleKeyChunkSize, func(chunk []string) error {
			inSQL, inArgs := inClauseStrings(1, chunk)
			_, _ = tx.ExecContext(ctx, `update workflow_runs set rerun_of = null where rerun_of in (`+inSQL+`)`, inArgs...)
			_, _ = tx.ExecContext(ctx, `update workflow_runs set superseded_by_run_id = null where superseded_by_run_id in (`+inSQL+`)`, inArgs...)
			_, _ = tx.ExecContext(ctx, `update check_evidence set run_id = null where run_id in (`+inSQL+`)`, inArgs...)
			res, err := tx.ExecContext(ctx, `delete from workflow_runs where id in (`+inSQL+`)`, inArgs...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			deleted += n
			return nil
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		return 0, err
	}
	return deleted, nil
}

func (d *DB) pruneOldBlameSnapshotsBatch(ctx context.Context, before time.Time, limit int) (int64, error) {
	if limit <= 0 || before.IsZero() {
		return 0, nil
	}
	cutoff := before.UTC()
	type blameCandidate struct {
		commitID  string
		path      string
		objectKey string
	}
	var (
		query string
		args  []any
	)
	if d.logObjects == nil {
		query = `
			select commit_id, path, object_key
			from blame_snapshots
			where created_at < $1
			  and object_key in ('', $2)
			order by created_at asc
			limit $3
		`
		args = []any{cutoff, storage.EmptyObjectKeySentinel, limit}
	} else {
		query = `
			select commit_id, path, object_key
			from blame_snapshots
			where created_at < $1
			order by created_at asc
			limit $2
		`
		args = []any{cutoff, limit}
	}
	candidates, err := querySlice(ctx, d.db, func(rows *sql.Rows) (blameCandidate, error) {
		var c blameCandidate
		err := rows.Scan(&c.commitID, &c.path, &c.objectKey)
		return c, err
	}, query, args...)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	objectKeys := make([]string, 0, len(candidates))
	for _, c := range candidates {
		if c.objectKey != "" && c.objectKey != storage.EmptyObjectKeySentinel {
			objectKeys = append(objectKeys, c.objectKey)
		}
	}
	if err := storage.DeleteArchivedObjects(ctx, d.logObjects, objectKeys); err != nil {
		return 0, err
	}
	var deleted int64
	err = sqldb.ChunkSlice(candidates, sqlPruneCompositeKeyChunkSize, func(chunk []blameCandidate) error {
		delArgs := make([]any, 0, 1+len(chunk)*2)
		delArgs = append(delArgs, cutoff)
		for _, c := range chunk {
			delArgs = append(delArgs, c.commitID, c.path)
		}
		res, err := d.db.ExecContext(ctx, `
			delete from blame_snapshots
			where created_at < $1
			  and (commit_id, path) in (`+sqldb.ValuesClause(2, len(chunk), 2)+`)
		`, delArgs...)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		deleted += n
		return nil
	})
	return deleted, err
}

func (s *BlameStore) compactBlameSnapshotsBatch(ctx context.Context, batchSize int) (storage.SQLCompactionStats, error) {
	var stats storage.SQLCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	type blameRow struct {
		commitID string
		path     string
		data     []byte
	}
	rows, err := s.db.QueryContext(ctx, `
		select commit_id, path, data
		from blame_snapshots
		where octet_length(data) > 0
		limit $1
	`, batchSize)
	if err != nil {
		return stats, err
	}
	var batch []blameRow
	for rows.Next() {
		var r blameRow
		if err := rows.Scan(&r.commitID, &r.path, &r.data); err != nil {
			_ = rows.Close()
			return stats, err
		}
		batch = append(batch, r)
	}
	if err := rows.Close(); err != nil {
		return stats, err
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	for _, r := range batch {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		key := storage.BlameSnapshotObjectKey(r.commitID, r.path)
		// blame_snapshots.data is already gzip-compressed JSON.
		if err := s.objects.Put(ctx, key, bytes.NewReader(r.data)); err != nil {
			return stats, fmt.Errorf("put blame snapshot %s: %w", key, err)
		}
		if _, err := s.db.ExecContext(ctx, `
			update blame_snapshots
			set object_key = $3, data = $4
			where commit_id = $1 and path = $2
		`, r.commitID, r.path, key, []byte{}); err != nil {
			return stats, fmt.Errorf("clear blame_snapshots.data for %s %s: %w", r.commitID, r.path, err)
		}
		stats.BlameSnapshotsOffloaded++
		stats.RawBytesOffloaded += int64(len(r.data))
		stats.CompressedBytesWritten += int64(len(r.data))
	}
	return stats, nil
}

func jsonTextLengthExpr(db *sql.DB, col string) string {
	if isMySQLDB(db) {
		return "octet_length(coalesce(cast(" + col + " as char), ''))"
	}
	return "octet_length(coalesce(cast(" + col + " as text), ''))"
}

func (s *ChangesetStore) compactPatchsetPayloadsBatch(ctx context.Context, batchSize int) (storage.SQLCompactionStats, error) {
	var stats storage.SQLCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	type psRow struct {
		id      string
		payload storage.ArchivedPatchsetPayload
	}
	payloadLenExpr := strings.Join([]string{
		jsonTextLengthExpr(s.db, "changed_paths"),
		jsonTextLengthExpr(s.db, "file_edits"),
		jsonTextLengthExpr(s.db, "coverage"),
		jsonTextLengthExpr(s.db, "path_bases"),
		jsonTextLengthExpr(s.db, "read_set"),
		jsonTextLengthExpr(s.db, "write_set"),
		jsonTextLengthExpr(s.db, "conflicts"),
	}, " + ")
	rows, err := s.db.QueryContext(ctx, `
		select id, changed_paths, file_edits, coverage, path_bases, read_set, write_set, conflicts
		from patchsets
		where payload_object_key = ''
		  and (`+payloadLenExpr+`) >= $1
		limit $2
	`, storage.MinOffloadPayloadBytes, batchSize)
	if err != nil {
		return stats, err
	}
	var batch []psRow
	for rows.Next() {
		var r psRow
		if err := rows.Scan(
			&r.id,
			jsonCol(&r.payload.ChangedPaths),
			jsonCol(&r.payload.FileEdits),
			jsonCol(&r.payload.Coverage),
			jsonCol(&r.payload.PathBases),
			jsonCol(&r.payload.ReadSet),
			jsonCol(&r.payload.WriteSet),
			jsonCol(&r.payload.Conflicts),
		); err != nil {
			_ = rows.Close()
			return stats, err
		}
		batch = append(batch, r)
	}
	if err := rows.Close(); err != nil {
		return stats, err
	}
	if err := rows.Err(); err != nil {
		return stats, err
	}
	for _, r := range batch {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		key, rawBytes, compressedBytes, err := storage.WriteArchivedPatchsetPayload(ctx, s.objects, r.id, r.payload)
		if err != nil {
			return stats, err
		}
		if key == "" {
			continue
		}
		if _, err := s.db.ExecContext(ctx, `
			update patchsets
			set payload_object_key = $2,
			    changed_paths = '[]',
			    file_edits = '[]',
			    coverage = '[]',
			    path_bases = '[]',
			    read_set = '[]',
			    write_set = '[]',
			    conflicts = '[]'
			where id = $1 and payload_object_key = ''
		`, r.id, key); err != nil {
			return stats, fmt.Errorf("clear patchsets payload for %s: %w", r.id, err)
		}
		stats.PatchsetsOffloaded++
		stats.RawBytesOffloaded += rawBytes
		stats.CompressedBytesWritten += compressedBytes
	}
	return stats, nil
}
