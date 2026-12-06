package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func resetPendingPublishClaimsTx(ctx context.Context, tx *sql.Tx, pendingIDs []string, claimToken string) error {
	if len(pendingIDs) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(pendingIDs, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(1, chunk)
		claimArg := len(chunk) + 1
		args := append(inArgs, claimToken)
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`
			update pending_publish
			set status = 'pending', claim_token = null, updated_at = now()
			where id in (%s) and status = 'publishing' and claim_token = $%d
		`, inSQL, claimArg), args...)
		return err
	})
}

func lockPendingPublishChangesetsTx(ctx context.Context, tx *sql.Tx, updates []submittedChangesetUpdate) error {
	changesetIDs := make([]string, 0, len(updates))
	updatesByID := make(map[string]submittedChangesetUpdate, len(updates))
	for _, update := range updates {
		changesetIDs = append(changesetIDs, update.ChangesetID)
		updatesByID[update.ChangesetID] = update
	}
	inSQL, args := inClauseStrings(1, changesetIDs)
	rows, err := tx.QueryContext(ctx, `
		select id, status, updated_at
		from changesets
		where id in (`+inSQL+`)
		order by id
		for update
	`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var changesetID, status string
		var updatedAt time.Time
		if err := rows.Scan(&changesetID, &status, &updatedAt); err != nil {
			return err
		}
		seen++
		if status != "pending_publish" || !updatedAt.Equal(updatesByID[changesetID].ObservedUpdatedAt) {
			return ErrConflict
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if seen != len(changesetIDs) {
		return ErrNotFound
	}
	return nil
}

func insertPublishedCommitsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, rows []publishCommitInsert) error {
	if len(rows) == 0 {
		return nil
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(rows, 500, func(chunk []publishCommitInsert) error {
		q := d.UpsertDoNothingSQL(
			"commits",
			[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
			[]string{"id"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*9)
		for _, row := range chunk {
			args = append(args, row.ID, row.ParentIDsJSON, nullString(row.FirstParentID), row.RootTreeID, row.AuthorSubjectID, row.Message, row.CreatedAt, row.ChangedJSON, "{}")
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func insertCommitPublishedOutboxTx(ctx context.Context, tx *sql.Tx, payloads []commitPublishedPayload) error {
	if len(payloads) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`
		insert into outbox(kind, target_ref, payload, created_at)
		values `)
	args := make([]any, 0, len(payloads)*4)
	for i, payload := range payloads {
		raw, err := encodeJSON(payload)
		if err != nil {
			return err
		}
		if i > 0 {
			b.WriteString(", ")
		}
		base := len(args) + 1
		b.WriteString(fmt.Sprintf("($%d, $%d, $%d, $%d)", base, base+1, base+2, base+3))
		args = append(args, outboxKindCommitPublished, payload.TargetRef, raw, payload.CommittedAt)
	}
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
}

func markPendingPublishedTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, rows []publishedPendingUpdate, claimToken string) error {
	if len(rows) == 0 {
		return nil
	}
	if isMySQLDialect(d) {
		for _, row := range rows {
			res, err := tx.ExecContext(ctx, `
				update pending_publish
				set status = 'published',
				    commit_id = $2,
				    claim_token = null,
				    updated_at = now(),
				    published_at = now()
				where id = $1 and status = 'publishing' and claim_token = $3
			`, row.PendingID, row.CommitID, claimToken)
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return ErrConflict
			}
		}
		return nil
	}
	var b strings.Builder
	b.WriteString(`
		update pending_publish as pending
		set status = 'published',
		    commit_id = published.commit_id,
		    claim_token = null,
		    updated_at = now(),
		    published_at = now()
		from (values `)
	args := make([]any, 0, len(rows)*2+1)
	for i, row := range rows {
		if i > 0 {
			b.WriteString(", ")
		}
		base := len(args) + 1
		b.WriteString(fmt.Sprintf("($%d, $%d)", base, base+1))
		args = append(args, row.PendingID, row.CommitID)
	}
	args = append(args, claimToken)
	b.WriteString(fmt.Sprintf(`
		) as published(id, commit_id)
		where pending.id = published.id and pending.status = 'publishing' and pending.claim_token = $%d`, len(args)))
	res, err := tx.ExecContext(ctx, b.String(), args...)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != int64(len(rows)) {
		return ErrConflict
	}
	return nil
}

func markPendingFailedTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, rows []failedPendingUpdate, claimToken string) error {
	if len(rows) == 0 {
		return nil
	}
	if isMySQLDialect(d) {
		for _, row := range rows {
			res, err := tx.ExecContext(ctx, `
				update pending_publish
				set status = 'failed',
				    error = $2,
				    claim_token = null,
				    updated_at = now()
				where id = $1 and status = 'publishing' and claim_token = $3
			`, row.PendingID, row.Error, claimToken)
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return ErrConflict
			}
		}
	} else {
		var b strings.Builder
		b.WriteString(`
			update pending_publish as pending
			set status = 'failed',
			    error = failed.error,
			    claim_token = null,
			    updated_at = now()
			from (values `)
		args := make([]any, 0, len(rows)*2+1)
		for i, row := range rows {
			if i > 0 {
				b.WriteString(", ")
			}
			base := len(args) + 1
			b.WriteString(fmt.Sprintf("($%d, $%d)", base, base+1))
			args = append(args, row.PendingID, row.Error)
		}
		args = append(args, claimToken)
		b.WriteString(fmt.Sprintf(`
			) as failed(id, error)
			where pending.id = failed.id and pending.status = 'publishing' and pending.claim_token = $%d`, len(args)))
		res, err := tx.ExecContext(ctx, b.String(), args...)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != int64(len(rows)) {
			return ErrConflict
		}
	}
	for _, row := range rows {
		if !row.RevertToDraft || row.ChangesetID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			update changesets
			set status = 'draft',
			    submit_blocked_reason = $2,
			    submit_blocked_code = $3,
			    updated_at = now()
			where id = $1 and status = 'pending_publish'
		`, row.ChangesetID, row.Error, string(storage.SubmitBlockCodeStalePathBase)); err != nil {
			return err
		}
	}
	return nil
}

func reconcileFailedPathHeadsTx(ctx context.Context, tx *sql.Tx, targetRef string, rows []failedPathHeadReconcile) error {
	targetRef = normalizeTargetRef(targetRef)
	for _, row := range rows {
		// Take FOR UPDATE before rolling back existence/kind so concurrent
		// SubmitChangeset ancestor checks (FOR KEY SHARE) serialize cleanly.
		var lockedPath string
		if err := tx.QueryRowContext(ctx, `
			select path
			from path_heads
			where target_ref = $1 and path = $2 and accepted_changeset_id = $3
			for update
		`, targetRef, row.Head.Path, row.ChangesetID).Scan(&lockedPath); err != nil {
			if err == sql.ErrNoRows {
				continue
			}
			return err
		}
		var blobID, contentHash, mode, size any
		if row.Head.Exists {
			if row.Head.BlobID != "" {
				blobID = row.Head.BlobID
			}
			if row.Head.ContentHash != "" {
				contentHash = row.Head.ContentHash
			}
			if row.Head.Mode != 0 {
				mode = int64(row.Head.Mode)
			}
			if row.Head.Size != 0 || row.Head.BlobID != "" {
				size = row.Head.Size
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update path_heads
			set "exists" = $4,
			    entry_fingerprint = $5,
			    blob_id = $6,
			    content_hash = $7,
			    mode = $8,
			    size = $9,
			    accepted_changeset_id = null,
			    accepted_patchset_id = null,
			    updated_at = now()
			where target_ref = $1 and path = $2 and accepted_changeset_id = $3
		`, targetRef, row.Head.Path, row.ChangesetID, row.Head.Exists, row.Head.EntryFingerprint, blobID, contentHash, mode, size); err != nil {
			return err
		}
	}
	return nil
}

func markChangesetsSubmittedTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, rows []submittedChangesetUpdate) error {
	if len(rows) == 0 {
		return nil
	}
	if isMySQLDialect(d) {
		for _, row := range rows {
			if _, err := tx.ExecContext(ctx, `
				update changesets
				set status = 'submitted',
				    commit_id = $2,
				    updated_at = now()
				where id = $1
			`, row.ChangesetID, row.CommitID); err != nil {
				return err
			}
		}
		return nil
	}
	var b strings.Builder
	b.WriteString(`
		update changesets as changeset
		set status = 'submitted',
		    commit_id = published.commit_id,
		    updated_at = now()
		from (values `)
	args := make([]any, 0, len(rows)*2)
	for i, row := range rows {
		if i > 0 {
			b.WriteString(", ")
		}
		base := len(args) + 1
		b.WriteString(fmt.Sprintf("($%d, $%d)", base, base+1))
		args = append(args, row.ChangesetID, row.CommitID)
	}
	b.WriteString(`
		) as published(id, commit_id)
		where changeset.id = published.id`)
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
}

func insertCommitChangedPathsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, commitID string, changedPaths []string, committedAt time.Time) error {
	if len(changedPaths) == 0 {
		return nil
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(changedPaths, 1000, func(chunk []string) error {
		q := d.UpsertDoNothingSQL(
			"commit_changed_paths",
			[]string{"target_ref", "commit_id", "path", "committed_at"},
			nil,
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*4)
		for _, p := range chunk {
			args = append(args, targetRef, commitID, p, committedAt)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

// insertSubmittedEventsTx records a changeset.submitted event for each
// changeset the batch published, in the publishing transaction, so an event
// exists exactly when the commit does.
func insertSubmittedEventsTx(ctx context.Context, tx *sql.Tx, build *pendingPublishBuild) error {
	if len(build.ChangesetUpdates) == 0 {
		return nil
	}
	byCommit := make(map[string]commitPublishedPayload, len(build.OutboxPayloads))
	for _, payload := range build.OutboxPayloads {
		byCommit[payload.CommitID] = payload
	}
	events := make([]storage.Event, 0, len(build.ChangesetUpdates))
	for _, update := range build.ChangesetUpdates {
		published := byCommit[update.CommitID]
		events = append(events, storage.Event{
			Kind:         storage.EventChangesetSubmitted,
			ChangesetID:  update.ChangesetID,
			PatchsetID:   published.PatchsetID,
			CommitID:     update.CommitID,
			TargetRef:    published.TargetRef,
			ChangedPaths: published.ChangedPaths,
		})
	}
	return appendEventsTx(ctx, tx, events)
}
