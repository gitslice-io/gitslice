package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const defaultSQLCompactionBatchSize = 100

// CompactSQLStorage runs one bounded maintenance pass across all SQL offload
// and pruning targets:
//  1. Prunes processed outbox rows older than outboxBefore.
//  2. Prunes published/failed pending_publish rows older than pendingBefore.
//  3. Offloads remaining blame_snapshots bytea blobs to object storage.
//  4. Offloads remaining patchsets heavy JSONB columns to object storage.
//  5. Deduplicates/offloads automation_runs.spec and completed
//     automation_runs.{payload,state,outputs} to object storage.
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

	if !outboxBefore.IsZero() {
		deleted, err := d.pruneProcessedOutboxBatch(ctx, outboxBefore, pruneLimit)
		stats.OutboxRowsDeleted += deleted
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
	if d.automations != nil {
		specStats, err := d.automations.compactAutomationSpecsBatch(ctx, batchSize)
		stats.Add(specStats)
		if err != nil {
			return stats, err
		}
		dataStats, err := d.automations.compactAutomationDataBatch(ctx, batchSize)
		stats.Add(dataStats)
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
		order by id asc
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

func (s *AutomationStore) compactAutomationSpecsBatch(ctx context.Context, batchSize int) (storage.SQLCompactionStats, error) {
	var stats storage.SQLCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	type specRow struct {
		id   string
		spec []byte
	}
	rows, err := s.db.QueryContext(ctx, `
		select id, spec
		from automation_runs
		where spec_object_key = ''
		limit $1
	`, batchSize)
	if err != nil {
		return stats, err
	}
	var batch []specRow
	for rows.Next() {
		var r specRow
		if err := rows.Scan(&r.id, &r.spec); err != nil {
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
	writtenSpecs := map[string]struct{}{}
	for _, r := range batch {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		var (
			key             string
			rawBytes        int64
			compressedBytes int64
		)
		if storage.IsEmptyJSONBytes(r.spec) {
			key = storage.EmptyObjectKeySentinel
		} else {
			candidateKey := storage.AutomationSpecObjectKey(r.spec)
			if _, ok := writtenSpecs[candidateKey]; ok {
				key = candidateKey
			} else {
				var werr error
				key, rawBytes, compressedBytes, werr = storage.WriteArchivedAutomationSpec(ctx, s.objects, r.spec)
				if werr != nil {
					return stats, werr
				}
				writtenSpecs[key] = struct{}{}
			}
		}
		if _, err := s.db.ExecContext(ctx, `
			update automation_runs
			set spec_object_key = $2, spec = '{}'
			where id = $1 and spec_object_key = ''
		`, r.id, key); err != nil {
			return stats, fmt.Errorf("clear automation_runs.spec for %s: %w", r.id, err)
		}
		stats.AutomationSpecsOffloaded++
		stats.RawBytesOffloaded += rawBytes
		stats.CompressedBytesWritten += compressedBytes
	}
	return stats, nil
}

func (s *AutomationStore) compactAutomationRunData(ctx context.Context, runID string) (rawBytes, compressedBytes int64, compacted bool, err error) {
	if s.objects == nil {
		return 0, 0, false, nil
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return 0, 0, false, nil
	}
	var (
		status     string
		dataKey    string
		payloadRaw []byte
		stateRaw   []byte
		outputsRaw []byte
	)
	if err := s.db.QueryRowContext(ctx, `
		select status, data_object_key, payload, state, outputs
		from automation_runs
		where id = $1
	`, runID).Scan(&status, &dataKey, &payloadRaw, &stateRaw, &outputsRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	if dataKey != "" || !storage.AutomationRunFinal(status) {
		return 0, 0, false, nil
	}
	var outputs map[string]string
	if len(outputsRaw) > 0 {
		_ = json.Unmarshal(outputsRaw, &outputs)
	}
	archived := storage.ArchivedAutomationData{
		Outputs: outputs,
	}
	if !storage.IsEmptyJSONBytes(payloadRaw) {
		archived.Payload = payloadRaw
	}
	if !storage.IsEmptyJSONBytes(stateRaw) {
		archived.State = stateRaw
	}
	key, rawBytes, compressedBytes, err := storage.WriteArchivedAutomationData(ctx, s.objects, runID, archived)
	if err != nil {
		return 0, 0, false, err
	}
	if key == "" {
		return 0, 0, false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		update automation_runs
		set data_object_key = $2, payload = '{}', state = null, outputs = '{}'
		where id = $1 and data_object_key = ''
	`, runID, key)
	if err != nil {
		return 0, 0, false, fmt.Errorf("clear automation_runs data for %s: %w", runID, err)
	}
	n, _ := res.RowsAffected()
	return rawBytes, compressedBytes, n > 0, nil
}

func (s *AutomationStore) compactAutomationDataBatch(ctx context.Context, batchSize int) (storage.SQLCompactionStats, error) {
	var stats storage.SQLCompactionStats
	if s.objects == nil || batchSize <= 0 {
		return stats, nil
	}
	dataLenExpr := strings.Join([]string{
		jsonTextLengthExpr(s.db, "payload"),
		jsonTextLengthExpr(s.db, "state"),
		jsonTextLengthExpr(s.db, "outputs"),
	}, " + ")
	runIDs, err := querySlice(ctx, s.db, scanString, `
		select id
		from automation_runs
		where status in ('succeeded', 'failed', 'errored', 'canceled', 'timed_out')
		  and data_object_key = ''
		  and (`+dataLenExpr+`) >= $1
		limit $2
	`, storage.MinOffloadPayloadBytes, batchSize)
	if err != nil {
		return stats, err
	}
	for _, runID := range runIDs {
		if ctx.Err() != nil {
			return stats, ctx.Err()
		}
		rawBytes, compressedBytes, compacted, err := s.compactAutomationRunData(ctx, runID)
		if err != nil {
			return stats, err
		}
		if compacted {
			stats.AutomationDataOffloaded++
			stats.RawBytesOffloaded += rawBytes
			stats.CompressedBytesWritten += compressedBytes
		}
	}
	return stats, nil
}
