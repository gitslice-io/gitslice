package postgres

import (
	"context"
	"fmt"
	"time"

	"gitslice.io/gitslice/core/objectid"
)

// seedBootstrap ensures the deterministic initial empty-tree commit exists and
// bootstraps refs/global/main ONLY for a completely fresh database.
//
// Safety invariants:
//   - Existing databases with refs/global/main present leave its head untouched.
//   - Retired per-account databases (refs/global/main absent, canonical
//     refs/accounts/<slug>/main present, zero accounts referencing global) do
//     NOT resurrect refs/global/main.
//   - Databases where refs/global/main is missing while one or more accounts
//     still reference it (or have inconsistent non-canonical defaults) fail
//     closed with an integrity error instead of silently resetting history.
func (d *DB) seedBootstrap(ctx context.Context) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	parentJSON, err := encodeJSON([]string{})
	if err != nil {
		return err
	}
	changedJSON, err := encodeJSON([]string{})
	if err != nil {
		return err
	}
	rootTreeID := objectid.EmptyTreeID()
	initialCommitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:    nil,
		RootTreeID:   rootTreeID,
		Author:       "system",
		Message:      "Initial empty tree",
		CreatedAt:    now,
		ChangedPaths: nil,
	})
	commitSQL := d.Dialect().UpsertDoNothingSQL(
		"commits",
		[]string{"id", "parent_ids", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
		[]string{"id"},
		1,
	)
	if _, err := tx.ExecContext(ctx, commitSQL, initialCommitID, parentJSON, rootTreeID, "system", "Initial empty tree", now, changedJSON, "{}"); err != nil {
		return err
	}

	var globalRefExists bool
	if err := tx.QueryRowContext(ctx, `
		select exists(select 1 from refs where name = $1)
	`, DefaultTargetRef).Scan(&globalRefExists); err != nil {
		return err
	}
	if globalRefExists {
		return tx.Commit()
	}

	var legacyAccountCount int64
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from accounts
		where default_target_ref = $1 or trim(coalesce(default_target_ref, '')) = ''
	`, DefaultTargetRef).Scan(&legacyAccountCount); err != nil {
		return err
	}
	if legacyAccountCount > 0 {
		return fmt.Errorf("bootstrap integrity error: %d account(s) reference %s, which is missing from refs", legacyAccountCount, DefaultTargetRef)
	}

	var invalidAccountCount int64
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from accounts
		where default_target_ref <> $1
		  and default_target_ref <> concat('refs/accounts/', slug, '/main')
	`, DefaultTargetRef).Scan(&invalidAccountCount); err != nil {
		return err
	}
	if invalidAccountCount > 0 {
		return fmt.Errorf("bootstrap integrity error: %d account(s) have non-canonical default_target_ref while %s is absent", invalidAccountCount, DefaultTargetRef)
	}

	var perAccountRefCount int64
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from refs
		where name like 'refs/accounts/%/main'
	`).Scan(&perAccountRefCount); err != nil {
		return err
	}
	if perAccountRefCount > 0 {
		// Fully migrated / global-retired database: never recreate refs/global/main.
		return tx.Commit()
	}

	var totalAccountCount int64
	if err := tx.QueryRowContext(ctx, `select count(*) from accounts`).Scan(&totalAccountCount); err != nil {
		return err
	}
	if totalAccountCount > 0 {
		return fmt.Errorf("bootstrap integrity error: %d account(s) exist with no canonical per-account refs while %s is absent", totalAccountCount, DefaultTargetRef)
	}

	refSQL := d.Dialect().UpsertDoNothingSQL(
		"refs",
		[]string{"name", "commit_id", "version", "updated_at", "updated_by"},
		[]string{"name"},
		1,
	)
	if _, err := tx.ExecContext(ctx, refSQL, DefaultTargetRef, initialCommitID, 1, time.Now().UTC(), "system"); err != nil {
		return err
	}
	return tx.Commit()
}
