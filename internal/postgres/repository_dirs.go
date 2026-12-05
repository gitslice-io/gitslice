package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/internal/sqldb"
	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	ensureDirsLeaseTTL  = 15 * time.Second
	ensureDirsLeaseWait = 2 * time.Second
)

// EnsureDirectories creates any missing directories along dirPaths in a single
// direct commit on the target ref (the account's default_target_ref when all
// paths belong to a single account with a configured ref, otherwise
// refs/global/main), returning the newly created directory paths in
// shallow-to-deep order. If any requested path or ancestor already exists as a
// non-directory file, it returns ErrInvalid.
func (s *RepositoryStore) EnsureDirectories(ctx context.Context, subjectID string, dirPaths []string, message string) ([]string, error) {
	targetRef := DefaultTargetRef
	if acct := singleAccountForPaths(dirPaths); acct != "" {
		var configured string
		if err := s.db.QueryRowContext(ctx, `select default_target_ref from accounts where slug = $1`, acct).Scan(&configured); err == nil {
			configured = strings.TrimSpace(configured)
			if configured != "" && storage.IsValidTargetRef(configured) {
				targetRef = configured
			}
		}
	}
	return s.EnsureDirectoriesOnRef(ctx, targetRef, subjectID, dirPaths, message)
}

func singleAccountForPaths(dirPaths []string) string {
	var shared string
	for _, p := range dirPaths {
		slug := accountSlugFromPath(p)
		if slug == "" {
			return ""
		}
		if shared == "" {
			shared = slug
		} else if shared != slug {
			return ""
		}
	}
	return shared
}

// EnsureDirectoriesOnRef creates any missing directories along dirPaths in a
// single direct commit on targetRef, returning the newly created directory
// paths in shallow-to-deep order.
func (s *RepositoryStore) EnsureDirectoriesOnRef(ctx context.Context, targetRef, subjectID string, dirPaths []string, message string) ([]string, error) {
	targetRef = normalizeTargetRef(targetRef)
	candidates := storage.DirectoryHierarchy(dirPaths)
	if len(candidates) == 0 {
		return nil, nil
	}
	if s.trees == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Create directories"
	}

	// Fast unlocked check: if every requested directory already exists (or a
	// requested path conflicts with a non-directory file), return immediately
	// without contending on the publisher lease.
	if s.leases != nil {
		var initialRootTreeID string
		err := s.db.QueryRowContext(ctx, `
			select c.root_tree_id
			from refs r
			join commits c on c.id = r.commit_id
			where r.name = $1
		`, targetRef).Scan(&initialRootTreeID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		hasMissing := false
		for _, p := range candidates {
			entry, getErr := s.trees.GetEntry(ctx, initialRootTreeID, p)
			if errors.Is(getErr, treestore.ErrNotFound) {
				hasMissing = true
				continue
			}
			if getErr != nil {
				return nil, getErr
			}
			if entry.Kind != "directory" {
				return nil, fmt.Errorf("%w: %s is not a directory", ErrInvalid, p)
			}
		}
		if !hasMissing {
			return nil, nil
		}

		leaseName := storage.PublisherLeaseName(targetRef)
		leaseOwner, randErr := objectid.RandomID("dir")
		if randErr != nil || leaseOwner == "" {
			leaseOwner = "ensure_dirs"
		} else {
			leaseOwner = storage.FormatLeaseOwner("ensure_dirs", leaseOwner)
		}
		releaseLease, acquired, leaseErr := storage.AcquireLeaseWithRetry(
			ctx,
			s.leases,
			leaseName,
			leaseOwner,
			ensureDirsLeaseTTL,
			ensureDirsLeaseWait,
		)
		if leaseErr != nil {
			if ctx.Err() != nil {
				return nil, leaseErr
			}
			slog.Debug("ensure directories publisher lease acquire failed; falling back to ref CAS", "ref", targetRef, "error", leaseErr)
		} else if acquired && releaseLease != nil {
			stopRenew := storage.KeepLeaseAlive(ctx, s.leases, leaseName, leaseOwner, ensureDirsLeaseTTL)
			defer func() {
				stopRenew()
				releaseLease()
			}()
		}
	}

	const maxEnsureDirsCASAttempts = 5
	for attempt := 0; attempt < maxEnsureDirsCASAttempts; attempt++ {
		var currentCommitID, rootTreeID string
		err := s.db.QueryRowContext(ctx, `
			select r.commit_id, c.root_tree_id
			from refs r
			join commits c on c.id = r.commit_id
			where r.name = $1
		`, targetRef).Scan(&currentCommitID, &rootTreeID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}

		missing := make([]string, 0, len(candidates))
		for _, p := range candidates {
			entry, err := s.trees.GetEntry(ctx, rootTreeID, p)
			if errors.Is(err, treestore.ErrNotFound) {
				missing = append(missing, p)
				continue
			}
			if err != nil {
				return nil, err
			}
			if entry.Kind != "directory" {
				return nil, fmt.Errorf("%w: %s is not a directory", ErrInvalid, p)
			}
		}
		if len(missing) == 0 {
			return nil, nil
		}

		treeEdits := make([]treestore.FileEdit, 0, len(missing))
		fileEdits := make([]*corev1.FileEdit, 0, len(missing))
		for _, p := range missing {
			treeEdits = append(treeEdits, treestore.FileEdit{Op: "mkdir", Path: p})
			fileEdits = append(fileEdits, &corev1.FileEdit{Op: "mkdir", Path: p})
		}

		// Build and persist the new root tree in object storage BEFORE taking
		// any row lock on refs so slow R2 writes cannot stall ref publishers.
		newRootTreeID, err := s.trees.ApplyEdits(ctx, rootTreeID, treeEdits)
		if err != nil {
			if strings.Contains(err.Error(), "is not a directory") {
				return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
			}
			return nil, err
		}

		targets := pathHeadRefreshTargetsForEdits(fileEdits)
		heads := make([]PathHead, 0, len(targets))
		for _, target := range targets {
			entry, err := s.trees.GetEntry(ctx, newRootTreeID, target.Path)
			if err != nil {
				return nil, err
			}
			heads = append(heads, pathHeadFromTreeEntry(treeEntryFromTree(*entry)))
		}

		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		d := dialectForDB(s.db)
		var lockedCommitID string
		err = tx.QueryRowContext(ctx, `
			select commit_id
			from refs
			where name = $1
			`+rowLockNoKeyUpdateDialect(d), targetRef).Scan(&lockedCommitID)
		if errors.Is(err, sql.ErrNoRows) {
			_ = tx.Rollback()
			return nil, ErrNotFound
		}
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if lockedCommitID != currentCommitID {
			_ = tx.Rollback()
			continue
		}
		checkPaths := make([]string, 0, len(heads))
		for _, head := range heads {
			checkPaths = append(checkPaths, head.Path)
		}
		hasProvisional, err := hasConflictingProvisionalPathHeadsTx(ctx, tx, targetRef, checkPaths, missing)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if hasProvisional {
			_ = tx.Rollback()
			return nil, ErrConflict
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		commitID := objectid.CommitID(objectid.CommitObject{
			ParentIDs:    []string{currentCommitID},
			RootTreeID:   newRootTreeID,
			Author:       subjectID,
			Message:      message,
			CreatedAt:    now,
			ChangedPaths: missing,
		})
		parentJSON, err := encodeJSON([]string{currentCommitID})
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		changedJSON, err := encodeJSON(missing)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		commitInsertSQL := d.UpsertDoNothingSQL(
			"commits",
			[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
			[]string{"id"},
			1,
		)
		if _, err := tx.ExecContext(ctx, commitInsertSQL, commitID, parentJSON, nullString(currentCommitID), newRootTreeID, subjectID, message, now, changedJSON, "{}"); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		res, err := tx.ExecContext(ctx, `
			update refs
			set commit_id = $1, version = version + 1, updated_at = $2, updated_by = $3
			where name = $4 and commit_id = $5
		`, commitID, now, subjectID, targetRef, currentCommitID)
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if affected == 0 {
			_ = tx.Rollback()
			continue
		}
		if err := insertCommitChangedPathsTx(ctx, tx, d, targetRef, commitID, missing, now); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if err := upsertPathHeadsTx(ctx, tx, d, targetRef, heads, "", ""); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if err := recordDirectoriesEntityUpdatesTx(ctx, tx, d, targetRef, currentCommitID, commitID, missing, fileEdits, now); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return missing, nil
	}
	return nil, ErrConflict
}

func recordDirectoriesEntityUpdatesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, baseCommitID, commitID string, createdDirs []string, fileEdits []*corev1.FileEdit, committedAt time.Time) error {
	targetRef = normalizeTargetRef(targetRef)
	var hasPendingOutbox bool
	if err := tx.QueryRowContext(ctx, `
		select exists(
			select 1
			from outbox
			where processed_at is null
			  and kind in ($1, $2)
			  and target_ref = $3
		)
	`, outboxKindCommitPublished, outboxKindGitImportBatchPublished, targetRef).Scan(&hasPendingOutbox); err != nil {
		return err
	}
	if hasPendingOutbox {
		return insertCommitPublishedOutboxTx(ctx, tx, []commitPublishedPayload{{
			TargetRef:    targetRef,
			CommitID:     commitID,
			BaseCommitID: baseCommitID,
			ChangedPaths: createdDirs,
			FileEdits:    fileEdits,
			CommittedAt:  committedAt,
		}})
	}
	for _, dirPath := range createdDirs {
		accountID, err := accountIDForPathTx(ctx, tx, dirPath)
		if err != nil {
			return err
		}
		var entityID string
		err = tx.QueryRowContext(ctx, `
			select entity_id
			from current_path_entities
			where target_ref = $1 and path = $2
		`, targetRef, dirPath).Scan(&entityID)
		if errors.Is(err, sql.ErrNoRows) {
			entityID, err = objectid.RandomID("ent")
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, dialectOrDefault(d).UpsertDoNothingSQL(
				"fs_entities",
				[]string{"account_id", "entity_id", "kind", "created_commit_id"},
				[]string{"account_id", "entity_id"},
				1,
			), accountID, entityID, "directory", commitID); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		entity := pathEntity{
			Path:      dirPath,
			AccountID: accountID,
			EntityID:  entityID,
			Kind:      "directory",
		}
		if err := upsertCurrentPathEntityTx(ctx, tx, d, targetRef, entity); err != nil {
			return err
		}
		if err := insertEntityChangeTx(ctx, tx, d, targetRef, commitID, entityChange{
			Entity:     entity,
			Path:       dirPath,
			ChangeKind: "added",
			Source:     "explicit",
			Confidence: 100,
		}, committedAt); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `
		update ref_materialized_heads
		set commit_id = $2, updated_at = now()
		where target_ref = $1 and commit_id = $3
	`, targetRef, commitID, baseCommitID)
	return err
}
