package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const gitImportColumns = `id, subject_id, source, mount_path, authoring_account, authoring_slice,
		authoring_slice_id, target_ref, mode, status, total_commits, imported_count,
		last_git_commit_id, final_native_commit_id, updated_at`

func scanGitImportRecord(sc scanner) (GitImportRecord, error) {
	var out GitImportRecord
	var lastGit, finalNative sql.NullString
	var updatedAt sql.NullTime
	if err := sc.Scan(
		&out.ID, &out.SubjectID, &out.Source, &out.MountPath, &out.AuthoringAccount, &out.AuthoringSlice,
		&out.AuthoringSliceID, &out.TargetRef, &out.Mode, &out.Status, &out.TotalCommits, &out.ImportedCount,
		&lastGit, &finalNative, &updatedAt,
	); err != nil {
		return out, err
	}
	out.LastGitCommitID = lastGit.String
	out.FinalNativeCommitID = finalNative.String
	if updatedAt.Valid {
		out.UpdatedAt = updatedAt.Time.UTC()
	}
	return out, nil
}

func (s *RepositoryStore) GetOrCreateGitImport(ctx context.Context, subjectID, source, mountPath string, sliceRef *corev1.SliceRef, sliceID, targetRef, mode string, totalCommits int) (*GitImportRecord, error) {
	normSource := storage.NormalizeGitImportSource(source)
	if normSource == "" {
		normSource = strings.TrimSpace(source)
	}
	targetRef = normalizeTargetRef(targetRef)
	account := ""
	sliceSlug := ""
	if sliceRef != nil {
		account = sliceRef.Account
		sliceSlug = sliceRef.Slice
	}
	if err := s.globalFreeze.check("get_or_create_git_import", targetRef, account, ""); err != nil {
		return nil, err
	}
	id, err := objectid.RandomID("gimp")
	if err != nil {
		return nil, err
	}
	d := dialectForDB(s.db)
	return inTx(ctx, s.db, func(tx *sql.Tx) (*GitImportRecord, error) {
		accountExists, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, s.db, account, targetRef)
		if err != nil {
			return nil, err
		}
		// Preserve backwards compatibility with existing unnormalized rows in SQL
		// (e.g. rows stored with a ".git" suffix or uppercase host) by updating
		// them in place rather than inserting a duplicate row.
		existing, findErr := getGitImportFrom(ctx, tx, normSource, mountPath, sliceID, targetRef, mode)
		if findErr == nil {
			if _, err := tx.ExecContext(ctx, `
				update git_imports
				set status = 'running',
				    total_commits = case when $1 > 0 then $1 else total_commits end,
				    updated_at = now()
				where id = $2
			`, totalCommits, existing.ID); err != nil {
				return nil, err
			}
			if accountExists {
				if err := recordAccountMutationTx(ctx, tx, account, targetRef, "git_import_started", existing.ID); err != nil {
					return nil, err
				}
			}
			return getGitImportByIDFrom(ctx, tx, existing.ID)
		}
		if !errors.Is(findErr, ErrNotFound) {
			return nil, findErr
		}
		if _, err := tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
			d,
			"git_imports",
			[]string{
				"id", "subject_id", "source", "mount_path", "authoring_account", "authoring_slice",
				"authoring_slice_id", "target_ref", "mode", "status", "total_commits", "updated_at",
			},
			[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9", "'running'", "$10", "now()"},
			[]string{"source", "mount_path", "authoring_slice_id", "target_ref", "mode"},
			[]string{"total_commits"},
			map[string]string{"status": "'running'", "updated_at": "now()"},
		), id, subjectID, normSource, mountPath, account, sliceSlug, sliceID, targetRef, mode, totalCommits); err != nil {
			return nil, err
		}
		rec, err := getGitImportFrom(ctx, tx, normSource, mountPath, sliceID, targetRef, mode)
		if err != nil {
			return nil, err
		}
		if accountExists {
			if err := recordAccountMutationTx(ctx, tx, account, targetRef, "git_import_started", rec.ID); err != nil {
				return nil, err
			}
		}
		return rec, nil
	})
}

func (s *RepositoryStore) GetGitImport(ctx context.Context, source, mountPath, sliceID, targetRef, mode string) (*GitImportRecord, error) {
	return getGitImportFrom(ctx, s.db, source, mountPath, sliceID, targetRef, mode)
}

func getGitImportFrom(ctx context.Context, q dbtx, source, mountPath, sliceID, targetRef, mode string) (*GitImportRecord, error) {
	normSource := storage.NormalizeGitImportSource(source)
	rows, err := q.QueryContext(ctx, `
		select `+gitImportColumns+`
		from git_imports
		where mount_path = $1 and authoring_slice_id = $2 and target_ref = $3 and mode = $4
		order by imported_count desc, updated_at desc, created_at desc, id desc
	`, mountPath, sliceID, targetRef, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		rec, err := scanGitImportRecord(rows)
		if err != nil {
			return nil, err
		}
		if rec.Source == source || (normSource != "" && storage.GitImportSourcesMatch(rec.Source, normSource)) {
			return &rec, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, ErrNotFound
}

func (s *RepositoryStore) GetGitImportByID(ctx context.Context, importID string) (*GitImportRecord, error) {
	return getGitImportByIDFrom(ctx, s.db, importID)
}

func getGitImportByIDFrom(ctx context.Context, q dbtx, importID string) (*GitImportRecord, error) {
	out, err := scanGitImportRecord(q.QueryRowContext(ctx, `
		select `+gitImportColumns+`
		from git_imports
		where id = $1
	`, importID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *RepositoryStore) ListGitImportsByMount(ctx context.Context, mountPath, targetRef string) ([]GitImportRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		select `+gitImportColumns+`
		from git_imports
		where mount_path = $1 and target_ref = $2
		order by imported_count desc, updated_at desc, created_at desc, id desc
	`, mountPath, targetRef)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitImportRecord
	for rows.Next() {
		rec, err := scanGitImportRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *RepositoryStore) ResumeGitImport(ctx context.Context, importID string, totalCommits int) (*GitImportRecord, error) {
	var account string
	err := s.db.QueryRowContext(ctx, `
		select authoring_account
		from git_imports
		where id = $1
	`, importID).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return inTx(ctx, s.db, func(tx *sql.Tx) (*GitImportRecord, error) {
		authoritativeRef, exists, err := lockAccountTargetRefTx(ctx, tx, s.db, account)
		if err != nil {
			return nil, err
		}
		var currentTargetRef string
		err = tx.QueryRowContext(ctx, `
			select target_ref
			from git_imports
			where id = $1
			for update
		`, importID).Scan(&currentTargetRef)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if err := s.globalFreeze.check("resume_git_import", currentTargetRef, account, importID); err != nil {
			return nil, err
		}
		if exists && normalizeTargetRef(currentTargetRef) != authoritativeRef {
			return nil, fmt.Errorf("%w: git import %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, importID, currentTargetRef, account, authoritativeRef)
		}
		if _, err := tx.ExecContext(ctx, `
			update git_imports
			set status = 'running',
			    total_commits = case when $1 > 0 then $1 else total_commits end,
			    updated_at = now()
			where id = $2
		`, totalCommits, importID); err != nil {
			return nil, err
		}
		if exists {
			if err := recordAccountMutationTx(ctx, tx, account, currentTargetRef, "git_import_resumed", importID); err != nil {
				return nil, err
			}
		}
		return getGitImportByIDFrom(ctx, tx, importID)
	})
}

const gitImportCommitColumns = `import_id, git_commit_id, native_commit_id, message, position, changed_path_count,
		author_name, author_email, authored_at, coalesce(full_message, '')`

func scanGitImportCommit(rows *sql.Rows) (GitImportedCommitRecord, error) {
	var row GitImportedCommitRecord
	var authoredAt sql.NullTime
	if err := rows.Scan(&row.ImportID, &row.GitCommitID, &row.NativeCommitID, &row.Message, &row.Position, &row.ChangedPathCount,
		&row.AuthorName, &row.AuthorEmail, &authoredAt, &row.FullMessage); err != nil {
		return row, err
	}
	if authoredAt.Valid {
		row.AuthoredAt = formatTime(authoredAt.Time)
	}
	return row, nil
}

func (s *RepositoryStore) ListGitImportCommits(ctx context.Context, importID string) ([]GitImportedCommitRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		select `+gitImportCommitColumns+`
		from git_import_commits
		where import_id = $1
		order by position
	`, importID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitImportedCommitRecord
	for rows.Next() {
		row, err := scanGitImportCommit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *RepositoryStore) ListGitImportCommitsByGitIDs(ctx context.Context, importID string, gitCommitIDs []string) ([]GitImportedCommitRecord, error) {
	if importID == "" || len(gitCommitIDs) == 0 {
		return nil, nil
	}
	inSQL, inArgs := inClauseStrings(2, gitCommitIDs)
	args := append([]any{importID}, inArgs...)
	rows, err := s.db.QueryContext(ctx, `
		select `+gitImportCommitColumns+`
		from git_import_commits
		where import_id = $1 and git_commit_id in (`+inSQL+`)
		order by position
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GitImportedCommitRecord
	for rows.Next() {
		row, err := scanGitImportCommit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *RepositoryStore) GitImportsForCommits(ctx context.Context, nativeCommitIDs []string) (map[string]GitImportedCommitRecord, error) {
	out := map[string]GitImportedCommitRecord{}
	if len(nativeCommitIDs) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, nativeCommitIDs)
	rows, err := s.readDB().QueryContext(ctx, `
		select `+gitImportCommitColumns+`
		from git_import_commits
		where native_commit_id in (`+inSQL+`)
		order by created_at
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		row, err := scanGitImportCommit(rows)
		if err != nil {
			return nil, err
		}
		out[row.NativeCommitID] = row
	}
	return out, rows.Err()
}

func (s *RepositoryStore) ChangesetsForCommits(ctx context.Context, commitIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(commitIDs) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, commitIDs)
	rows, err := s.db.QueryContext(ctx, `select commit_id, id from changesets where commit_id in (`+inSQL+`) and commit_id is not null`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var commitID, changesetID string
		if err := rows.Scan(&commitID, &changesetID); err != nil {
			return nil, err
		}
		out[commitID] = changesetID
	}
	return out, rows.Err()
}

func (s *RepositoryStore) RecordGitImportCommit(ctx context.Context, record GitImportedCommitRecord) error {
	var authoredAt any
	if record.AuthoredAt != "" {
		parsed, err := time.Parse(time.RFC3339Nano, record.AuthoredAt)
		if err != nil {
			return fmt.Errorf("%w: authored_at %q: %v", ErrInvalid, record.AuthoredAt, err)
		}
		authoredAt = parsed
	}
	var account string
	if err := s.db.QueryRowContext(ctx, `select authoring_account from git_imports where id = $1`, record.ImportID).Scan(&account); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, account)
		if err != nil {
			return err
		}
		var currentTargetRef string
		if err := tx.QueryRowContext(ctx, `select target_ref from git_imports where id = $1 for update`, record.ImportID).Scan(&currentTargetRef); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if currentTargetRef != "" {
			if err := s.globalFreeze.check("record_git_import_commit", currentTargetRef, account, record.ImportID); err != nil {
				return err
			}
		}
		if accountExists && currentTargetRef != "" && normalizeTargetRef(currentTargetRef) != authoritativeRef {
			return fmt.Errorf("%w: git import %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, record.ImportID, currentTargetRef, account, authoritativeRef)
		}
		if _, err := tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
			dialectForDB(s.db),
			"git_import_commits",
			[]string{
				"import_id", "git_commit_id", "native_commit_id", "message", "position", "changed_path_count",
				"author_name", "author_email", "authored_at", "full_message",
			},
			[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9", "$10"},
			[]string{"import_id", "git_commit_id"},
			[]string{
				"native_commit_id", "message", "position", "changed_path_count",
				"author_name", "author_email", "authored_at", "full_message",
			},
			nil,
		), record.ImportID, record.GitCommitID, record.NativeCommitID, record.Message, record.Position, record.ChangedPathCount,
			record.AuthorName, record.AuthorEmail, authoredAt, record.FullMessage); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			update git_imports
			set imported_count = (select count(*) from git_import_commits where import_id = $1),
			    last_git_commit_id = $2,
			    final_native_commit_id = $3,
			    updated_at = now()
			where id = $1
		`, record.ImportID, record.GitCommitID, record.NativeCommitID); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, account, currentTargetRef, "git_import_commit_recorded", record.ImportID)
		}
		return nil
	})
}

func (s *RepositoryStore) CompleteGitImport(ctx context.Context, importID, finalNativeCommitID string) error {
	var account string
	if err := s.db.QueryRowContext(ctx, `select authoring_account from git_imports where id = $1`, importID).Scan(&account); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, account)
		if err != nil {
			return err
		}
		var currentTargetRef string
		if err := tx.QueryRowContext(ctx, `select target_ref from git_imports where id = $1 for update`, importID).Scan(&currentTargetRef); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if err := s.globalFreeze.check("complete_git_import", currentTargetRef, account, importID); err != nil {
			return err
		}
		if accountExists && normalizeTargetRef(currentTargetRef) != authoritativeRef {
			return fmt.Errorf("%w: git import %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, importID, currentTargetRef, account, authoritativeRef)
		}
		if _, err := tx.ExecContext(ctx, `
			update git_imports
			set status = 'completed', final_native_commit_id = $2, updated_at = now()
			where id = $1
		`, importID, finalNativeCommitID); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, account, currentTargetRef, "git_import_completed", importID)
		}
		return nil
	})
}

func (s *RepositoryStore) FailGitImport(ctx context.Context, importID string) error {
	var account string
	if err := s.db.QueryRowContext(ctx, `select authoring_account from git_imports where id = $1`, importID).Scan(&account); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, account)
		if err != nil {
			return err
		}
		var currentTargetRef string
		if err := tx.QueryRowContext(ctx, `select target_ref from git_imports where id = $1 for update`, importID).Scan(&currentTargetRef); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if accountExists && normalizeTargetRef(currentTargetRef) != authoritativeRef {
			return fmt.Errorf("%w: git import %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, importID, currentTargetRef, account, authoritativeRef)
		}
		res, err := tx.ExecContext(ctx, `
			update git_imports
			set status = 'failed', updated_at = now()
			where id = $1 and status = 'running'
		`, importID)
		if err != nil {
			return err
		}
		if accountExists {
			if n, _ := res.RowsAffected(); n > 0 {
				return recordAccountMutationTx(ctx, tx, account, currentTargetRef, "git_import_failed", importID)
			}
		}
		return nil
	})
}
