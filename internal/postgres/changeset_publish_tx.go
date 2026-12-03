package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/sqldb"
	"gitslice.io/gitslice/internal/storage"
)

func resetPendingPublishClaimsTx(ctx context.Context, tx *sql.Tx, pendingIDs []string, claimToken string) error {
	if len(pendingIDs) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		update pending_publish
		set status = 'pending', claim_token = null, updated_at = now()
		where id = any($1) and status = 'publishing' and claim_token = $2
	`, pendingIDs, claimToken)
	return err
}

func lockPendingPublishChangesetsTx(ctx context.Context, tx *sql.Tx, updates []submittedChangesetUpdate) error {
	changesetIDs := make([]string, 0, len(updates))
	updatesByID := make(map[string]submittedChangesetUpdate, len(updates))
	for _, update := range updates {
		changesetIDs = append(changesetIDs, update.ChangesetID)
		updatesByID[update.ChangesetID] = update
	}
	rows, err := tx.QueryContext(ctx, `
		select id, status, updated_at
		from changesets
		where id = any($1)
		order by id
		for update
	`, changesetIDs)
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

func insertPublishedCommitsTx(ctx context.Context, tx *sql.Tx, rows []publishCommitInsert) error {
	if len(rows) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`
		insert into commits(id, parent_ids, first_parent_id, root_tree_id, author_subject_id, message, created_at, changed_paths)
		values `)
	args := make([]any, 0, len(rows)*8)
	for i, row := range rows {
		if i > 0 {
			b.WriteString(", ")
		}
		base := len(args) + 1
		b.WriteString(fmt.Sprintf("($%d, $%d, $%d, $%d, $%d, $%d, $%d, $%d)", base, base+1, base+2, base+3, base+4, base+5, base+6, base+7))
		args = append(args, row.ID, row.ParentIDsJSON, nullString(row.FirstParentID), row.RootTreeID, row.AuthorSubjectID, row.Message, row.CreatedAt, row.ChangedJSON)
	}
	b.WriteString(" on conflict (id) do nothing")
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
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

func markPendingPublishedTx(ctx context.Context, tx *sql.Tx, rows []publishedPendingUpdate, claimToken string) error {
	if len(rows) == 0 {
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

func markPendingFailedTx(ctx context.Context, tx *sql.Tx, rows []failedPendingUpdate, claimToken string) error {
	if len(rows) == 0 {
		return nil
	}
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

func reconcileFailedPathHeadsTx(ctx context.Context, tx *sql.Tx, rows []failedPathHeadReconcile) error {
	for _, row := range rows {
		// Take FOR UPDATE before rolling back existence/kind so concurrent
		// SubmitChangeset ancestor checks (FOR KEY SHARE) serialize cleanly.
		var lockedPath string
		if err := tx.QueryRowContext(ctx, `
			select path
			from path_heads
			where path = $1 and accepted_changeset_id = $2
			for update
		`, row.Head.Path, row.ChangesetID).Scan(&lockedPath); err != nil {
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
			set exists = $3,
			    entry_fingerprint = $4,
			    blob_id = $5,
			    content_hash = $6,
			    mode = $7,
			    size = $8,
			    accepted_changeset_id = null,
			    accepted_patchset_id = null,
			    updated_at = now()
			where path = $1 and accepted_changeset_id = $2
		`, row.Head.Path, row.ChangesetID, row.Head.Exists, row.Head.EntryFingerprint, blobID, contentHash, mode, size); err != nil {
			return err
		}
	}
	return nil
}

func markChangesetsSubmittedTx(ctx context.Context, tx *sql.Tx, rows []submittedChangesetUpdate) error {
	if len(rows) == 0 {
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

func insertCommitChangedPathsTx(ctx context.Context, tx *sql.Tx, targetRef, commitID string, changedPaths []string, committedAt time.Time) error {
	if len(changedPaths) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(changedPaths, 1000, func(chunk []string) error {
		q := defaultDialect.UpsertDoNothingSQL(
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
