package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

// ListRefs returns all refs ordered by name.
func (s *RepositoryStore) ListRefs(ctx context.Context) ([]*corev1.Ref, error) {
	rows, err := s.db.QueryContext(ctx, `
		select name, commit_id, updated_at, coalesce(updated_by, '')
		from refs
		order by name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.Ref
	for rows.Next() {
		var ref corev1.Ref
		var updatedAt time.Time
		if err := rows.Scan(&ref.Name, &ref.CommitId, &updatedAt, &ref.UpdatedBy); err != nil {
			return nil, err
		}
		ref.UpdatedAt = formatTime(updatedAt)
		out = append(out, &ref)
	}
	return out, rows.Err()
}

// EnsureAccountRef idempotently provisions refs/accounts/<account>/main and
// updates accounts.default_target_ref atomically. If /<account> already exists
// in refs/global/main's root tree, its subtree is forked in O(1) object writes
// into a 1-entry root tree "/" containing only <account>; otherwise an empty
// root tree is used.
func (s *RepositoryStore) EnsureAccountRef(ctx context.Context, account string) (targetRef string, headCommitID string, err error) {
	slug, err := storage.NormalizeSlug(account, "account")
	if err != nil {
		return "", "", err
	}
	targetRef = storage.AccountMainRef(slug)
	accountRoot := "/" + slug
	d := dialectForDB(s.db)

	const maxForkCASAttempts = 5
	for attempt := 0; attempt < maxForkCASAttempts; attempt++ {
		// Fast check outside any lock: only fast-return when accounts.default_target_ref
		// already points to targetRef AND refs[targetRef] exists. Never blindly
		// overwrite default_target_ref from an unlocked check so a rolled-back
		// account can never snap back to a stale ref.
		var configuredRef string
		err := s.db.QueryRowContext(ctx, `
			select default_target_ref
			from accounts
			where slug = $1
		`, slug).Scan(&configuredRef)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", ErrNotFound
		}
		if err != nil {
			return "", "", err
		}
		if normalizeTargetRef(configuredRef) == targetRef {
			var existingCommitID string
			err := s.db.QueryRowContext(ctx, `
				select commit_id
				from refs
				where name = $1
			`, targetRef).Scan(&existingCommitID)
			if err == nil && existingCommitID != "" {
				return targetRef, existingCommitID, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", "", err
			}
		}

		// Read refs/global/main and construct the isolated 1-entry root tree
		// outside any DB transaction so slow object-store I/O never holds locks.
		var observedGlobalCommitID, globalRootTreeID string
		err = s.db.QueryRowContext(ctx, `
			select r.commit_id, c.root_tree_id
			from refs r
			join commits c on c.id = r.commit_id
			where r.name = $1
		`, DefaultTargetRef).Scan(&observedGlobalCommitID, &globalRootTreeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", "", err
		}

		accountRootTreeID, hasAccountDir, accountRootEntry, err := buildAccountRootTree(ctx, s.trees, globalRootTreeID, slug)
		if err != nil {
			return "", "", err
		}

		var createdCommitID string
		var retryCAS bool
		txErr := execInTx(ctx, s.db, func(tx *sql.Tx) error {
			var accountID string
			if err := tx.QueryRowContext(ctx, `
				select id
				from accounts
				where slug = $1
				for update
			`, slug).Scan(&accountID); errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}

			// Re-check under the account row lock in case another caller raced us.
			var racedCommitID string
			err := tx.QueryRowContext(ctx, `
				select commit_id
				from refs
				where name = $1
			`, targetRef).Scan(&racedCommitID)
			if err == nil && racedCommitID != "" {
				if _, err := tx.ExecContext(ctx, `
					update accounts
					set default_target_ref = $1, updated_at = now()
					where id = $2 and default_target_ref <> $1
				`, targetRef, accountID); err != nil {
					return err
				}
				createdCommitID = racedCommitID
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			// Verify refs/global/main did not move while we built accountRootTreeID,
			// acquiring a shared lock in canonical accounts -> refs order.
			if observedGlobalCommitID != "" {
				var currentGlobalCommitID string
				if err := tx.QueryRowContext(ctx, `
					select commit_id
					from refs
					where name = $1
					`+rowLockShareFor(s.db), DefaultTargetRef).Scan(&currentGlobalCommitID); err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if currentGlobalCommitID != observedGlobalCommitID {
					retryCAS = true
					return errRetryAccountRefFork
				}
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			changedPaths := []string{}
			if hasAccountDir {
				changedPaths = []string{accountRoot}
			}
			commitID := objectid.CommitID(objectid.CommitObject{
				ParentIDs:    nil,
				RootTreeID:   accountRootTreeID,
				Author:       "system",
				Message:      "Initialize account ref " + targetRef,
				CreatedAt:    now,
				ChangedPaths: changedPaths,
			})
			parentJSON, err := encodeJSON([]string{})
			if err != nil {
				return err
			}
			changedJSON, err := encodeJSON(changedPaths)
			if err != nil {
				return err
			}
			commitSQL := d.UpsertDoNothingSQL(
				"commits",
				[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
				[]string{"id"},
				1,
			)
			if _, err := tx.ExecContext(ctx, commitSQL, commitID, parentJSON, nil, accountRootTreeID, "system", "Initialize account ref "+targetRef, now, changedJSON, "{}"); err != nil {
				return err
			}
			refSQL := d.UpsertDoNothingSQL(
				"refs",
				[]string{"name", "commit_id", "version", "updated_at", "updated_by"},
				[]string{"name"},
				1,
			)
			if _, err := tx.ExecContext(ctx, refSQL, targetRef, commitID, 1, now, "system"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				update accounts
				set default_target_ref = $1, updated_at = $2
				where id = $3
			`, targetRef, now, accountID); err != nil {
				return err
			}
			if hasAccountDir {
				if err := insertCommitChangedPathsTx(ctx, tx, d, targetRef, commitID, changedPaths, now); err != nil {
					return err
				}
				if accountRootEntry != nil {
					if err := upsertPathHeadTx(ctx, tx, d, targetRef, pathHeadFromTreeEntry(*accountRootEntry), "", ""); err != nil {
						return err
					}
				}
				if err := populateForkedAccountEntitiesTx(ctx, tx, s.trees, d, targetRef, commitID, observedGlobalCommitID, accountRootTreeID, accountRoot, now); err != nil {
					return err
				}
			}
			if err := setMaterializedHeadTx(ctx, tx, d, targetRef, commitID); err != nil {
				return err
			}
			createdCommitID = commitID
			return nil
		})
		if errors.Is(txErr, errRetryAccountRefFork) && retryCAS {
			continue
		}
		if txErr != nil {
			return "", "", txErr
		}
		return targetRef, createdCommitID, nil
	}
	return "", "", ErrConflict
}

var errRetryAccountRefFork = errors.New("retry account ref fork")

func (s *RepositoryStore) ensureAccountDefaultRefMatches(ctx context.Context, slug, targetRef string) error {
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		var accountID string
		err := tx.QueryRowContext(ctx, `
			select id
			from accounts
			where slug = $1
		`, slug).Scan(&accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			update accounts
			set default_target_ref = $1, updated_at = now()
			where id = $2 and default_target_ref <> $1
		`, targetRef, accountID)
		return err
	})
}

// buildAccountRootTree constructs a 1-entry root tree "/" containing only
// <slug> -> <account_subtree_id> when /<slug> exists in globalRootTreeID, or
// returns treestore.EmptyRootID() when the account has no tree on global main.
func buildAccountRootTree(
	ctx context.Context,
	trees *treestore.Store,
	globalRootTreeID string,
	slug string,
) (rootTreeID string, hasAccountDir bool, rootEntry *TreeEntry, err error) {
	if trees == nil {
		return treestore.EmptyRootID(), false, nil, nil
	}
	if strings.TrimSpace(globalRootTreeID) != "" {
		entries, err := trees.ListDirectory(ctx, globalRootTreeID, "/")
		if err != nil && !errors.Is(err, treestore.ErrNotFound) {
			return "", false, nil, err
		}
		var deleteEdits []treestore.FileEdit
		for _, e := range entries {
			if e.Name == slug {
				hasAccountDir = true
				te := treeEntryFromTree(e)
				rootEntry = &te
				continue
			}
			deleteEdits = append(deleteEdits, treestore.FileEdit{Op: "delete", Path: "/" + e.Name})
		}
		if hasAccountDir {
			if len(deleteEdits) == 0 {
				return globalRootTreeID, true, rootEntry, nil
			}
			forkedRoot, err := trees.ApplyEdits(ctx, globalRootTreeID, deleteEdits)
			if err != nil {
				return "", false, nil, err
			}
			return forkedRoot, true, rootEntry, nil
		}
	}
	if err := trees.EnsureEmptyRoot(ctx); err != nil {
		return "", false, nil, err
	}
	return treestore.EmptyRootID(), false, nil, nil
}

// populateForkedAccountEntitiesTx populates current_path_entities for a newly
// forked per-account ref so ref_materialized_heads matches the forked tree.
func populateForkedAccountEntitiesTx(
	ctx context.Context,
	tx *sql.Tx,
	trees *treestore.Store,
	d sqldb.Dialect,
	targetRef, commitID, observedGlobalCommitID, accountRootTreeID, accountRoot string,
	committedAt time.Time,
) error {
	d = dialectOrDefault(d)
	// Fast path: if refs/global/main's materialized flat index already reflects
	// observedGlobalCommitID, copy the account's current_path_entities rows in
	// one SQL statement without walking object storage.
	if observedGlobalCommitID != "" {
		var globalMatCommit string
		err := tx.QueryRowContext(ctx, `
			select commit_id
			from ref_materialized_heads
			where target_ref = $1
		`, DefaultTargetRef).Scan(&globalMatCommit)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if globalMatCommit == observedGlobalCommitID {
			var copySQL string
			if isMySQLDialect(d) {
				copySQL = `
					insert ignore into current_path_entities (target_ref, path, account_id, entity_id, kind, content_hash, mode, updated_at)
					select $1, path, account_id, entity_id, kind, content_hash, mode, now()
					from current_path_entities
					where target_ref = $2 and (path = $3 or path like $4 escape '\')
				`
			} else {
				copySQL = `
					insert into current_path_entities (target_ref, path, account_id, entity_id, kind, content_hash, mode, updated_at)
					select $1, path, account_id, entity_id, kind, content_hash, mode, now()
					from current_path_entities
					where target_ref = $2 and (path = $3 or path like $4 escape '\')
					on conflict (target_ref, path) do nothing
				`
			}
			if _, err := tx.ExecContext(ctx, copySQL, targetRef, DefaultTargetRef, accountRoot, likePrefixPattern(accountRoot)); err != nil {
				return err
			}
			return nil
		}
	}
	return backfillCurrentEntitiesFromTreeTx(ctx, tx, trees, d, targetRef, commitID, accountRootTreeID, committedAt)
}

// initialAccountTargetRef derives the initial accounts.default_target_ref
// value for a newly created account from its canonical slug and the
// PerAccountRefs setting.
func initialAccountTargetRef(accountSlug string, perAccountRefs bool) (string, error) {
	if !perAccountRefs {
		return DefaultTargetRef, nil
	}
	slug, err := storage.NormalizeSlug(accountSlug, "account")
	if err != nil {
		return "", err
	}
	return storage.AccountMainRef(slug), nil
}

// initPerAccountRefTx initializes refs/accounts/<slug>/main and sets
// accounts.default_target_ref atomically during account provisioning when
// PerAccountRefs is enabled, avoiding any lock on refs/global/main.
// When newlyCreatedAccount is true, a pre-existing refs/accounts/<slug>/main
// row is treated as an orphaned/inconsistent ref and rejected fail-closed.
func initPerAccountRefTx(
	ctx context.Context,
	tx *sql.Tx,
	d sqldb.Dialect,
	accountID, accountSlug, subjectID string,
	trees *treestore.Store,
	newlyCreatedAccount bool,
) error {
	d = dialectOrDefault(d)
	slug, err := storage.NormalizeSlug(accountSlug, "account")
	if err != nil {
		return err
	}
	targetRef := storage.AccountMainRef(slug)
	accountRoot := "/" + slug
	now := time.Now().UTC().Truncate(time.Microsecond)

	if _, err := tx.ExecContext(ctx, `
		update accounts
		set default_target_ref = $1, updated_at = $2
		where id = $3
	`, targetRef, now, accountID); err != nil {
		return err
	}

	var existingCommitID string
	err = tx.QueryRowContext(ctx, `
		select commit_id
		from refs
		where name = $1
	`, targetRef).Scan(&existingCommitID)
	if err == nil {
		if newlyCreatedAccount {
			return fmt.Errorf("%w: unexpected pre-existing ref %s for newly created account %q", ErrConflict, targetRef, slug)
		}
		if existingCommitID == "" {
			return fmt.Errorf("%w: existing ref %s for account %q has empty commit_id", ErrConflict, targetRef, slug)
		}
		var commitExists bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from commits where id = $1)`, existingCommitID).Scan(&commitExists); err != nil {
			return err
		}
		if !commitExists {
			return fmt.Errorf("%w: existing ref %s for account %q points to missing commit %s", ErrConflict, targetRef, slug, existingCommitID)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	rootTreeID := treestore.EmptyRootID()
	var rootEntry *TreeEntry
	changedPaths := []string{}
	if trees != nil {
		if err := trees.EnsureEmptyRoot(ctx); err != nil {
			return err
		}
		var applyErr error
		rootTreeID, applyErr = trees.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{
			{Op: "mkdir", Path: accountRoot},
		})
		if applyErr != nil {
			return applyErr
		}
		entry, getErr := trees.GetEntry(ctx, rootTreeID, accountRoot)
		if getErr != nil {
			return getErr
		}
		te := treeEntryFromTree(*entry)
		rootEntry = &te
		changedPaths = []string{accountRoot}
	}

	author := strings.TrimSpace(subjectID)
	if author == "" {
		author = "system"
	}
	commitID := objectid.CommitID(objectid.CommitObject{
		ParentIDs:    nil,
		RootTreeID:   rootTreeID,
		Author:       author,
		Message:      "Create account root " + accountRoot,
		CreatedAt:    now,
		ChangedPaths: changedPaths,
	})
	parentJSON, err := encodeJSON([]string{})
	if err != nil {
		return err
	}
	changedJSON, err := encodeJSON(changedPaths)
	if err != nil {
		return err
	}
	commitSQL := d.UpsertDoNothingSQL(
		"commits",
		[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
		[]string{"id"},
		1,
	)
	if _, err := tx.ExecContext(ctx, commitSQL, commitID, parentJSON, nil, rootTreeID, author, "Create account root "+accountRoot, now, changedJSON, "{}"); err != nil {
		return err
	}
	refSQL := d.UpsertDoNothingSQL(
		"refs",
		[]string{"name", "commit_id", "version", "updated_at", "updated_by"},
		[]string{"name"},
		1,
	)
	res, err := tx.ExecContext(ctx, refSQL, targetRef, commitID, 1, now, author)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return fmt.Errorf("%w: ref %s already exists during account provisioning", ErrConflict, targetRef)
	}
	if len(changedPaths) > 0 {
		if err := insertCommitChangedPathsTx(ctx, tx, d, targetRef, commitID, changedPaths, now); err != nil {
			return err
		}
	}
	if rootEntry != nil {
		if err := upsertPathHeadTx(ctx, tx, d, targetRef, pathHeadFromTreeEntry(*rootEntry), "", ""); err != nil {
			return err
		}
		entityID, err := objectid.RandomID("ent")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, d.UpsertDoNothingSQL(
			"fs_entities",
			[]string{"account_id", "entity_id", "kind", "created_commit_id"},
			[]string{"account_id", "entity_id"},
			1,
		), accountID, entityID, "directory", commitID); err != nil {
			return err
		}
		if err := recordEntityAllocationsTx(ctx, tx, d, []entityAllocationRecord{{
			AccountID: accountID,
			CommitID:  commitID,
			Path:      accountRoot,
			Kind:      "directory",
			EntityID:  entityID,
		}}); err != nil {
			return err
		}
		entity := pathEntity{
			Path:      accountRoot,
			AccountID: accountID,
			EntityID:  entityID,
			Kind:      "directory",
		}
		if err := upsertCurrentPathEntityTx(ctx, tx, d, targetRef, entity); err != nil {
			return err
		}
		if err := insertEntityChangeTx(ctx, tx, d, targetRef, commitID, entityChange{
			Entity:     entity,
			Path:       accountRoot,
			ChangeKind: "added",
			Source:     "explicit",
			Confidence: 100,
		}, now); err != nil {
			return err
		}
	}
	if err := setMaterializedHeadTx(ctx, tx, d, targetRef, commitID); err != nil {
		return err
	}
	return nil
}

func normalizeTargetRef(targetRef string) string {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		return DefaultTargetRef
	}
	return targetRef
}
