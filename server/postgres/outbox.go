package postgres

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func importEntityID(kind, p string) string {
	prefix := ""
	if len(kind) > 0 {
		prefix = kind[:1]
	}
	sum := md5.Sum([]byte(p))
	return "ent_imp_" + prefix + "_" + hex.EncodeToString(sum[:])
}

func accountSlugFromPath(p string) string {
	trimmed := strings.TrimLeft(p, "/")
	if trimmed == "" {
		return ""
	}
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		return trimmed[:idx]
	}
	return trimmed
}

func loadAccountIDsByPathTx(ctx context.Context, tx *sql.Tx, paths []string) (map[string]string, error) {
	slugSet := map[string]struct{}{}
	for _, p := range paths {
		if slug := accountSlugFromPath(p); slug != "" {
			slugSet[slug] = struct{}{}
		}
	}
	if len(slugSet) == 0 {
		return map[string]string{}, nil
	}
	slugs := make([]string, 0, len(slugSet))
	for s := range slugSet {
		slugs = append(slugs, s)
	}
	args := sqldb.AppendStrings(nil, slugs)
	rows, err := tx.QueryContext(ctx, `
		select slug, id
		from accounts
		where slug in (`+sqldb.InClause(1, len(slugs))+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string, len(slugs))
	for rows.Next() {
		var slug, id string
		if err := rows.Scan(&slug, &id); err != nil {
			return nil, err
		}
		out[slug] = id
	}
	return out, rows.Err()
}

type outboxRowError struct {
	id  int64
	err error
}

func (e outboxRowError) Error() string {
	return fmt.Sprintf("outbox row %d failed: %v", e.id, e.err)
}

func (e outboxRowError) Unwrap() error {
	return e.err
}

const (
	outboxTxBatchLimit = 64
	maxOutboxAttempts  = 10
)

// ListUnprocessedOutboxRefs returns up to limit distinct target_ref values
// that currently have unprocessed, non-failed outbox rows, ordered by oldest
// outbox row id first.
func (s *RepositoryStore) ListUnprocessedOutboxRefs(ctx context.Context, limit int) ([]string, error) {
	return listUnprocessedOutboxRefs(ctx, s.db, limit)
}

// ListUnprocessedOutboxRefs returns up to limit distinct target_ref values
// that currently have unprocessed, non-failed outbox rows.
func (s *ChangesetStore) ListUnprocessedOutboxRefs(ctx context.Context, limit int) ([]string, error) {
	return listUnprocessedOutboxRefs(ctx, s.db, limit)
}

func listUnprocessedOutboxRefs(ctx context.Context, db *sql.DB, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 64
	}
	rows, err := db.QueryContext(ctx, `
		select target_ref
		from outbox
		where processed_at is null
		  and failed_at is null
		group by target_ref
		order by min(id)
		limit $1
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

func (s *ChangesetStore) ProcessOutbox(ctx context.Context, limit int) (storage.OutboxProcessResult, error) {
	if limit <= 0 {
		limit = 64
	}
	refs, err := s.ListUnprocessedOutboxRefs(ctx, limit)
	if err != nil {
		return storage.OutboxProcessResult{}, err
	}
	var result storage.OutboxProcessResult
	seenCommits := map[string]struct{}{}
	for _, targetRef := range refs {
		remaining := limit - (result.Processed + result.Failed)
		if remaining <= 0 {
			break
		}
		step, err := s.ProcessOutboxForRef(ctx, targetRef, remaining)
		if err != nil {
			return result, err
		}
		result.Processed += step.Processed
		result.Failed += step.Failed
		for _, commitID := range step.CommitIDs {
			if _, ok := seenCommits[commitID]; !ok {
				seenCommits[commitID] = struct{}{}
				result.CommitIDs = append(result.CommitIDs, commitID)
			}
		}
	}
	return result, nil
}

// ProcessOutboxForRef drains up to limit unprocessed outbox rows for a single
// targetRef under a per-ref lock (__tx_lock:outbox:<targetRef>) so concurrent
// accounts never block each other.
func (s *ChangesetStore) ProcessOutboxForRef(ctx context.Context, targetRef string, limit int) (storage.OutboxProcessResult, error) {
	if limit <= 0 {
		limit = 64
	}
	var result storage.OutboxProcessResult
	var lastID int64
	seenCommits := map[string]struct{}{}
	for result.Processed+result.Failed < limit {
		remaining := limit - (result.Processed + result.Failed)
		chunkLimit := min(remaining, outboxTxBatchLimit)
		step, err := s.processOutboxBatchForRef(ctx, targetRef, lastID, chunkLimit)
		if err != nil {
			return result, err
		}
		result.Processed += step.processed
		result.Failed += step.failed
		for _, commitID := range step.commitIDs {
			if _, ok := seenCommits[commitID]; !ok {
				seenCommits[commitID] = struct{}{}
				result.CommitIDs = append(result.CommitIDs, commitID)
			}
		}
		if step.count == 0 || step.failed > 0 {
			return result, nil
		}
		lastID = step.lastID
		if step.count < chunkLimit {
			return result, nil
		}
	}
	return result, nil
}

type outboxBatchStep struct {
	lastID    int64
	count     int
	processed int
	failed    int
	commitIDs []string
}

func (s *ChangesetStore) processOutboxBatchForRef(ctx context.Context, targetRef string, lastID int64, limit int) (outboxBatchStep, error) {
	type rawOutboxRow struct {
		id      int64
		kind    string
		payload []byte
	}
	// Optimistically pre-hydrate offloaded Patchset payloads for the next
	// batch outside the locked write transaction so getPatchsetTx does not hit
	// object storage (R2/S3) while holding worker_leases + outbox row locks.
	prehydrated := s.prehydrateOutboxPatchsets(ctx, targetRef, lastID, limit)

	d := dialectForDB(s.db)
	return inTx(ctx, s.db, func(tx *sql.Tx) (outboxBatchStep, error) {
		if err := lockOutboxProcessorForRefTx(ctx, tx, d, targetRef); err != nil {
			return outboxBatchStep{}, err
		}
		rows, err := tx.QueryContext(ctx, `
			select id, kind, payload
			from outbox
			where processed_at is null
			  and failed_at is null
			  and target_ref = $1
			  and id > $2
			order by id
			limit $3
			for update skip locked
		`, targetRef, lastID, limit)
		if err != nil {
			return outboxBatchStep{}, err
		}
		var batch []rawOutboxRow
		for rows.Next() {
			var row rawOutboxRow
			if err := rows.Scan(&row.id, &row.kind, &row.payload); err != nil {
				_ = rows.Close()
				return outboxBatchStep{}, err
			}
			batch = append(batch, row)
		}
		if err := rows.Close(); err != nil {
			return outboxBatchStep{}, err
		}
		if len(batch) == 0 {
			return outboxBatchStep{}, nil
		}

		// Best-effort batch pre-hydration for any rows that arrived after the
		// optimistic pre-fetch, before entering the per-row savepoint loop.
		var missingPatchsetIDs []string
		for _, row := range batch {
			if row.kind != outboxKindCommitPublished {
				continue
			}
			var probe struct {
				PatchsetID string `json:"patchset_id"`
			}
			if decodeJSON(row.payload, &probe) == nil && probe.PatchsetID != "" {
				if _, ok := prehydrated[probe.PatchsetID]; !ok {
					missingPatchsetIDs = append(missingPatchsetIDs, probe.PatchsetID)
				}
			}
		}
		if len(missingPatchsetIDs) > 0 {
			if loaded, loadErr := s.getPatchsets(ctx, tx, missingPatchsetIDs); loadErr == nil {
				if prehydrated == nil {
					prehydrated = loaded
				} else {
					for id, ps := range loaded {
						prehydrated[id] = ps
					}
				}
			}
		}

		step := outboxBatchStep{count: len(batch)}
		succeededIDs := make([]int64, 0, len(batch))
		var lastMaterializedRowID int64
		var lastMaterializedCommitID string
		for _, row := range batch {
			step.lastID = row.id
			var refProbe struct {
				TargetRef string `json:"target_ref"`
				CommitID  string `json:"commit_id"`
			}
			_ = decodeJSON(row.payload, &refProbe)
			if _, err := tx.ExecContext(ctx, `savepoint outbox_apply`); err != nil {
				return step, err
			}
			materializedCommitID, err := s.applyOutboxRowTx(ctx, tx, row.kind, row.payload, prehydrated)
			if err != nil {
				if _, rollbackErr := tx.ExecContext(ctx, `rollback to savepoint outbox_apply`); rollbackErr != nil {
					return step, fmt.Errorf("rollback failed outbox row %d apply: %w", row.id, rollbackErr)
				}
				if _, attemptsErr := tx.ExecContext(ctx, `
					update outbox
					set attempts = attempts + 1,
					    last_error = $2,
					    failed_at = case when attempts + 1 >= $3 then now() else failed_at end
					where id = $1
					  and processed_at is null
				`, row.id, err.Error(), maxOutboxAttempts); attemptsErr != nil {
					return step, fmt.Errorf("increment outbox attempts after row failure: %w", attemptsErr)
				}
				step.failed++
				// Preserve strict per-ref FIFO order so a later commit never
				// advances ref_materialized_heads past an unapplied commit.
				break
			}
			if _, err := tx.ExecContext(ctx, `release savepoint outbox_apply`); err != nil {
				return step, err
			}
			succeededIDs = append(succeededIDs, row.id)
			if materializedCommitID != "" {
				lastMaterializedRowID = row.id
				lastMaterializedCommitID = materializedCommitID
			}
			if refProbe.CommitID != "" {
				step.commitIDs = append(step.commitIDs, refProbe.CommitID)
			}
			step.processed++
		}
		if len(succeededIDs) > 0 {
			if err := sqldb.ChunkSlice(succeededIDs, 1000, func(chunk []int64) error {
				inSQL, args := inClauseInt64s(1, chunk)
				_, err := tx.ExecContext(ctx, `
					update outbox
					set processed_at = now()
					where id in (`+inSQL+`)
				`, args...)
				return err
			}); err != nil {
				return step, err
			}
		}
		// Advance ref_materialized_heads once for the highest contiguous
		// processed commit in the batch, after marking succeededIDs processed
		// so hasEarlierUnprocessedOutboxTx only sees genuinely unapplied or
		// dead-lettered rows ahead of this batch.
		if lastMaterializedRowID > 0 && lastMaterializedCommitID != "" {
			hasEarlierPending, err := hasEarlierUnprocessedOutboxTx(ctx, tx, targetRef, lastMaterializedRowID)
			if err != nil {
				return step, err
			}
			if !hasEarlierPending {
				if err := setMaterializedHeadTx(ctx, tx, d, targetRef, lastMaterializedCommitID); err != nil {
					return step, err
				}
			}
		}
		return step, nil
	})
}

func (s *ChangesetStore) prehydrateOutboxPatchsets(ctx context.Context, targetRef string, lastID int64, limit int) map[string]*corev1.Patchset {
	rows, err := s.db.QueryContext(ctx, `
		select kind, payload
		from outbox
		where processed_at is null
		  and failed_at is null
		  and target_ref = $1
		  and id > $2
		order by id
		limit $3
	`, targetRef, lastID, limit)
	if err != nil {
		return nil
	}
	var patchsetIDs []string
	for rows.Next() {
		var kind string
		var raw []byte
		if err := rows.Scan(&kind, &raw); err != nil {
			break
		}
		if kind != outboxKindCommitPublished {
			continue
		}
		var probe struct {
			PatchsetID string `json:"patchset_id"`
		}
		if decodeJSON(raw, &probe) == nil && probe.PatchsetID != "" {
			patchsetIDs = append(patchsetIDs, probe.PatchsetID)
		}
	}
	_ = rows.Close()
	if len(patchsetIDs) == 0 {
		return nil
	}
	loaded, err := s.getPatchsets(ctx, s.db, patchsetIDs)
	if err != nil {
		return nil
	}
	return loaded
}

func (s *ChangesetStore) applyOutboxRowTx(ctx context.Context, tx *sql.Tx, kind string, raw []byte, prehydrated map[string]*corev1.Patchset) (string, error) {
	switch kind {
	case outboxKindCommitPublished:
		var payload commitPublishedPayload
		if err := decodeJSON(raw, &payload); err != nil {
			return "", err
		}
		if err := s.applyCommitPublishedOutboxTx(ctx, tx, payload, prehydrated); err != nil {
			return "", err
		}
		return payload.CommitID, nil
	case outboxKindGitImportBatchPublished:
		var payload gitImportBatchOutboxPayload
		if err := decodeJSON(raw, &payload); err != nil {
			return "", err
		}
		if err := s.applyGitImportBatchPublishedOutboxTx(ctx, tx, payload); err != nil {
			return "", err
		}
		return payload.CommitID, nil
	default:
		return "", fmt.Errorf("%w: unknown outbox kind %q", ErrInvalid, kind)
	}
}

func (s *ChangesetStore) applyCommitPublishedOutboxTx(ctx context.Context, tx *sql.Tx, payload commitPublishedPayload, prehydrated map[string]*corev1.Patchset) error {
	if payload.TargetRef == "" || payload.CommitID == "" || payload.BaseCommitID == "" || (payload.PatchsetID == "" && len(payload.FileEdits) == 0 && len(payload.ChangedPaths) > 0) || payload.CommittedAt.IsZero() {
		return fmt.Errorf("%w: incomplete commit_published payload", ErrInvalid)
	}
	d := dialectForDB(s.db)
	if err := insertCommitChangedPathsTx(ctx, tx, d, payload.TargetRef, payload.CommitID, payload.ChangedPaths, payload.CommittedAt); err != nil {
		return err
	}
	edits := payload.FileEdits
	if payload.PatchsetID != "" {
		var patchset *corev1.Patchset
		if prehydrated != nil {
			patchset = prehydrated[payload.PatchsetID]
		}
		if patchset == nil {
			var err error
			patchset, err = s.getPatchsetTx(ctx, tx, payload.PatchsetID)
			if err != nil {
				return err
			}
		}
		edits = patchset.FileEdits
	}
	return s.applyEntityHistoryTx(ctx, tx, payload.TargetRef, payload.BaseCommitID, payload.CommitID, edits, payload.CommittedAt)
}

func (s *ChangesetStore) applyGitImportBatchPublishedOutboxTx(ctx context.Context, tx *sql.Tx, payload gitImportBatchOutboxPayload) error {
	if payload.TargetRef == "" || payload.CommitID == "" || payload.CommittedAt.IsZero() {
		return fmt.Errorf("%w: incomplete git_import_batch_published payload", ErrInvalid)
	}
	d := dialectForDB(s.db)
	if err := sqldb.ChunkSlice(payload.Deletes, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{payload.TargetRef}, inArgs...)
		_, err := tx.ExecContext(ctx, `
			delete from current_path_entities
			where target_ref = $1 and path in (`+inSQL+`)
		`, args...)
		return err
	}); err != nil {
		return err
	}
	for _, prefix := range payload.DeletePrefixes {
		if _, err := tx.ExecContext(ctx, `
			delete from current_path_entities
			where target_ref = $1 and (path = $2 or path like $3 escape '\')
		`, payload.TargetRef, prefix, likePrefixPattern(prefix)); err != nil {
			return err
		}
	}
	allPaths := make([]string, len(payload.Upserts))
	for i, u := range payload.Upserts {
		allPaths[i] = u.Path
	}
	accountIDs, err := loadAccountIDsByPathTx(ctx, tx, allPaths)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	return sqldb.ChunkSlice(payload.Upserts, 500, func(chunk []gitImportBatchOutboxUpsert) error {
		type resolvedRow struct {
			accountID string
			entityID  string
			path      string
			kind      string
			hash      sql.NullString
			mode      sql.NullInt32
		}
		resolved := make([]resolvedRow, 0, len(chunk))
		for _, u := range chunk {
			accountID := accountIDs[accountSlugFromPath(u.Path)]
			if accountID == "" {
				continue
			}
			r := resolvedRow{
				accountID: accountID,
				entityID:  importEntityID(u.Kind, u.Path),
				path:      u.Path,
				kind:      u.Kind,
			}
			if u.Kind == "file" && u.ContentHash != "" {
				r.hash = sql.NullString{String: u.ContentHash, Valid: true}
			}
			if u.Kind == "file" && u.Mode != 0 {
				r.mode = sql.NullInt32{Int32: int32(u.Mode), Valid: true}
			}
			resolved = append(resolved, r)
		}
		if len(resolved) == 0 {
			return nil
		}
		fsQ := d.UpsertDoNothingSQL(
			"fs_entities",
			[]string{"account_id", "entity_id", "kind", "created_commit_id", "created_at"},
			[]string{"account_id", "entity_id"},
			len(resolved),
		)
		fsArgs := make([]any, 0, len(resolved)*5)
		for _, r := range resolved {
			fsArgs = append(fsArgs, r.accountID, r.entityID, r.kind, payload.CommitID, payload.CommittedAt)
		}
		if _, err := tx.ExecContext(ctx, fsQ, fsArgs...); err != nil {
			return err
		}
		cpeQ := d.UpsertDoUpdateSQL(
			"current_path_entities",
			[]string{"target_ref", "path", "account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
			[]string{"target_ref", "path"},
			[]string{"account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
			len(resolved),
		)
		cpeArgs := make([]any, 0, len(resolved)*8)
		for _, r := range resolved {
			cpeArgs = append(cpeArgs, payload.TargetRef, r.path, r.accountID, r.entityID, r.kind, r.hash, r.mode, now)
		}
		_, err := tx.ExecContext(ctx, cpeQ, cpeArgs...)
		return err
	})
}

func hasEarlierUnprocessedOutboxTx(ctx context.Context, tx *sql.Tx, targetRef string, rowID int64) (bool, error) {
	if rowID <= 0 {
		return false, nil
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `
		select exists(
			select 1
			from outbox
			where id < $1
			  and processed_at is null
			  and kind in ($2, $3)
			  and target_ref = $4
		)
	`, rowID, outboxKindCommitPublished, outboxKindGitImportBatchPublished, targetRef).Scan(&exists)
	return exists, err
}

func (s *ChangesetStore) OutboxDepth(ctx context.Context) (int, error) {
	var depth int
	err := s.db.QueryRowContext(ctx, `
		select count(*)
		from outbox
		where processed_at is null
		  and failed_at is null
	`).Scan(&depth)
	return depth, err
}

func (s *ChangesetStore) WaitForOutboxDrain(ctx context.Context) error {
	for {
		depth, err := s.OutboxDepth(ctx)
		if err != nil {
			return err
		}
		if depth == 0 {
			return nil
		}
		result, err := s.ProcessOutbox(ctx, min(depth, 128))
		if err != nil {
			return err
		}
		if result.Failed > 0 {
			return fmt.Errorf("outbox drain failed for %d row(s)", result.Failed)
		}
		if result.Processed == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}

func (s *ChangesetStore) RebuildDerivedIndexes(ctx context.Context, targetRef string) error {
	if targetRef == "" {
		targetRef = DefaultTargetRef
	}
	d := dialectForDB(s.db)
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockOutboxProcessorForRefTx(ctx, tx, d, targetRef); err != nil {
			return err
		}

		var currentCommitID string
		err := tx.QueryRowContext(ctx, `
			select commit_id
			from refs
			where name = $1
			for update
		`, targetRef).Scan(&currentCommitID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := lockTargetOutboxRowsTx(ctx, tx, targetRef); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `delete from commit_changed_paths where target_ref = $1`, targetRef); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `delete from commit_entity_changes where target_ref = $1`, targetRef); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `delete from current_path_entities where target_ref = $1`, targetRef); err != nil {
			return err
		}
		if err := deleteOrphanEntitiesTx(ctx, tx); err != nil {
			return err
		}
		if err := rebuildCommitChangedPathsTx(ctx, tx, d, targetRef); err != nil {
			return err
		}
		if err := rebuildEntityHistoryTx(ctx, tx, s, targetRef); err != nil {
			return err
		}
		if err := backfillCurrentEntitiesFromHeadTreeTx(ctx, tx, s, targetRef, currentCommitID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			update outbox
			set processed_at = now(),
			    failed_at = null,
			    last_error = null
			where processed_at is null
			  and kind in ($2, $3)
			  and target_ref = $1
		`, targetRef, outboxKindCommitPublished, outboxKindGitImportBatchPublished); err != nil {
			return err
		}
		return setMaterializedHeadTx(ctx, tx, d, targetRef, currentCommitID)
	})
}

// backfillCurrentEntitiesFromHeadTreeTx fills in current_path_entities for
// files and directories committed outside pending_publish (such as
// PublishGitImportBatch and EnsureDirectories) so RebuildDerivedIndexes never
// advances ref_materialized_heads with missing entries.
func backfillCurrentEntitiesFromHeadTreeTx(ctx context.Context, tx *sql.Tx, s *ChangesetStore, targetRef, commitID string) error {
	if s.trees == nil || commitID == "" {
		return nil
	}
	var (
		rootTreeID  string
		committedAt time.Time
	)
	err := tx.QueryRowContext(ctx, `select root_tree_id, created_at from commits where id = $1`, commitID).Scan(&rootTreeID, &committedAt)
	if errors.Is(err, sql.ErrNoRows) || rootTreeID == "" {
		return nil
	}
	if err != nil {
		return err
	}
	return backfillCurrentEntitiesFromTreeTx(ctx, tx, s.trees, dialectForDB(s.db), targetRef, commitID, rootTreeID, committedAt)
}

func backfillCurrentEntitiesFromTreeTx(ctx context.Context, tx *sql.Tx, trees *treestore.Store, d sqldb.Dialect, targetRef, commitID, rootTreeID string, committedAt time.Time) error {
	if trees == nil || commitID == "" || rootTreeID == "" {
		return nil
	}
	entries, err := trees.ListTree(ctx, rootTreeID, "/")
	if err != nil {
		return err
	}
	allPaths := make([]string, len(entries))
	for i, e := range entries {
		allPaths[i] = e.Path
	}
	accountIDs, err := loadAccountIDsByPathTx(ctx, tx, allPaths)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(entries, 500, func(chunk []treestore.TreeEntry) error {
		type resolvedRow struct {
			accountID string
			entityID  string
			path      string
			kind      string
			hash      sql.NullString
			mode      sql.NullInt32
		}
		resolved := make([]resolvedRow, 0, len(chunk))
		for _, e := range chunk {
			accountID := accountIDs[accountSlugFromPath(e.Path)]
			if accountID == "" {
				continue
			}
			r := resolvedRow{
				accountID: accountID,
				entityID:  importEntityID(e.Kind, e.Path),
				path:      e.Path,
				kind:      e.Kind,
			}
			if e.Kind == "file" && e.ContentHash != "" {
				r.hash = sql.NullString{String: e.ContentHash, Valid: true}
			}
			if e.Kind == "file" && e.Mode != 0 {
				r.mode = sql.NullInt32{Int32: int32(e.Mode), Valid: true}
			}
			resolved = append(resolved, r)
		}
		if len(resolved) == 0 {
			return nil
		}
		fsQ := d.UpsertDoNothingSQL(
			"fs_entities",
			[]string{"account_id", "entity_id", "kind", "created_commit_id", "created_at"},
			[]string{"account_id", "entity_id"},
			len(resolved),
		)
		fsArgs := make([]any, 0, len(resolved)*5)
		for _, r := range resolved {
			fsArgs = append(fsArgs, r.accountID, r.entityID, r.kind, commitID, committedAt)
		}
		if _, err := tx.ExecContext(ctx, fsQ, fsArgs...); err != nil {
			return err
		}
		cpeQ := d.UpsertDoNothingSQL(
			"current_path_entities",
			[]string{"target_ref", "path", "account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
			[]string{"target_ref", "path"},
			len(resolved),
		)
		cpeArgs := make([]any, 0, len(resolved)*8)
		for _, r := range resolved {
			cpeArgs = append(cpeArgs, targetRef, r.path, r.accountID, r.entityID, r.kind, r.hash, r.mode, now)
		}
		_, err := tx.ExecContext(ctx, cpeQ, cpeArgs...)
		return err
	})
}

func setMaterializedHeadTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, commitID string) error {
	q := dialectOrDefault(d).UpsertDoUpdateSQL(
		"ref_materialized_heads",
		[]string{"target_ref", "commit_id", "updated_at"},
		[]string{"target_ref"},
		[]string{"commit_id", "updated_at"},
		1,
	)
	_, err := tx.ExecContext(ctx, q, targetRef, commitID, time.Now().UTC())
	return err
}

const outboxProcessorLockKey = "__tx_lock:outbox_processor"

func outboxLockKeyForRef(targetRef string) string {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		return outboxProcessorLockKey
	}
	return storage.FormatLeaseName("__tx_lock:outbox", targetRef)
}

func lockOutboxProcessorForRefTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string) error {
	lockKey := outboxLockKeyForRef(targetRef)
	epoch := time.Unix(0, 0).UTC()
	q := dialectOrDefault(d).UpsertDoNothingSQL(
		"worker_leases",
		[]string{"name", "owner", "lease_until", "updated_at"},
		[]string{"name"},
		1,
	)
	if _, err := tx.ExecContext(ctx, q, lockKey, "", epoch, epoch); err != nil {
		return err
	}
	var name string
	return tx.QueryRowContext(ctx, `
		select name
		from worker_leases
		where name = $1
		for update
	`, lockKey).Scan(&name)
}

func lockTargetOutboxRowsTx(ctx context.Context, tx *sql.Tx, targetRef string) error {
	rows, err := tx.QueryContext(ctx, `
		select id
		from outbox
		where processed_at is null
		  and kind in ($2, $3)
		  and target_ref = $1
		order by id
		for update
	`, targetRef, outboxKindCommitPublished, outboxKindGitImportBatchPublished)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func deleteOrphanEntitiesTx(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
		delete from fs_entities
		where not exists (
				select 1
				from current_path_entities cpe
				where cpe.account_id = fs_entities.account_id
				  and cpe.entity_id = fs_entities.entity_id
			)
		  and not exists (
				select 1
				from commit_entity_changes cec
				where cec.account_id = fs_entities.account_id
				  and cec.entity_id = fs_entities.entity_id
			)
	`)
	return err
}

type reachableCommit struct {
	id           string
	parentIDs    []string
	changedPaths []string
	createdAt    time.Time
}

// walkReachableCommitsTx traverses the commit graph reachable from targetRef in
// Go rather than using PostgreSQL-only recursive array CTEs and LATERAL JSONB
// unnesting.
func walkReachableCommitsTx(ctx context.Context, tx *sql.Tx, targetRef string) ([]reachableCommit, error) {
	var headID string
	err := tx.QueryRowContext(ctx, `select commit_id from refs where name = $1`, targetRef).Scan(&headID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	visited := map[string]bool{headID: true}
	frontier := []string{headID}
	var out []reachableCommit
	const batchSize = 512
	for len(frontier) > 0 {
		end := min(len(frontier), batchSize)
		batch := frontier[:end]
		frontier = frontier[end:]

		inSQL, args := inClauseStrings(1, batch)
		rows, err := tx.QueryContext(ctx, `
			select id, parent_ids, changed_paths, created_at
			from commits
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return nil, err
		}
		var loaded []reachableCommit
		for rows.Next() {
			var c reachableCommit
			var parentRaw, changedRaw []byte
			if err := rows.Scan(&c.id, &parentRaw, &changedRaw, &c.createdAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err := decodeJSON(parentRaw, &c.parentIDs); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if err := decodeJSON(changedRaw, &c.changedPaths); err != nil {
				_ = rows.Close()
				return nil, err
			}
			loaded = append(loaded, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for _, c := range loaded {
			out = append(out, c)
			for _, p := range c.parentIDs {
				if p != "" && !visited[p] {
					visited[p] = true
					frontier = append(frontier, p)
				}
			}
		}
	}
	return out, nil
}

func rebuildCommitChangedPathsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string) error {
	commits, err := walkReachableCommitsTx(ctx, tx, targetRef)
	if err != nil {
		return err
	}
	for _, c := range commits {
		if err := insertCommitChangedPathsTx(ctx, tx, d, targetRef, c.id, c.changedPaths, c.createdAt); err != nil {
			return err
		}
	}
	return nil
}

func rebuildEntityHistoryTx(ctx context.Context, tx *sql.Tx, s *ChangesetStore, targetRef string) error {
	reachable, err := walkReachableCommitsTx(ctx, tx, targetRef)
	if err != nil {
		return err
	}
	if len(reachable) == 0 {
		return nil
	}
	commitIDs := make([]string, 0, len(reachable))
	for _, c := range reachable {
		commitIDs = append(commitIDs, c.id)
	}
	type publishedCommit struct {
		baseCommitID string
		commitID     string
		patchsetID   string
		committedAt  time.Time
		sequence     int64
	}
	var commits []publishedCommit
	if err := sqldb.ChunkSlice(commitIDs, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		rows, err := tx.QueryContext(ctx, `
			select pending.base_ref_commit_id, pending.commit_id, pending.patchset_id, c.created_at, pending.sequence
			from pending_publish pending
			join commits c on c.id = pending.commit_id
			where pending.target_ref = $1
			  and pending.status = 'published'
			  and pending.commit_id in (`+inSQL+`)
			order by c.created_at, pending.sequence
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var commit publishedCommit
			if err := rows.Scan(&commit.baseCommitID, &commit.commitID, &commit.patchsetID, &commit.committedAt, &commit.sequence); err != nil {
				return err
			}
			commits = append(commits, commit)
		}
		return rows.Err()
	}); err != nil {
		return err
	}
	sort.Slice(commits, func(i, j int) bool {
		if commits[i].committedAt.Equal(commits[j].committedAt) {
			return commits[i].sequence < commits[j].sequence
		}
		return commits[i].committedAt.Before(commits[j].committedAt)
	})
	for _, commit := range commits {
		patchset, err := s.getPatchsetTx(ctx, tx, commit.patchsetID)
		if err != nil {
			return err
		}
		if err := s.applyEntityHistoryTx(ctx, tx, targetRef, commit.baseCommitID, commit.commitID, patchset.FileEdits, commit.committedAt); err != nil {
			return err
		}
	}
	return nil
}
