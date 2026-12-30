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
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

// RunnerStore is the portable SQL implementation of storage.RunnerStore backed
// by runners, account_runner_pools, slice_runner_pools, and runner_slice_exposures.
type RunnerStore struct {
	db *sql.DB
}

func (s *RunnerStore) RegisterRunner(ctx context.Context, in storage.RunnerInput) (*corev1.Runner, error) {
	metaBytes, err := storage.MarshalRunnerMetadata(in.Metadata)
	if err != nil {
		return nil, err
	}
	metaJSON := "{}"
	if len(metaBytes) > 0 {
		metaJSON = string(metaBytes)
	}

	var id string
	err = s.db.QueryRowContext(ctx, `
		select id from runners where account = $1 and name = $2
	`, in.Account, in.Name).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id, err = objectid.RandomID("runner")
		if err != nil {
			return nil, err
		}
		if _, err := s.db.ExecContext(ctx, `
			insert into runners(id, subject_id, account, name, display_name, runtime, version, status, last_seen_at, metadata_json, runner_labels_json)
			values ($1, $2, $3, $4, '', $5, $6, 'online', now(), $7, '[]')
		`, id, in.SubjectID, in.Account, in.Name, in.Runtime, in.Version, metaJSON); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if len(metaBytes) > 0 {
			if _, err := s.db.ExecContext(ctx, `
				update runners set runtime = $2, version = $3, status = 'online', standby_until = null, last_seen_at = now(), metadata_json = $4
				where id = $1
			`, id, in.Runtime, in.Version, metaJSON); err != nil {
				return nil, err
			}
		} else {
			if _, err := s.db.ExecContext(ctx, `
				update runners set runtime = $2, version = $3, status = 'online', standby_until = null, last_seen_at = now()
				where id = $1
			`, id, in.Runtime, in.Version); err != nil {
				return nil, err
			}
		}
	}
	return s.GetRunner(ctx, id)
}

func (s *RunnerStore) SetRunnerStatus(ctx context.Context, runnerID, status string) error {
	var (
		res sql.Result
		err error
	)
	if strings.EqualFold(strings.TrimSpace(status), "offline") {
		res, err = s.db.ExecContext(ctx, `
			update runners
			set status = $2,
			    standby_until = null,
			    last_seen_at = now()
			where id = $1
		`, runnerID, status)
	} else {
		res, err = s.db.ExecContext(ctx, `
			update runners
			set status = $2,
			    last_seen_at = now()
			where id = $1
		`, runnerID, status)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return storage.ErrNotFound
	}
	return nil
}

func (s *RunnerStore) SetRunnerStandby(ctx context.Context, runnerID string, until time.Time) error {
	var at sql.NullTime
	if !until.IsZero() {
		at = sql.NullTime{Time: until.UTC(), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `update runners set standby_until = $2 where id = $1`, runnerID, at)
	return err
}

func (s *RunnerStore) GetRunner(ctx context.Context, runnerID string) (*corev1.Runner, error) {
	row := s.db.QueryRowContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, display_name, standby_until, metadata_json, runner_labels_json
		from runners where id = $1
	`, runnerID)
	return scanRunner(row)
}

func (s *RunnerStore) GetRunnersByIDs(ctx context.Context, runnerIDs []string) (map[string]*corev1.Runner, error) {
	ids := dedupeNonEmptyStrings(runnerIDs)
	if len(ids) == 0 {
		return map[string]*corev1.Runner{}, nil
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, display_name, standby_until, metadata_json, runner_labels_json
		from runners
		where id in (`+inSQL+`)
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]*corev1.Runner, len(ids))
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		out[r.Id] = r
	}
	return out, rows.Err()
}

func (s *RunnerStore) RunnerSubject(ctx context.Context, runnerID string) (string, error) {
	var subjectID string
	err := s.db.QueryRowContext(ctx, `select subject_id from runners where id = $1`, runnerID).Scan(&subjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", storage.ErrNotFound
	}
	return subjectID, err
}

func (s *RunnerStore) RunnerSubjects(ctx context.Context, runnerIDs []string) (map[string]string, error) {
	out := make(map[string]string, len(runnerIDs))
	ids := dedupeNonEmptyStrings(runnerIDs)
	if len(ids) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, ids)
	rows, err := s.db.QueryContext(ctx, `select id, subject_id from runners where id in (`+inSQL+`)`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, subjectID string
		if err := rows.Scan(&id, &subjectID); err != nil {
			return nil, err
		}
		out[id] = subjectID
	}
	return out, rows.Err()
}

func (s *RunnerStore) SetRunnerLabels(ctx context.Context, runnerID string, labels []string) (*corev1.Runner, error) {
	encoded, err := storage.MarshalDaemonLabels(labels)
	if err != nil {
		return nil, err
	}
	labelsJSON := "[]"
	if len(encoded) > 0 {
		labelsJSON = string(encoded)
	}
	res, err := s.db.ExecContext(ctx, `update runners set runner_labels_json = $2 where id = $1`, runnerID, labelsJSON)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetRunner(ctx, runnerID); err != nil {
			return nil, err
		}
	}
	return s.GetRunner(ctx, runnerID)
}

func (s *RunnerStore) RenameRunner(ctx context.Context, runnerID, displayName string) (*corev1.Runner, error) {
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var account string
		err := tx.QueryRowContext(ctx, `select account from runners where id = $1 for update`, runnerID).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return storage.ErrNotFound
		}
		if err != nil {
			return err
		}
		if displayName != "" {
			var conflict bool
			if err := tx.QueryRowContext(ctx, `
				select exists (
					select 1 from runners
					where account = $1 and id <> $2
					  and lower(coalesce(nullif(display_name, ''), name)) = lower($3)
				)
			`, account, runnerID, displayName).Scan(&conflict); err != nil {
				return err
			}
			if conflict {
				return storage.ErrConflict
			}
		}
		_, err = tx.ExecContext(ctx, `update runners set display_name = $2 where id = $1`, runnerID, displayName)
		return err
	}); err != nil {
		return nil, err
	}
	return s.GetRunner(ctx, runnerID)
}

func (s *RunnerStore) ListRunners(ctx context.Context, subjectID string) ([]*corev1.Runner, error) {
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, display_name, standby_until, metadata_json, runner_labels_json
		from runners where subject_id = $1 order by created_at asc
	`, subjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunners(rows)
}

func (s *RunnerStore) ListRunnersForAccounts(ctx context.Context, accounts []string) ([]*corev1.Runner, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	inSQL, inArgs := inClauseStrings(1, accounts)
	rows, err := s.db.QueryContext(ctx, `
		select id, account, name, runtime, version, status, last_seen_at, created_at, display_name, standby_until, metadata_json, runner_labels_json
		from runners where account in (`+inSQL+`) order by created_at asc
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunners(rows)
}

func (s *RunnerStore) ExposeRunner(ctx context.Context, runnerID, sliceID, exposedBy string) error {
	_, err := s.db.ExecContext(ctx, upsertDoNothingValuesSQL(
		dialectForDB(s.db),
		"runner_slice_exposures",
		[]string{"runner_id", "slice_id", "exposed_by"},
		[]string{"$1", "$2", "$3"},
		[]string{"runner_id", "slice_id"},
	), runnerID, sliceID, exposedBy)
	return err
}

func (s *RunnerStore) UnexposeRunner(ctx context.Context, runnerID, sliceID string) error {
	_, err := s.db.ExecContext(ctx, `delete from runner_slice_exposures where runner_id = $1 and slice_id = $2`, runnerID, sliceID)
	return err
}

func (s *RunnerStore) RunnerExposedTo(ctx context.Context, runnerID, sliceID string) (bool, error) {
	var exposed bool
	err := s.db.QueryRowContext(ctx, `
		select exists(select 1 from runner_slice_exposures where runner_id = $1 and slice_id = $2)
	`, runnerID, sliceID).Scan(&exposed)
	return exposed, err
}

func (s *RunnerStore) ListRunnerExposures(ctx context.Context, runnerIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(runnerIDs) == 0 {
		return out, nil
	}
	inSQL, inArgs := inClauseStrings(1, runnerIDs)
	rows, err := s.db.QueryContext(ctx, `
		select runner_id, slice_id from runner_slice_exposures where runner_id in (`+inSQL+`) order by created_at, slice_id
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runnerID, sliceID string
		if err := rows.Scan(&runnerID, &sliceID); err != nil {
			return nil, err
		}
		out[runnerID] = append(out[runnerID], sliceID)
	}
	return out, rows.Err()
}

func (s *RunnerStore) ListRunnersExposedToSlice(ctx context.Context, sliceID string) ([]*corev1.Runner, error) {
	rows, err := s.db.QueryContext(ctx, `
		select r.id, r.account, r.name, r.runtime, r.version, r.status, r.last_seen_at, r.created_at, r.display_name, r.standby_until, r.metadata_json, r.runner_labels_json
		from runners r
		join runner_slice_exposures e on e.runner_id = r.id
		where e.slice_id = $1
		order by r.created_at asc
	`, sliceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunners(rows)
}

func (s *RunnerStore) ListRunnersExposedToSlices(ctx context.Context, sliceIDs []string) ([]*corev1.Runner, error) {
	if len(sliceIDs) == 0 {
		return nil, nil
	}
	inSQL, inArgs := inClauseStrings(1, sliceIDs)
	rows, err := s.db.QueryContext(ctx, `
		select r.id, r.account, r.name, r.runtime, r.version, r.status, r.last_seen_at, r.created_at, r.display_name, r.standby_until, r.metadata_json, r.runner_labels_json
		from runners r
		where exists (
			select 1 from runner_slice_exposures e
			where e.runner_id = r.id and e.slice_id in (`+inSQL+`)
		)
		order by r.created_at asc
	`, inArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRunners(rows)
}

func (s *RunnerStore) GetAccountRunnerPool(ctx context.Context, account string) ([]string, []string, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return nil, nil, fmt.Errorf("%w: account is required", ErrInvalid)
	}
	rows, err := s.db.QueryContext(ctx, `
		select p.runner_id, coalesce(nullif(r.display_name, ''), r.name, p.runner_id)
		from account_runner_pools p
		left join runners r on r.id = p.runner_id
		where p.account_id = $1
		order by p.position, p.added_at
	`, account)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids, names []string
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		names = append(names, name)
	}
	return ids, names, rows.Err()
}

func (s *RunnerStore) SetAccountRunnerPool(ctx context.Context, account string, runnerIDs []string) ([]string, []string, error) {
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return nil, nil, fmt.Errorf("%w: account is required", ErrInvalid)
	}
	runnerIDs = storage.NormalizeRunnerPool(runnerIDs)
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `delete from account_runner_pools where account_id = $1`, account); err != nil {
			return err
		}
		for i, runnerID := range runnerIDs {
			if _, err := tx.ExecContext(ctx, `
				insert into account_runner_pools(account_id, runner_id, position) values ($1, $2, $3)
			`, account, runnerID, i); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return s.GetAccountRunnerPool(ctx, account)
}

func (s *RunnerStore) ListAccountsByRunnerPool(ctx context.Context, runnerIDs []string) (map[string][]string, error) {
	ids := dedupeNonEmptyStrings(runnerIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	out := map[string][]string{}
	err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select runner_id, account_id
			from account_runner_pools
			where runner_id in (`+inSQL+`)
			order by account_id
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var runnerID, acct string
			if err := rows.Scan(&runnerID, &acct); err != nil {
				return err
			}
			out[runnerID] = append(out[runnerID], acct)
		}
		return rows.Err()
	})
	return out, err
}

func (s *RunnerStore) GetSliceRunnerPool(ctx context.Context, sliceID string) ([]string, []string, error) {
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return nil, nil, fmt.Errorf("%w: slice_id is required", ErrInvalid)
	}
	rows, err := s.db.QueryContext(ctx, `
		select p.runner_id, coalesce(nullif(r.display_name, ''), r.name, p.runner_id)
		from slice_runner_pools p
		left join runners r on r.id = p.runner_id
		where p.slice_id = $1
		order by p.position, p.added_at
	`, sliceID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids, names []string
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		names = append(names, name)
	}
	return ids, names, rows.Err()
}

func (s *RunnerStore) SetSliceRunnerPool(ctx context.Context, sliceID string, runnerIDs []string) ([]string, []string, error) {
	sliceID = strings.TrimSpace(sliceID)
	if sliceID == "" {
		return nil, nil, fmt.Errorf("%w: slice_id is required", ErrInvalid)
	}
	runnerIDs = storage.NormalizeRunnerPool(runnerIDs)
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var exists bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from slices where id = $1 and deleted_at is null)`, sliceID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `delete from slice_runner_pools where slice_id = $1`, sliceID); err != nil {
			return err
		}
		for i, runnerID := range runnerIDs {
			if _, err := tx.ExecContext(ctx, `
				insert into slice_runner_pools(slice_id, runner_id, position) values ($1, $2, $3)
			`, sliceID, runnerID, i); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	return s.GetSliceRunnerPool(ctx, sliceID)
}

func (s *RunnerStore) ListSliceIDsByRunnerPool(ctx context.Context, runnerIDs []string) (map[string][]string, error) {
	ids := dedupeNonEmptyStrings(runnerIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	out := map[string][]string{}
	err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select p.runner_id, p.slice_id
			from slice_runner_pools p
			join slices s on s.id = p.slice_id
			where p.runner_id in (`+inSQL+`) and s.deleted_at is null
			order by p.slice_id
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var runnerID, sliceID string
			if err := rows.Scan(&runnerID, &sliceID); err != nil {
				return err
			}
			out[runnerID] = append(out[runnerID], sliceID)
		}
		return rows.Err()
	})
	return out, err
}

func dedupeNonEmptyStrings(in []string) []string {
	ids := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func scanRunners(rows *sql.Rows) ([]*corev1.Runner, error) {
	var out []*corev1.Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanRunner(row scanner) (*corev1.Runner, error) {
	var (
		r                     corev1.Runner
		lastSeenAt, createdAt time.Time
		standbyUntil          sql.NullTime
		metadataRaw           []byte
		labelsRaw             []byte
	)
	if err := row.Scan(&r.Id, &r.Account, &r.Name, &r.Runtime, &r.Version, &r.Status, &lastSeenAt, &createdAt, &r.DisplayName, &standbyUntil, &metadataRaw, &labelsRaw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	if len(metadataRaw) > 0 {
		if meta, err := storage.UnmarshalRunnerMetadata(metadataRaw); err == nil {
			r.Metadata = meta
		}
	}
	if len(labelsRaw) > 0 {
		if labels, err := storage.UnmarshalDaemonLabels(labelsRaw); err == nil {
			r.Labels = labels
		}
	}
	r.LastSeenAt = lastSeenAt.UTC().Format(time.RFC3339Nano)
	r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	r.Status = storage.EffectiveDaemonStatus(r.Status, lastSeenAt, standbyUntil.Time, time.Now())
	return &r, nil
}
