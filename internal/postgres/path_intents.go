package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/intents"
	"gitslice.io/gitslice/internal/storage"
)

func (s *ChangesetStore) CreatePathIntent(ctx context.Context, intent storage.PathIntent) (*storage.PathIntent, error) {
	if strings.TrimSpace(intent.SliceID) == "" || strings.TrimSpace(intent.SubjectID) == "" || strings.TrimSpace(intent.Pattern) == "" {
		return nil, ErrInvalid
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if intent.CreatedAt.IsZero() {
		intent.CreatedAt = now
	} else {
		intent.CreatedAt = intent.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	intent.ExpiresAt = intent.ExpiresAt.UTC().Truncate(time.Microsecond)
	if intent.ID == "" {
		id, err := objectid.RandomID("int")
		if err != nil {
			return nil, err
		}
		intent.ID = id
	}

	changesetID := strings.TrimSpace(intent.ChangesetID)
	return inTx(ctx, s.db, func(tx *sql.Tx) (*storage.PathIntent, error) {
		if changesetID != "" {
			var csStatus, csSliceID string
			err := tx.QueryRowContext(ctx, `
				select status, authoring_slice_id
				from changesets
				where id = $1
				`+rowLockShareFor(s.db), changesetID).Scan(&csStatus, &csSliceID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			if err != nil {
				return nil, err
			}
			if csSliceID != intent.SliceID {
				return nil, fmt.Errorf("%w: changeset does not belong to slice", ErrInvalid)
			}
			if csStatus != "draft" {
				return nil, fmt.Errorf("%w: changeset is not open", ErrConflict)
			}
		}

		if _, err := tx.ExecContext(ctx, `
			insert into path_intents(
				id, slice_id, account_slug, slice_slug, subject_id, pattern, message, changeset_id, expires_at, created_at
			) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		`,
			intent.ID,
			intent.SliceID,
			intent.Account,
			intent.Slice,
			intent.SubjectID,
			intent.Pattern,
			intent.Message,
			nullString(changesetID),
			intent.ExpiresAt,
			intent.CreatedAt,
		); err != nil {
			if isForeignKeyViolation(err) {
				return nil, ErrNotFound
			}
			return nil, err
		}
		out := intent
		out.ChangesetID = changesetID
		out.ExpiresAt = out.ExpiresAt.UTC()
		out.CreatedAt = out.CreatedAt.UTC()
		return &out, nil
	})
}

func (s *ChangesetStore) GetPathIntent(ctx context.Context, intentID string) (*storage.PathIntent, error) {
	var out storage.PathIntent
	err := s.db.QueryRowContext(ctx, `
		select id, slice_id, account_slug, slice_slug, subject_id, pattern, coalesce(message, ''), coalesce(changeset_id, ''), expires_at, created_at
		from path_intents
		where id = $1
	`, strings.TrimSpace(intentID)).Scan(
		&out.ID,
		&out.SliceID,
		&out.Account,
		&out.Slice,
		&out.SubjectID,
		&out.Pattern,
		&out.Message,
		&out.ChangesetID,
		&out.ExpiresAt,
		&out.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	out.ExpiresAt = out.ExpiresAt.UTC()
	out.CreatedAt = out.CreatedAt.UTC()
	return &out, nil
}

func (s *ChangesetStore) ListPathIntents(ctx context.Context, sliceID string, now time.Time) ([]storage.PathIntent, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.db.QueryContext(ctx, `
		select id, slice_id, account_slug, slice_slug, subject_id, pattern, coalesce(message, ''), coalesce(changeset_id, ''), expires_at, created_at
		from path_intents
		where slice_id = $1
		  and expires_at > $2
		order by created_at asc, id asc
	`, sliceID, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []storage.PathIntent
	for rows.Next() {
		var item storage.PathIntent
		if err := rows.Scan(
			&item.ID,
			&item.SliceID,
			&item.Account,
			&item.Slice,
			&item.SubjectID,
			&item.Pattern,
			&item.Message,
			&item.ChangesetID,
			&item.ExpiresAt,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		item.ExpiresAt = item.ExpiresAt.UTC()
		item.CreatedAt = item.CreatedAt.UTC()
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ChangesetStore) DeletePathIntent(ctx context.Context, intentID string) error {
	res, err := s.db.ExecContext(ctx, `
		delete from path_intents
		where id = $1
	`, strings.TrimSpace(intentID))
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *ChangesetStore) LinkPathIntentsToChangeset(ctx context.Context, intentIDs []string, subjectID, sliceID, changesetID string) error {
	if len(intentIDs) == 0 || strings.TrimSpace(changesetID) == "" {
		return nil
	}
	inSQL, inArgs := inClauseStrings(4, intentIDs)
	args := append([]any{changesetID, subjectID, sliceID}, inArgs...)
	_, err := s.db.ExecContext(ctx, `
		update path_intents
		set changeset_id = $1
		where id in (`+inSQL+`)
		  and subject_id = $2
		  and slice_id = $3
		  and changeset_id is null
		  and expires_at > now()
	`, args...)
	return err
}

func clearSubmittedPathIntentsTx(ctx context.Context, tx *sql.Tx, updates []submittedChangesetUpdate) error {
	if len(updates) == 0 {
		return nil
	}
	csIDs := make([]string, 0, len(updates))
	for _, u := range updates {
		csIDs = append(csIDs, u.ChangesetID)
	}
	csInSQL, csInArgs := inClauseStrings(1, csIDs)
	if _, err := tx.ExecContext(ctx, `
		delete from path_intents
		where changeset_id in (`+csInSQL+`)
	`, csInArgs...); err != nil {
		return err
	}

	type sliceAuthorKey struct {
		sliceID string
		author  string
	}
	type intentCheck struct {
		mentioned    []string
		changedPaths []string
	}
	checksByKey := make(map[sliceAuthorKey][]intentCheck)
	sliceIDs := make([]string, 0, len(updates))
	authors := make([]string, 0, len(updates))
	for _, u := range updates {
		if u.AuthoringSliceID == "" || u.Author == "" {
			continue
		}
		mentioned := intents.ExtractMentionedIntentIDs(u.Title, u.Description)
		if len(mentioned) == 0 && len(u.ChangedPaths) == 0 {
			continue
		}
		key := sliceAuthorKey{sliceID: u.AuthoringSliceID, author: u.Author}
		if _, exists := checksByKey[key]; !exists {
			sliceIDs = append(sliceIDs, u.AuthoringSliceID)
			authors = append(authors, u.Author)
		}
		checksByKey[key] = append(checksByKey[key], intentCheck{
			mentioned:    mentioned,
			changedPaths: u.ChangedPaths,
		})
	}
	if len(checksByKey) == 0 {
		return nil
	}
	uniqSlices := uniqueSortedStrings(sliceIDs)
	uniqAuthors := uniqueSortedStrings(authors)
	sliceInSQL, sliceInArgs := inClauseStrings(1, uniqSlices)
	authorInSQL, authorInArgs := inClauseStrings(1+len(uniqSlices), uniqAuthors)
	qArgs := append(sliceInArgs, authorInArgs...)
	rows, err := tx.QueryContext(ctx, `
		select id, slice_id, subject_id, pattern
		from path_intents
		where slice_id in (`+sliceInSQL+`)
		  and subject_id in (`+authorInSQL+`)
		  and changeset_id is null
	`, qArgs...)
	if err != nil {
		return err
	}
	var toDelete []string
	for rows.Next() {
		var id, sliceID, author, pattern string
		if err := rows.Scan(&id, &sliceID, &author, &pattern); err != nil {
			_ = rows.Close()
			return err
		}
		checks := checksByKey[sliceAuthorKey{sliceID: sliceID, author: author}]
		for _, chk := range checks {
			if slices.Contains(chk.mentioned, id) || len(intents.OverlappingPaths(pattern, chk.changedPaths)) > 0 {
				toDelete = append(toDelete, id)
				break
			}
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(toDelete) > 0 {
		delInSQL, delInArgs := inClauseStrings(1, uniqueSortedStrings(toDelete))
		if _, err := tx.ExecContext(ctx, `
			delete from path_intents
			where id in (`+delInSQL+`)
		`, delInArgs...); err != nil {
			return err
		}
	}
	return nil
}

func clearAbandonedPathIntentsTx(ctx context.Context, tx *sql.Tx, changesetID, sliceID, authorSubjectID, title, description string) error {
	if _, err := tx.ExecContext(ctx, `
		delete from path_intents
		where changeset_id = $1
	`, changesetID); err != nil {
		return err
	}
	mentioned := intents.ExtractMentionedIntentIDs(title, description)
	if len(mentioned) > 0 && sliceID != "" && authorSubjectID != "" {
		inSQL, inArgs := inClauseStrings(3, mentioned)
		args := append([]any{sliceID, authorSubjectID}, inArgs...)
		if _, err := tx.ExecContext(ctx, `
			delete from path_intents
			where slice_id = $1
			  and subject_id = $2
			  and id in (`+inSQL+`)
		`, args...); err != nil {
			return err
		}
	}
	return nil
}
