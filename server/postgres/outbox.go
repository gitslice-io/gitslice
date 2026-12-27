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

type rebuildPublishedCommit struct {
	baseCommitID string
	commitID     string
	patchsetID   string
	committedAt  time.Time
	sequence     int64
}

func loadPublishedCommitsForRebuild(ctx context.Context, q dbtx, targetRef string, commitIDs []string) ([]rebuildPublishedCommit, error) {
	commitIDs = uniqueSortedStrings(commitIDs)
	if len(commitIDs) == 0 {
		return nil, nil
	}
	byCommit := make(map[string]rebuildPublishedCommit, len(commitIDs))
	if err := sqldb.ChunkSlice(commitIDs, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		rows, err := q.QueryContext(ctx, `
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
			var commit rebuildPublishedCommit
			if err := rows.Scan(&commit.baseCommitID, &commit.commitID, &commit.patchsetID, &commit.committedAt, &commit.sequence); err != nil {
				return err
			}
			byCommit[commit.commitID] = commit
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	// Fallback to submitted changesets for commits whose finished pending_publish
	// rows were pruned by SQL storage compaction.
	var missing []string
	for _, id := range commitIDs {
		if _, ok := byCommit[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		if err := sqldb.ChunkSlice(missing, 1000, func(chunk []string) error {
			inSQL, inArgs := inClauseStrings(2, chunk)
			args := append([]any{targetRef}, inArgs...)
			rows, err := q.QueryContext(ctx, `
				select coalesce(c.first_parent_id, ''), cs.commit_id, cs.current_patchset_id, c.created_at
				from changesets cs
				join commits c on c.id = cs.commit_id
				where cs.target_ref = $1
				  and cs.status = 'submitted'
				  and cs.commit_id in (`+inSQL+`)
				  and cs.current_patchset_id is not null
				order by c.created_at, cs.commit_id
			`, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var commit rebuildPublishedCommit
				if err := rows.Scan(&commit.baseCommitID, &commit.commitID, &commit.patchsetID, &commit.committedAt); err != nil {
					return err
				}
				if commit.patchsetID == "" {
					continue
				}
				byCommit[commit.commitID] = commit
			}
			return rows.Err()
		}); err != nil {
			return nil, err
		}
	}
	commits := make([]rebuildPublishedCommit, 0, len(byCommit))
	for _, commit := range byCommit {
		commits = append(commits, commit)
	}
	sort.Slice(commits, func(i, j int) bool {
		if commits[i].committedAt.Equal(commits[j].committedAt) {
			if commits[i].sequence != commits[j].sequence {
				return commits[i].sequence < commits[j].sequence
			}
			return commits[i].commitID < commits[j].commitID
		}
		return commits[i].committedAt.Before(commits[j].committedAt)
	})
	return commits, nil
}

func (s *ChangesetStore) RebuildDerivedIndexes(ctx context.Context, targetRef string) error {
	if targetRef == "" {
		targetRef = DefaultTargetRef
	}
	targetAccount, isAccountRef := storage.ParseAccountMainRef(targetRef)

	// Prefetch and strictly hydrate all required archived patchset payloads
	// OUTSIDE the SQL write lock so object-store I/O does not hold locks and
	// missing/corrupt archived payloads abort before mutating any index rows.
	var preHeadCommitID string
	if err := s.db.QueryRowContext(ctx, `select commit_id from refs where name = $1`, targetRef).Scan(&preHeadCommitID); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	preBaseline, err := loadAccountEntityBaseline(ctx, s.db, targetRef)
	if err != nil {
		return err
	}
	preStopCommit := ""
	if preBaseline != nil {
		preStopCommit = preBaseline.ForkCommitID
	}
	d := dialectForDB(s.db)
	preCommits, err := walkCommitsUpToBoundary(ctx, s.db, d, preHeadCommitID, preStopCommit)
	if err != nil {
		return err
	}
	preCommitIDs := make([]string, 0, len(preCommits))
	for _, c := range preCommits {
		preCommitIDs = append(preCommitIDs, c.id)
	}
	prePublished, err := loadPublishedCommitsForRebuild(ctx, s.db, targetRef, preCommitIDs)
	if err != nil {
		return err
	}
	prePatchsetIDs := make([]string, 0, len(prePublished))
	for _, c := range prePublished {
		if c.patchsetID != "" {
			prePatchsetIDs = append(prePatchsetIDs, c.patchsetID)
		}
	}
	prehydrated, err := s.getPatchsetsStrict(ctx, s.db, prePatchsetIDs)
	if err != nil {
		return err
	}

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

		baseline, err := loadAccountEntityBaseline(ctx, tx, targetRef)
		if err != nil {
			return err
		}
		allReachable, err := walkCommitsUpToBoundary(ctx, tx, d, currentCommitID, "")
		if err != nil {
			return err
		}
		stopCommit := ""
		if baseline != nil {
			stopCommit = baseline.ForkCommitID
		}
		postForkCommits, err := walkCommitsUpToBoundary(ctx, tx, d, currentCommitID, stopCommit)
		if err != nil {
			return err
		}
		postForkCommitIDs := make([]string, 0, len(postForkCommits))
		for _, c := range postForkCommits {
			postForkCommitIDs = append(postForkCommitIDs, c.id)
		}
		published, err := loadPublishedCommitsForRebuild(ctx, tx, targetRef, postForkCommitIDs)
		if err != nil {
			return err
		}
		// Strictly hydrate any commits that landed between the unlocked
		// prefetch and acquiring the ref lock, BEFORE deleting existing indexes.
		var missingPatchsetIDs []string
		for _, c := range published {
			if c.patchsetID == "" {
				continue
			}
			if _, ok := prehydrated[c.patchsetID]; !ok {
				missingPatchsetIDs = append(missingPatchsetIDs, c.patchsetID)
			}
		}
		if len(missingPatchsetIDs) > 0 {
			extra, err := s.getPatchsetsStrict(ctx, tx, missingPatchsetIDs)
			if err != nil {
				return err
			}
			for id, ps := range extra {
				prehydrated[id] = ps
			}
		}

		var targetAccountID string
		if isAccountRef {
			if err := tx.QueryRowContext(ctx, `select id from accounts where slug = $1`, targetAccount).Scan(&targetAccountID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		allocs, err := loadEntityAllocationsForCommitsTx(ctx, tx, postForkCommitIDs, targetAccountID)
		if err != nil {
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
		if err := deleteOrphanEntitiesTx(ctx, tx, targetAccountID); err != nil {
			return err
		}
		if err := rebuildCommitChangedPathsFromCommitsTx(ctx, tx, d, targetRef, targetAccount, allReachable); err != nil {
			return err
		}
		if baseline != nil {
			if err := restoreAccountEntityBaselineTx(ctx, tx, d, targetRef, baseline); err != nil {
				return err
			}
		}
		publishedSet := make(map[string]struct{}, len(published))
		for _, commit := range published {
			publishedSet[commit.commitID] = struct{}{}
			patchset, ok := prehydrated[commit.patchsetID]
			if !ok || patchset == nil {
				return fmt.Errorf("rebuild derived indexes: missing hydrated patchset %s for commit %s", commit.patchsetID, commit.commitID)
			}
			if err := s.applyEntityHistoryWithAllocationsTx(ctx, tx, targetRef, commit.baseCommitID, commit.commitID, patchset.FileEdits, commit.committedAt, allocs, true); err != nil {
				return err
			}
		}
		if err := backfillCurrentEntitiesFromHeadTreeWithAllocsTx(ctx, tx, s, targetRef, currentCommitID, targetAccount, allocs, publishedSet); err != nil {
			return err
		}
		if isAccountRef && targetAccountID != "" {
			if err := verifyAccountRefDerivedIsolationTx(ctx, tx, targetRef, targetAccount, targetAccountID); err != nil {
				return err
			}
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

func verifyAccountRefDerivedIsolationTx(ctx context.Context, tx *sql.Tx, targetRef, accountSlug, accountID string) error {
	root := "/" + accountSlug
	prefix := likePrefixPattern(root)

	var badChanged int
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from commit_changed_paths
		where target_ref = $1
		  and path <> $2
		  and path not like $3 escape '\'
	`, targetRef, root, prefix).Scan(&badChanged); err != nil {
		return err
	}
	if badChanged > 0 {
		return fmt.Errorf("derived index isolation violation: %s has %d commit_changed_paths outside %s", targetRef, badChanged, root)
	}

	var badChanges int
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from commit_entity_changes
		where target_ref = $1
		  and (account_id <> $2 or (path <> $3 and path not like $4 escape '\'))
	`, targetRef, accountID, root, prefix).Scan(&badChanges); err != nil {
		return err
	}
	if badChanges > 0 {
		return fmt.Errorf("derived index isolation violation: %s has %d commit_entity_changes outside account %s", targetRef, badChanges, accountSlug)
	}

	var badCurrent int
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from current_path_entities
		where target_ref = $1
		  and (account_id <> $2 or (path <> $3 and path not like $4 escape '\'))
	`, targetRef, accountID, root, prefix).Scan(&badCurrent); err != nil {
		return err
	}
	if badCurrent > 0 {
		return fmt.Errorf("derived index isolation violation: %s has %d current_path_entities outside account %s", targetRef, badCurrent, accountSlug)
	}
	return nil
}

// backfillCurrentEntitiesFromHeadTreeTx fills in current_path_entities for
// files and directories committed outside pending_publish (such as
// PublishGitImportBatch and EnsureDirectories) so RebuildDerivedIndexes never
// advances ref_materialized_heads with missing entries.
func backfillCurrentEntitiesFromHeadTreeTx(ctx context.Context, tx *sql.Tx, s *ChangesetStore, targetRef, commitID string) error {
	targetAccount, _ := storage.ParseAccountMainRef(targetRef)
	return backfillCurrentEntitiesFromHeadTreeWithAllocsTx(ctx, tx, s, targetRef, commitID, targetAccount, nil, nil)
}

func backfillCurrentEntitiesFromHeadTreeWithAllocsTx(ctx context.Context, tx *sql.Tx, s *ChangesetStore, targetRef, commitID, targetAccount string, allocs *entityAllocationSet, publishedSet map[string]struct{}) error {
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
	return backfillCurrentEntitiesFromTreeWithAllocsTx(ctx, tx, s.trees, dialectForDB(s.db), targetRef, commitID, rootTreeID, committedAt, targetAccount, allocs, publishedSet)
}

func backfillCurrentEntitiesFromTreeTx(ctx context.Context, tx *sql.Tx, trees *treestore.Store, d sqldb.Dialect, targetRef, commitID, rootTreeID string, committedAt time.Time) error {
	targetAccount, _ := storage.ParseAccountMainRef(targetRef)
	return backfillCurrentEntitiesFromTreeWithAllocsTx(ctx, tx, trees, d, targetRef, commitID, rootTreeID, committedAt, targetAccount, nil, nil)
}

func backfillCurrentEntitiesFromTreeWithAllocsTx(ctx context.Context, tx *sql.Tx, trees *treestore.Store, d sqldb.Dialect, targetRef, commitID, rootTreeID string, committedAt time.Time, targetAccount string, allocs *entityAllocationSet, publishedSet map[string]struct{}) error {
	if trees == nil || commitID == "" || rootTreeID == "" {
		return nil
	}
	entries, err := trees.ListTree(ctx, rootTreeID, "/")
	if err != nil {
		return err
	}
	allPaths := make([]string, 0, len(entries))
	headPaths := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if targetAccount != "" && !pathBelongsToAccount(e.Path, targetAccount) {
			continue
		}
		allPaths = append(allPaths, e.Path)
		headPaths[e.Path] = struct{}{}
	}
	accountIDs, err := loadAccountIDsByPathTx(ctx, tx, allPaths)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	d = dialectOrDefault(d)
	commitTimeCache := map[string]time.Time{}
	if err := sqldb.ChunkSlice(entries, 500, func(chunk []treestore.TreeEntry) error {
		type resolvedRow struct {
			accountID       string
			entityID        string
			createdCommitID string
			path            string
			kind            string
			hash            sql.NullString
			mode            sql.NullInt32
			parentAccountID string
			parentEntityID  string
			parentCutoffAt  *time.Time
			restoreDirAdd   bool
		}
		resolved := make([]resolvedRow, 0, len(chunk))
		for _, e := range chunk {
			if targetAccount != "" && !pathBelongsToAccount(e.Path, targetAccount) {
				continue
			}
			accountID := accountIDs[accountSlugFromPath(e.Path)]
			if accountID == "" {
				continue
			}
			entityID := importEntityID(e.Kind, e.Path)
			createdCommit := commitID
			var parentAcct, parentEnt string
			var parentCutoff *time.Time
			restoreDirAdd := false
			if alloc, ok := allocs.lookup(accountID, "", e.Path, e.Kind); ok {
				entityID = alloc.EntityID
				if alloc.CommitID != "" {
					createdCommit = alloc.CommitID
					if e.Kind == "directory" {
						if _, isPub := publishedSet[alloc.CommitID]; !isPub {
							restoreDirAdd = true
						}
					}
				}
				parentAcct = alloc.ParentAccountID
				parentEnt = alloc.ParentEntityID
				parentCutoff = cloneTimePtr(alloc.ParentCutoffAt)
			}
			r := resolvedRow{
				accountID:       accountID,
				entityID:        entityID,
				createdCommitID: createdCommit,
				path:            e.Path,
				kind:            e.Kind,
				parentAccountID: parentAcct,
				parentEntityID:  parentEnt,
				parentCutoffAt:  parentCutoff,
				restoreDirAdd:   restoreDirAdd,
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
			[]string{"account_id", "entity_id", "kind", "created_commit_id", "parent_account_id", "parent_entity_id", "parent_cutoff_at", "created_at"},
			[]string{"account_id", "entity_id"},
			len(resolved),
		)
		fsArgs := make([]any, 0, len(resolved)*8)
		for _, r := range resolved {
			var cutoff any
			if r.parentCutoffAt != nil {
				cutoff = r.parentCutoffAt.UTC()
			}
			fsArgs = append(fsArgs, r.accountID, r.entityID, r.kind, r.createdCommitID, nullString(r.parentAccountID), nullString(r.parentEntityID), cutoff, committedAt)
		}
		if _, err := tx.ExecContext(ctx, fsQ, fsArgs...); err != nil {
			return err
		}
		// Preserve entity identity (account_id, entity_id, kind) restored from
		// baseline/replay while keeping content_hash and mode synchronized with
		// the authoritative head tree (including post-fork Git import updates).
		cpeQ := d.UpsertDoUpdateSQL(
			"current_path_entities",
			[]string{"target_ref", "path", "account_id", "entity_id", "kind", "content_hash", "mode", "updated_at"},
			[]string{"target_ref", "path"},
			[]string{"content_hash", "mode", "updated_at"},
			len(resolved),
		)
		cpeArgs := make([]any, 0, len(resolved)*8)
		for _, r := range resolved {
			cpeArgs = append(cpeArgs, targetRef, r.path, r.accountID, r.entityID, r.kind, r.hash, r.mode, now)
		}
		if _, err := tx.ExecContext(ctx, cpeQ, cpeArgs...); err != nil {
			return err
		}
		for _, r := range resolved {
			if !r.restoreDirAdd || r.createdCommitID == "" {
				continue
			}
			ct, ok := commitTimeCache[r.createdCommitID]
			if !ok {
				if err := tx.QueryRowContext(ctx, `select created_at from commits where id = $1`, r.createdCommitID).Scan(&ct); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						ct = committedAt
					} else {
						return err
					}
				}
				commitTimeCache[r.createdCommitID] = ct.UTC()
			}
			if err := insertEntityChangeTx(ctx, tx, d, targetRef, r.createdCommitID, entityChange{
				Entity: pathEntity{
					Path:      r.path,
					AccountID: r.accountID,
					EntityID:  r.entityID,
					Kind:      r.kind,
				},
				Path:       r.path,
				ChangeKind: "added",
				Source:     "explicit",
				Confidence: 100,
			}, commitTimeCache[r.createdCommitID]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	// Remove stale current_path_entities rows that are no longer present in the
	// head tree (e.g., paths deleted by a post-fork incremental Git import).
	existingPaths, err := querySlice(ctx, tx, scanString, `
		select path
		from current_path_entities
		where target_ref = $1
	`, targetRef)
	if err != nil {
		return err
	}
	var stalePaths []string
	for _, p := range existingPaths {
		if targetAccount != "" && !pathBelongsToAccount(p, targetAccount) {
			continue
		}
		if _, ok := headPaths[p]; !ok {
			stalePaths = append(stalePaths, p)
		}
	}
	if len(stalePaths) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(stalePaths, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		_, err := tx.ExecContext(ctx, `
			delete from current_path_entities
			where target_ref = $1 and path in (`+inSQL+`)
		`, args...)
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

func deleteOrphanEntitiesTx(ctx context.Context, tx *sql.Tx, accountIDFilter string) error {
	if accountIDFilter != "" {
		_, err := tx.ExecContext(ctx, `
			delete from fs_entities
			where account_id = $1
			  and not exists (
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
		`, accountIDFilter)
		return err
	}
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

func rebuildCommitChangedPathsFromCommitsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, targetAccount string, commits []reachableCommit) error {
	type ccpRow struct {
		commitID    string
		path        string
		committedAt time.Time
	}
	var rows []ccpRow
	for _, c := range commits {
		for _, p := range c.changedPaths {
			if targetAccount != "" && !pathBelongsToAccount(p, targetAccount) {
				continue
			}
			rows = append(rows, ccpRow{
				commitID:    c.id,
				path:        p,
				committedAt: c.createdAt,
			})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(rows, 1000, func(chunk []ccpRow) error {
		q := d.UpsertDoNothingSQL(
			"commit_changed_paths",
			[]string{"target_ref", "commit_id", "path", "committed_at"},
			nil,
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*4)
		for _, r := range chunk {
			args = append(args, targetRef, r.commitID, r.path, r.committedAt)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}
