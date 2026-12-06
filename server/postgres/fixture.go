package postgres

import (
	"context"
	"time"

	"gitslice.io/gitslice/core/objectid"
)

// seedBootstrap inserts the minimum state a fresh database needs to function: the
// initial empty-tree commit and the global ref pointing at it. It is idempotent
// (on conflict do nothing). No accounts, subjects, or slices are seeded — those
// are created at runtime via authenticated provisioning (ChooseUsername).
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
