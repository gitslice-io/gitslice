package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"gitslice.io/gitslice/internal/sqldb"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func (s *ChangesetStore) listCollaborators(ctx context.Context, changesetID string) ([]string, error) {
	byCS, err := s.listCollaboratorsForChangesets(ctx, []string{changesetID})
	if err != nil {
		return nil, err
	}
	return byCS[changesetID], nil
}

func (s *ChangesetStore) listCollaboratorsForChangesets(ctx context.Context, ids []string) (map[string][]string, error) {
	out := make(map[string][]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select changeset_id, subject_id
			from changeset_collaborators
			where changeset_id in (`+inSQL+`)
			order by changeset_id asc, created_at asc, subject_id asc
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var csID, subjectID string
			if err := rows.Scan(&csID, &subjectID); err != nil {
				return err
			}
			out[csID] = append(out[csID], subjectID)
		}
		return rows.Err()
	})
	return out, err
}

func (s *ChangesetStore) AddCollaborator(ctx context.Context, changesetID, subjectID, addedBy string) (*corev1.Changeset, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	addedBy = strings.TrimSpace(addedBy)
	if strings.TrimSpace(subjectID) == "" {
		return nil, ErrInvalid
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var authorSubjectID, status string
		err := tx.QueryRowContext(ctx, `
			select author_subject_id, status
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&authorSubjectID, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		subjectID, err = storage.ValidateCollaboratorChange(status, subjectID)
		if err != nil {
			return err
		}
		if _, added := storage.ApplyCollaboratorAddition(authorSubjectID, nil, subjectID); added {
			collabSQL := dialectForDB(s.db).UpsertDoNothingSQL(
				"changeset_collaborators",
				[]string{"changeset_id", "subject_id", "added_by"},
				[]string{"changeset_id", "subject_id"},
				1,
			)
			if _, err := tx.ExecContext(ctx, collabSQL, changesetID, subjectID, addedBy); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				update changesets set updated_at = now() where id = $1
			`, changesetID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, changesetID)
}

func (s *ChangesetStore) RemoveCollaborator(ctx context.Context, changesetID, subjectID string) (*corev1.Changeset, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(subjectID) == "" {
		return nil, ErrInvalid
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, `
			select status
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		subjectID, err = storage.ValidateCollaboratorChange(status, subjectID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			delete from changeset_collaborators
			where changeset_id = $1 and subject_id = $2
		`, changesetID, subjectID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			update changesets set updated_at = now() where id = $1
		`, changesetID)
		return err
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, changesetID)
}

func (s *ChangesetStore) Handoff(ctx context.Context, changesetID, newAuthorSubjectID string) (*corev1.Changeset, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(newAuthorSubjectID) == "" {
		return nil, ErrInvalid
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var authorSubjectID, status string
		err := tx.QueryRowContext(ctx, `
			select author_subject_id, status
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&authorSubjectID, &status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		newAuthorSubjectID, err = storage.ValidateHandoff(status, newAuthorSubjectID)
		if err != nil {
			return err
		}
		if _, _, _, changed := storage.ApplyHandoff(authorSubjectID, "", nil, newAuthorSubjectID); changed {
			if _, err := tx.ExecContext(ctx, `
				update changesets
				set original_author_subject_id = coalesce(original_author_subject_id, author_subject_id),
				    author_subject_id = $2,
				    updated_at = now()
				where id = $1
			`, changesetID, newAuthorSubjectID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				delete from changeset_collaborators
				where changeset_id = $1 and subject_id = $2
			`, changesetID, newAuthorSubjectID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, changesetID)
}
