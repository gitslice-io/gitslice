package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"gitslice.io/gitslice/server/storage"
)

// ProjectorStore persists FileProjector commit-head checkpoints in SQL.
type ProjectorStore struct {
	db *sql.DB
}

const maxProjectorLastErrorLen = 1000

func clampProjectorLastError(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxProjectorLastErrorLen {
		return s[:maxProjectorLastErrorLen]
	}
	return s
}

func (s *ProjectorStore) GetProjectorCheckpoint(ctx context.Context, projectorName, ref string) (*storage.ProjectorCheckpoint, error) {
	projectorName = strings.TrimSpace(projectorName)
	ref = strings.TrimSpace(ref)
	if projectorName == "" || ref == "" {
		return nil, storage.ErrNotFound
	}
	var cp storage.ProjectorCheckpoint
	err := s.db.QueryRowContext(ctx, `
		select projector_name, ref, schema_version, last_commit_id, last_error, updated_at
		from projector_checkpoints
		where projector_name = $1 and ref = $2
	`, projectorName, ref).Scan(&cp.ProjectorName, &cp.Ref, &cp.SchemaVersion, &cp.LastCommitID, &cp.LastError, &cp.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	cp.UpdatedAt = cp.UpdatedAt.UTC()
	return &cp, nil
}

func (s *ProjectorStore) UpsertProjectorCheckpoint(ctx context.Context, cp storage.ProjectorCheckpoint) error {
	cp.ProjectorName = strings.TrimSpace(cp.ProjectorName)
	cp.Ref = strings.TrimSpace(cp.Ref)
	if cp.ProjectorName == "" || cp.Ref == "" {
		return nil
	}
	now := cp.UpdatedAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	d := dialectForDB(s.db)
	query := upsertDoUpdateValuesSQL(
		d,
		"projector_checkpoints",
		[]string{"projector_name", "ref", "schema_version", "last_commit_id", "last_error", "updated_at"},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6"},
		[]string{"projector_name", "ref"},
		[]string{"schema_version", "last_commit_id", "last_error", "updated_at"},
		nil,
	)
	_, err := s.db.ExecContext(ctx, query,
		cp.ProjectorName,
		cp.Ref,
		cp.SchemaVersion,
		strings.TrimSpace(cp.LastCommitID),
		clampProjectorLastError(cp.LastError),
		now,
	)
	return err
}

func (s *ProjectorStore) DeleteProjectorCheckpoint(ctx context.Context, projectorName, ref string) error {
	projectorName = strings.TrimSpace(projectorName)
	ref = strings.TrimSpace(ref)
	if projectorName == "" && ref == "" {
		return nil
	}
	if projectorName != "" && ref != "" {
		_, err := s.db.ExecContext(ctx, `
			delete from projector_checkpoints where projector_name = $1 and ref = $2
		`, projectorName, ref)
		return err
	}
	if projectorName != "" {
		_, err := s.db.ExecContext(ctx, `
			delete from projector_checkpoints where projector_name = $1
		`, projectorName)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		delete from projector_checkpoints where ref = $1
	`, ref)
	return err
}

func (s *ProjectorStore) ListProjectorCheckpoints(ctx context.Context, projectorName string) ([]storage.ProjectorCheckpoint, error) {
	projectorName = strings.TrimSpace(projectorName)
	var (
		rows *sql.Rows
		err  error
	)
	if projectorName == "" {
		rows, err = s.db.QueryContext(ctx, `
			select projector_name, ref, schema_version, last_commit_id, last_error, updated_at
			from projector_checkpoints
			order by projector_name asc, ref asc
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			select projector_name, ref, schema_version, last_commit_id, last_error, updated_at
			from projector_checkpoints
			where projector_name = $1
			order by ref asc
		`, projectorName)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.ProjectorCheckpoint
	for rows.Next() {
		var cp storage.ProjectorCheckpoint
		if err := rows.Scan(&cp.ProjectorName, &cp.Ref, &cp.SchemaVersion, &cp.LastCommitID, &cp.LastError, &cp.UpdatedAt); err != nil {
			return nil, err
		}
		cp.UpdatedAt = cp.UpdatedAt.UTC()
		out = append(out, cp)
	}
	return out, rows.Err()
}
