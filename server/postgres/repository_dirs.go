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
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/vfs"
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
	acct := singleAccountForPaths(dirPaths)
	for attempt := 0; attempt < 2; attempt++ {
		targetRef := DefaultTargetRef
		if acct != "" {
			var configured string
			if err := s.db.QueryRowContext(ctx, `select default_target_ref from accounts where slug = $1`, acct).Scan(&configured); err == nil {
				configured = strings.TrimSpace(configured)
				if configured != "" && storage.IsValidTargetRef(configured) {
					targetRef = configured
				}
			}
		}
		created, err := s.EnsureDirectoriesOnRef(ctx, targetRef, subjectID, dirPaths, message)
		if errors.Is(err, storage.ErrAccountRefChanged) && acct != "" && attempt == 0 {
			continue
		}
		return created, err
	}
	return nil, storage.ErrAccountRefChanged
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
	if err := s.globalFreeze.check("ensure_directories_on_ref", targetRef, accountForRefAndPaths(targetRef, candidates), ""); err != nil {
		return nil, err
	}
	if s.vfs == nil {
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
		initialSnap := s.vfs.AtTree(initialRootTreeID)
		hasMissing := false
		for _, p := range candidates {
			entry, getErr := initialSnap.Stat(ctx, p)
			if errors.Is(getErr, vfs.ErrNotFound) {
				hasMissing = true
				continue
			}
			if getErr != nil {
				return nil, mapVFSError(getErr, p)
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

	if _, err := s.vfs.GetRef(ctx, targetRef); err != nil {
		return nil, mapVFSError(err, "")
	}

	vfsEdits := make([]vfs.Edit, 0, len(candidates))
	for _, p := range candidates {
		vfsEdits = append(vfsEdits, vfs.Edit{Path: p, Mkdir: true})
	}

	var (
		createdDirs []string
		commitHeads []PathHead
		commitEdits []*corev1.FileEdit
		baseCommit  string
	)
	commitCtx := withAccountRefGuard(ctx, accountForRefAndPaths(targetRef, candidates), targetRef)
	_, err := s.vfs.Commit(commitCtx, vfs.CommitRequest{
		Ref:     targetRef,
		Author:  subjectID,
		Message: message,
		Edits:   vfsEdits,
		BeforeCommitTx: func(txCtx context.Context, tx vfs.MetaTx, headCommitID, newRootTreeID string, changes []vfs.FileChange) error {
			sqlTx := tx.(*sqlVFSMetaTx)
			created := make([]string, 0, len(changes))
			fileEdits := make([]*corev1.FileEdit, 0, len(changes))
			for _, ch := range changes {
				created = append(created, ch.Path)
				fileEdits = append(fileEdits, &corev1.FileEdit{Op: "mkdir", Path: ch.Path})
			}
			targets := pathHeadRefreshTargetsForEdits(fileEdits)
			heads := make([]PathHead, 0, len(targets))
			checkPaths := make([]string, 0, len(targets))
			newSnap := s.vfs.AtTree(newRootTreeID)
			for _, target := range targets {
				entry, getErr := newSnap.Stat(txCtx, target.Path)
				if getErr != nil {
					return mapVFSError(getErr, target.Path)
				}
				heads = append(heads, pathHeadFromTreeEntry(treeEntryFromTree(*entry)))
				checkPaths = append(checkPaths, target.Path)
			}
			hasProvisional, checkErr := hasConflictingProvisionalPathHeadsTx(txCtx, sqlTx.SQLTx(), targetRef, checkPaths, created)
			if checkErr != nil {
				return checkErr
			}
			if hasProvisional {
				return ErrConflict
			}
			createdDirs = created
			commitHeads = heads
			commitEdits = fileEdits
			baseCommit = headCommitID
			return nil
		},
		OnCommitTx: func(txCtx context.Context, tx vfs.MetaTx, commit vfs.Commit, _ []vfs.FileChange) error {
			sqlTx := tx.(*sqlVFSMetaTx)
			if err := insertCommitChangedPathsTx(txCtx, sqlTx.SQLTx(), sqlTx.Dialect(), targetRef, commit.ID, createdDirs, commit.CreatedAt); err != nil {
				return err
			}
			if err := upsertPathHeadsTx(txCtx, sqlTx.SQLTx(), sqlTx.Dialect(), targetRef, commitHeads, "", ""); err != nil {
				return err
			}
			return recordDirectoriesEntityUpdatesTx(txCtx, sqlTx.SQLTx(), sqlTx.Dialect(), targetRef, baseCommit, commit.ID, createdDirs, commitEdits, commit.CreatedAt)
		},
	})
	if errors.Is(err, vfs.ErrEmptyCommit) {
		return nil, nil
	}
	if err != nil {
		return nil, mapVFSError(err, "")
	}
	return createdDirs, nil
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
			if err := recordEntityAllocationsTx(ctx, tx, d, []entityAllocationRecord{{
				AccountID: accountID,
				CommitID:  commitID,
				Path:      dirPath,
				Kind:      "directory",
				EntityID:  entityID,
			}}); err != nil {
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

// CommitEditsOnRef applies validated direct file edits (upsert, delete, mkdir)
// onto targetRef in a single atomic commit. Blobs referenced by upsert edits
// must already exist in object storage.
func (s *RepositoryStore) CommitEditsOnRef(ctx context.Context, targetRef, subjectID string, edits []storage.DirectFileEdit, message string) (string, error) {
	targetRef = normalizeTargetRef(targetRef)
	if len(edits) == 0 {
		return "", nil
	}
	editPaths := make([]string, 0, len(edits))
	for _, edit := range edits {
		if p := strings.TrimSpace(edit.Path); p != "" {
			editPaths = append(editPaths, p)
		}
	}
	if err := s.globalFreeze.check("commit_edits_on_ref", targetRef, accountForRefAndPaths(targetRef, editPaths), ""); err != nil {
		return "", err
	}
	if s.vfs == nil {
		return "", fmt.Errorf("tree store is not configured")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Update files"
	}

	if s.leases != nil {
		leaseName := storage.PublisherLeaseName(targetRef)
		leaseOwner, randErr := objectid.RandomID("edit")
		if randErr != nil || leaseOwner == "" {
			leaseOwner = "commit_edits"
		} else {
			leaseOwner = storage.FormatLeaseOwner("commit_edits", leaseOwner)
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
				return "", leaseErr
			}
			slog.Debug("commit edits publisher lease acquire failed; falling back to ref CAS", "ref", targetRef, "error", leaseErr)
		} else if acquired && releaseLease != nil {
			stopRenew := storage.KeepLeaseAlive(ctx, s.leases, leaseName, leaseOwner, ensureDirsLeaseTTL)
			defer func() {
				stopRenew()
				releaseLease()
			}()
		}
	}

	headRef, err := s.vfs.GetRef(ctx, targetRef)
	if err != nil {
		return "", mapVFSError(err, "")
	}

	vfsEdits := make([]vfs.Edit, 0, len(edits))
	fileEditsByPath := make(map[string]*corev1.FileEdit, len(edits))
	for _, edit := range edits {
		p := strings.TrimSpace(edit.Path)
		if p == "" {
			continue
		}
		switch edit.Op {
		case "mkdir":
			vfsEdits = append(vfsEdits, vfs.Edit{Path: p, Mkdir: true})
			fileEditsByPath[p] = &corev1.FileEdit{Op: "mkdir", Path: p}
		case "upsert":
			mode := edit.Mode
			if mode == 0 {
				mode = 0o100644
			}
			vfsEdits = append(vfsEdits, vfs.Edit{
				Path:        p,
				BlobID:      edit.BlobID,
				ContentHash: edit.ContentHash,
				Size:        edit.Size,
				Mode:        mode,
			})
			fileEditsByPath[p] = &corev1.FileEdit{
				Op:          "upsert",
				Path:        p,
				BlobId:      edit.BlobID,
				ContentHash: edit.ContentHash,
				Mode:        mode,
			}
		case "delete":
			vfsEdits = append(vfsEdits, vfs.Edit{Path: p, Delete: true})
			fileEditsByPath[p] = &corev1.FileEdit{Op: "delete", Path: p}
		}
	}
	if len(vfsEdits) == 0 {
		return headRef.CommitID, nil
	}

	var (
		baseCommit  string
		commitHeads []PathHead
		commitEdits []*corev1.FileEdit
	)
	commitCtx := withAccountRefGuard(ctx, accountForRefAndPaths(targetRef, editPaths), targetRef)
	res, err := s.vfs.Commit(commitCtx, vfs.CommitRequest{
		Ref:     targetRef,
		Author:  subjectID,
		Message: message,
		Edits:   vfsEdits,
		BeforeCommitTx: func(txCtx context.Context, _ vfs.MetaTx, headCommitID, newRootTreeID string, changes []vfs.FileChange) error {
			fileEdits := make([]*corev1.FileEdit, 0, len(changes))
			for _, ch := range changes {
				if fe, ok := fileEditsByPath[ch.Path]; ok {
					fileEdits = append(fileEdits, fe)
				}
			}
			targets := pathHeadRefreshTargetsForEdits(fileEdits)
			refreshPaths := make([]string, 0, len(targets)+len(fileEdits))
			seenRefresh := make(map[string]struct{}, len(targets)+len(fileEdits))
			for _, target := range targets {
				if _, dup := seenRefresh[target.Path]; dup {
					continue
				}
				seenRefresh[target.Path] = struct{}{}
				refreshPaths = append(refreshPaths, target.Path)
			}
			for _, fe := range fileEdits {
				if fe == nil || fe.Op != "upsert" || fe.Path == "" {
					continue
				}
				if _, dup := seenRefresh[fe.Path]; dup {
					continue
				}
				seenRefresh[fe.Path] = struct{}{}
				refreshPaths = append(refreshPaths, fe.Path)
			}
			heads := make([]PathHead, 0, len(refreshPaths))
			newSnap := s.vfs.AtTree(newRootTreeID)
			for _, targetPath := range refreshPaths {
				entry, getErr := newSnap.Stat(txCtx, targetPath)
				if errors.Is(getErr, vfs.ErrNotFound) {
					heads = append(heads, PathHead{
						Path:             targetPath,
						EntryFingerprint: MissingEntryFingerprint(),
					})
					continue
				}
				if getErr != nil {
					return mapVFSError(getErr, targetPath)
				}
				heads = append(heads, pathHeadFromTreeEntry(treeEntryFromTree(*entry)))
			}
			baseCommit = headCommitID
			commitHeads = heads
			commitEdits = fileEdits
			return nil
		},
		OnCommitTx: func(txCtx context.Context, tx vfs.MetaTx, commit vfs.Commit, _ []vfs.FileChange) error {
			sqlTx := tx.(*sqlVFSMetaTx)
			if err := insertCommitChangedPathsTx(txCtx, sqlTx.SQLTx(), sqlTx.Dialect(), targetRef, commit.ID, commit.ChangedPaths, commit.CreatedAt); err != nil {
				return err
			}
			if len(commitHeads) > 0 {
				if err := upsertPathHeadsTx(txCtx, sqlTx.SQLTx(), sqlTx.Dialect(), targetRef, commitHeads, "", ""); err != nil {
					return err
				}
			}
			return insertCommitPublishedOutboxTx(txCtx, sqlTx.SQLTx(), []commitPublishedPayload{{
				TargetRef:    targetRef,
				CommitID:     commit.ID,
				BaseCommitID: baseCommit,
				ChangedPaths: commit.ChangedPaths,
				FileEdits:    commitEdits,
				CommittedAt:  commit.CreatedAt,
			}})
		},
	})
	if errors.Is(err, vfs.ErrEmptyCommit) {
		if latest, refErr := s.vfs.GetRef(ctx, targetRef); refErr == nil {
			return latest.CommitID, nil
		}
		return headRef.CommitID, nil
	}
	if err != nil {
		return "", mapVFSError(err, "")
	}
	return res.Commit.ID, nil
}
