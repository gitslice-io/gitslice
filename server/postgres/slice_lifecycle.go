package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"gitslice.io/gitslice/server/storage"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

// Rename gives the slice a new name. Its earlier name becomes an alias that
// still resolves to it and that no other slice can take; the slice's own
// earlier name can be taken back. The slice id, definition and changesets are
// untouched, apart from the name the changeset tables repeat.
func (s *SliceStore) Rename(ctx context.Context, sliceID, newName string) (*corev1.Slice, error) {
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var accountID, account, oldName string
		err := tx.QueryRowContext(ctx, `
			select slices.account_id, accounts.slug, slices.slug
			from slices
			join accounts on accounts.id = slices.account_id
			where slices.id = $1 and slices.deleted_at is null
			for update
		`, sliceID).Scan(&accountID, &account, &oldName)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		ref, err := storage.NormalizeSliceRef(&corev1.SliceRef{Account: account, Slice: newName})
		if err != nil {
			return err
		}
		newName = ref.Slice
		if newName == oldName {
			return fmt.Errorf("%w: slice %s/%s already has that name", ErrInvalid, account, oldName)
		}

		var takenBy string
		err = tx.QueryRowContext(ctx, `select id from slices where account_id = $1 and slug = $2`, accountID, newName).Scan(&takenBy)
		if err == nil {
			return fmt.Errorf("%w: slice %s/%s already exists", ErrConflict, account, newName)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var aliasOf string
		err = tx.QueryRowContext(ctx, `select slice_id from slice_aliases where account_id = $1 and slug = $2`, accountID, newName).Scan(&aliasOf)
		switch {
		case err == nil && aliasOf != sliceID:
			return fmt.Errorf("%w: slice name %s/%s is reserved: another slice was renamed from it", ErrConflict, account, newName)
		case err == nil:
			// Taking back one of its own earlier names.
			if _, err := tx.ExecContext(ctx, `delete from slice_aliases where account_id = $1 and slug = $2`, accountID, newName); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}

		if _, err := tx.ExecContext(ctx, `update slices set slug = $2, updated_at = now() where id = $1`, sliceID, newName); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `insert into slice_aliases(account_id, slug, slice_id) values ($1, $2, $3)`, accountID, oldName, sliceID); err != nil {
			return err
		}
		// These tables repeat the slice's name next to its id.
		for _, table := range []string{"changesets", "changeset_stacks", "git_imports"} {
			if _, err := tx.ExecContext(ctx, `update `+table+` set authoring_slice = $2 where authoring_slice_id = $1`, sliceID, newName); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, sliceID)
}

// SetDescription sets the slice's description ("" clears it).
func (s *SliceStore) SetDescription(ctx context.Context, sliceID, description string) (*corev1.Slice, error) {
	if _, _, hasGuard := storage.ExpectedAccountRefFrom(ctx); hasGuard {
		if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
			if err := verifyExpectedAccountRefFromContextTx(ctx, tx, s.db, ""); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `
				update slices set description = $2, updated_at = now()
				where id = $1 and deleted_at is null
			`, sliceID, description)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err == nil && n == 0 {
				return ErrNotFound
			}
			return nil
		}); err != nil {
			return nil, err
		}
		return s.Get(ctx, sliceID)
	}
	res, err := s.db.ExecContext(ctx, `
		update slices set description = $2, updated_at = now()
		where id = $1 and deleted_at is null
	`, sliceID, description)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, sliceID)
}

// SetMergeOnSubmit turns merging stale changesets on submit on or off.
func (s *SliceStore) SetMergeOnSubmit(ctx context.Context, sliceID string, enabled bool) (*corev1.Slice, error) {
	res, err := s.db.ExecContext(ctx, `
		update slices set merge_on_submit = $2, updated_at = now()
		where id = $1 and deleted_at is null
	`, sliceID, enabled)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, sliceID)
}

// SetMergeQueueMode configures the slice's speculative merge queue mode.
func (s *SliceStore) SetMergeQueueMode(ctx context.Context, sliceID, mode string) (*corev1.Slice, error) {
	norm, err := storage.NormalizeMergeQueueMode(mode)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx, `
		update slices set merge_queue_mode = $2, updated_at = now()
		where id = $1 and deleted_at is null
	`, sliceID, norm)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, sliceID)
}

// SetArchived archives the slice or restores it. Setting the state it is
// already in is not an error.
func (s *SliceStore) SetArchived(ctx context.Context, sliceID string, archived bool) (*corev1.Slice, error) {
	res, err := s.db.ExecContext(ctx, `
		update slices
		set archived_at = case when $2 then coalesce(archived_at, now()) else null end,
		    updated_at = now()
		where id = $1 and deleted_at is null
	`, sliceID, archived)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return nil, ErrNotFound
	}
	return s.Get(ctx, sliceID)
}

// ChangesetCounts returns how many changesets the slice authored and how many
// of them are still open (neither landed nor abandoned).
func (s *SliceStore) ChangesetCounts(ctx context.Context, sliceID string) (total, open int, err error) {
	err = s.db.QueryRowContext(ctx, `
		select count(*), coalesce(sum(case when status not in ('submitted', 'abandoned') then 1 else 0 end), 0)
		from changesets
		where authoring_slice_id = $1
	`, sliceID).Scan(&total, &open)
	return total, open, err
}

// Retire removes a slice that has changesets, which Delete refuses to do. The
// row stays so the changesets and the name stay valid, but the slice no
// longer resolves or lists and covers no paths. Secrets apply to folders, not
// slices, so they stay. It fails if any changeset is still open.
func (s *SliceStore) Retire(ctx context.Context, sliceID string) error {
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var live bool
		if err := tx.QueryRowContext(ctx, `select deleted_at is null from slices where id = $1 for update`, sliceID).Scan(&live); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if !live {
			return ErrNotFound
		}
		var open int
		if err := tx.QueryRowContext(ctx, `
			select count(*) from changesets where authoring_slice_id = $1 and status not in ('submitted', 'abandoned')
		`, sliceID).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return fmt.Errorf("%w: slice has %d open changeset(s)", ErrConflict, open)
		}
		for _, stmt := range []string{
			`delete from slice_included_paths where slice_id = $1`,
			`delete from slice_git_mirrors where slice_id = $1`,
			`update slices set deleted_at = now(), updated_at = now() where id = $1`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, sliceID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResolveRetired finds a retired slice by the name or former alias it had.
func (s *SliceStore) ResolveRetired(ctx context.Context, ref *corev1.SliceRef) (*corev1.Slice, error) {
	ref, err := storage.NormalizeSliceRef(ref)
	if err != nil {
		return nil, err
	}
	cols := sliceSelectColumnsFor(dialectForDB(s.db))
	row := s.db.QueryRowContext(ctx, `
		select `+cols+`
		from slices
		join accounts on accounts.id = slices.account_id
		where accounts.slug = $1 and slices.slug = $2 and slices.deleted_at is not null
	`, ref.Account, ref.Slice)
	slice, err := scanSlice(row)
	if errors.Is(err, ErrNotFound) {
		row = s.db.QueryRowContext(ctx, `
			select `+cols+`
			from slice_aliases a
			join accounts on accounts.id = a.account_id
			join slices on slices.id = a.slice_id
			where accounts.slug = $1 and a.slug = $2 and slices.deleted_at is not null
		`, ref.Account, ref.Slice)
		slice, err = scanSlice(row)
	}
	if err != nil {
		return nil, err
	}
	if err := s.hydrateSlices(ctx, []*corev1.Slice{slice}); err != nil {
		return nil, err
	}
	return slice, nil
}
