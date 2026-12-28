package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/vfs"
)

// VFS returns the SQL-backed *vfs.FS attached to this RepositoryStore (nil
// until DB.SetTreeStore has been called).
func (s *RepositoryStore) VFS() *vfs.FS {
	if s == nil {
		return nil
	}
	return s.vfs
}

func (s *RepositoryStore) setTreeStore(trees *treestore.Store) {
	s.trees = trees
	if trees == nil {
		s.vfs = nil
		return
	}
	fsys, err := vfs.Open(
		nil,
		&sqlVFSMetaStore{repo: s},
		vfs.WithTreeStore(trees),
		vfs.WithClock(func() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }),
		vfs.WithMaxLandingRetries(5),
	)
	if err == nil {
		s.vfs = fsys
	}
}

// sqlVFSMetaStore implements vfs.MetaStore on PostgreSQL / MySQL / TiDB via
// *RepositoryStore.
type sqlVFSMetaStore struct {
	repo *RepositoryStore
}

func (m *sqlVFSMetaStore) GetRef(ctx context.Context, name string) (vfs.Ref, error) {
	return getVFSRefFrom(ctx, m.repo.db, name, "")
}

func (m *sqlVFSMetaStore) GetCommit(ctx context.Context, id string) (vfs.Commit, error) {
	c, err := m.repo.GetCommit(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return vfs.Commit{}, vfs.ErrNotFound
		}
		return vfs.Commit{}, err
	}
	return vfsCommitFromProto(c), nil
}

func (m *sqlVFSMetaStore) GetCommits(ctx context.Context, ids []string) (map[string]vfs.Commit, error) {
	loaded, err := m.repo.GetCommits(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]vfs.Commit, len(loaded))
	for id, c := range loaded {
		if c != nil {
			out[id] = vfsCommitFromProto(c)
		}
	}
	return out, nil
}

func (m *sqlVFSMetaStore) FileChanges(ctx context.Context, commitID string) ([]vfs.FileChange, error) {
	rows, err := m.repo.readDB().QueryContext(ctx, `
		select path, coalesce(old_path, ''), change_kind, coalesce(content_hash, '')
		from commit_entity_changes
		where commit_id = $1 and kind = 'file'
	`, commitID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []vfs.FileChange
	for rows.Next() {
		var fc vfs.FileChange
		var kind string
		if err := rows.Scan(&fc.Path, &fc.PreviousPath, &kind, &fc.NewContentHash); err != nil {
			return nil, err
		}
		fc.Kind = vfs.ChangeKind(kind)
		out = append(out, fc)
	}
	return out, rows.Err()
}

func (m *sqlVFSMetaStore) WithTx(ctx context.Context, fn func(ctx context.Context, tx vfs.MetaTx) error) error {
	tx, err := m.repo.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// Acquire the account guard BEFORE fn invokes tx.GetRef (which locks refs)
	// so VFS direct writes follow the canonical accounts -> refs lock order
	// and can never deadlock with concurrent account-ref migrations.
	var (
		guard         accountRefGuard
		hasGuard      bool
		accountExists bool
	)
	if g, ok := accountRefGuardFrom(ctx); ok {
		if ferr := m.repo.globalFreeze.check("vfs_with_tx", g.targetRef, g.account, ""); ferr != nil {
			_ = tx.Rollback()
			return ferr
		}
		guard = g
		hasGuard = true
		exists, gerr := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, m.repo.db, guard.account, guard.targetRef)
		if gerr != nil {
			_ = tx.Rollback()
			return gerr
		}
		accountExists = exists
	}
	vtx := &sqlVFSMetaTx{
		tx:           tx,
		d:            dialectForDB(m.repo.db),
		globalFreeze: m.repo.globalFreeze,
	}
	if err := fn(ctx, vtx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if hasGuard && accountExists {
		if err := recordAccountMutationTx(ctx, tx, guard.account, guard.targetRef, "vfs_direct_commit", ""); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

// sqlVFSMetaTx implements vfs.MetaTx on an open *sql.Tx and exposes the
// underlying transaction so server/postgres commit hooks can update secondary
// tables (path_heads, outbox, commit_changed_paths, entity history) atomically.
type sqlVFSMetaTx struct {
	tx           *sql.Tx
	d            sqldb.Dialect
	globalFreeze *globalRefFreezeState
}

func (t *sqlVFSMetaTx) SQLTx() *sql.Tx         { return t.tx }
func (t *sqlVFSMetaTx) Dialect() sqldb.Dialect { return t.d }

func (t *sqlVFSMetaTx) GetRef(ctx context.Context, name string) (vfs.Ref, error) {
	return getVFSRefFrom(ctx, t.tx, name, rowLockNoKeyUpdateDialect(t.d))
}

func (t *sqlVFSMetaTx) PutCommit(ctx context.Context, commit vfs.Commit, _ []vfs.FileChange) error {
	parentIDs := commit.ParentIDs
	if parentIDs == nil {
		parentIDs = []string{}
	}
	changedPaths := commit.ChangedPaths
	if changedPaths == nil {
		changedPaths = []string{}
	}
	parentJSON, err := encodeJSON(parentIDs)
	if err != nil {
		return err
	}
	changedJSON, err := encodeJSON(changedPaths)
	if err != nil {
		return err
	}
	var firstParent string
	if len(parentIDs) > 0 {
		firstParent = parentIDs[0]
	}
	commitInsertSQL := t.d.UpsertDoNothingSQL(
		"commits",
		[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
		[]string{"id"},
		1,
	)
	_, err = t.tx.ExecContext(ctx, commitInsertSQL,
		commit.ID,
		parentJSON,
		nullString(firstParent),
		commit.RootTreeID,
		commit.Author,
		commit.Message,
		commit.CreatedAt.UTC().Truncate(time.Microsecond),
		changedJSON,
		"{}",
	)
	return err
}

func (t *sqlVFSMetaTx) CompareAndSwapRef(ctx context.Context, name, expectedCommitID string, next vfs.Ref) error {
	if err := t.globalFreeze.check("vfs_compare_and_swap_ref", name, "", ""); err != nil {
		return err
	}
	now := next.UpdatedAt.UTC().Truncate(time.Microsecond)
	if expectedCommitID == "" {
		insertSQL := t.d.UpsertDoNothingSQL(
			"refs",
			[]string{"name", "commit_id", "version", "updated_at", "updated_by"},
			[]string{"name"},
			1,
		)
		res, err := t.tx.ExecContext(ctx, insertSQL, name, next.CommitID, max(next.Version, int64(1)), now, next.UpdatedBy)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return vfs.ErrConflict
		}
		return nil
	}
	res, err := t.tx.ExecContext(ctx, `
		update refs
		set commit_id = $1, version = version + 1, updated_at = $2, updated_by = $3
		where name = $4 and commit_id = $5
	`, next.CommitID, now, next.UpdatedBy, name, expectedCommitID)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return vfs.ErrConflict
	}
	return nil
}

func getVFSRefFrom(ctx context.Context, q dbtx, name, lockClause string) (vfs.Ref, error) {
	var ref vfs.Ref
	var updatedAt time.Time
	query := `
		select name, commit_id, version, updated_at, coalesce(updated_by, '')
		from refs
		where name = $1
	`
	if lockClause != "" {
		query += " " + lockClause
	}
	err := q.QueryRowContext(ctx, query, name).Scan(&ref.Name, &ref.CommitID, &ref.Version, &updatedAt, &ref.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return vfs.Ref{}, vfs.ErrNotFound
	}
	if err != nil {
		return vfs.Ref{}, err
	}
	ref.UpdatedAt = updatedAt.UTC()
	return ref, nil
}

func vfsCommitFromProto(c *corev1.Commit) vfs.Commit {
	createdAt, _ := time.Parse(time.RFC3339Nano, c.GetCreatedAt())
	return vfs.Commit{
		ID:           c.GetId(),
		ParentIDs:    append([]string(nil), c.GetParentIds()...),
		RootTreeID:   c.GetRootTreeId(),
		Author:       c.GetAuthor(),
		Message:      c.GetMessage(),
		CreatedAt:    createdAt,
		ChangedPaths: append([]string(nil), c.GetChangedPaths()...),
	}
}

func mapVFSError(err error, p string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, vfs.ErrNotFound) || errors.Is(err, treestore.ErrNotFound) {
		return ErrNotFound
	}
	if errors.Is(err, vfs.ErrNotDirectory) {
		if p != "" {
			return fmt.Errorf("%w: %s is not a directory", ErrInvalid, p)
		}
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if errors.Is(err, vfs.ErrConflict) {
		return ErrConflict
	}
	if errors.Is(err, vfs.ErrInvalidPath) {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return err
}

var (
	_ vfs.MetaStore = (*sqlVFSMetaStore)(nil)
	_ vfs.MetaTx    = (*sqlVFSMetaTx)(nil)
)
