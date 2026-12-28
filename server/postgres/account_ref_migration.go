package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

type (
	MigrateAccountRefOptions   = storage.MigrateAccountRefOptions
	AccountRefMigrationResult  = storage.AccountRefMigrationResult
	AccountGitImportDiagnostic = storage.AccountGitImportDiagnostic
	LegacyAccountSummary       = storage.LegacyAccountSummary
)

// CurrentDatabaseName returns the connected SQL database name so staging and
// production migration commands can fail closed before writing.
func (d *DB) CurrentDatabaseName(ctx context.Context) (string, error) {
	var name sql.NullString
	q := `select current_database()`
	if isMySQLDB(d.db) {
		q = `select database()`
	}
	if err := d.db.QueryRowContext(ctx, q).Scan(&name); err != nil {
		return "", err
	}
	return strings.TrimSpace(name.String), nil
}

// RecordAccountRefMigrationVerification records the post-cutover verification
// status independently of the cutover transaction so retries cannot mask
// verification failures.
func (d *DB) RecordAccountRefMigrationVerification(ctx context.Context, migrationID string, verified bool, errMsg string) error {
	migrationID = strings.TrimSpace(migrationID)
	if migrationID == "" {
		return fmt.Errorf("%w: migration_id is required", ErrInvalid)
	}
	status := "failed"
	var verifiedAt any
	now := time.Now().UTC().Truncate(time.Microsecond)
	if verified {
		status = "verified"
		errMsg = ""
		verifiedAt = now
	}
	_, err := d.db.ExecContext(ctx, `
		update account_ref_migrations
		set verification_status = $2,
		    verification_error = $3,
		    verified_at = $4,
		    updated_at = $5
		where id = $1
	`, migrationID, status, strings.TrimSpace(errMsg), verifiedAt, now)
	return err
}

// ListLegacyAccounts returns every account whose default_target_ref is still
// refs/global/main, enriched with open operational records and 14-day activity.
func (d *DB) ListLegacyAccounts(ctx context.Context) ([]LegacyAccountSummary, error) {
	rows, err := d.db.QueryContext(ctx, `
		select id, slug, default_target_ref
		from accounts
		where default_target_ref = $1
		order by slug asc
	`, DefaultTargetRef)
	if err != nil {
		return nil, err
	}
	var out []LegacyAccountSummary
	for rows.Next() {
		var item LegacyAccountSummary
		if err := rows.Scan(&item.AccountID, &item.Slug, &item.DefaultTargetRef); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	cutoff := time.Now().UTC().Add(-14 * 24 * time.Hour)
	for i := range out {
		item := &out[i]
		root := "/" + item.Slug
		prefix := likePrefixPattern(root)
		if err := d.db.QueryRowContext(ctx, `
			select count(*)
			from changesets
			where authoring_account = $1 and target_ref = $2 and status = 'draft'
		`, item.Slug, DefaultTargetRef).Scan(&item.OpenDraftCount); err != nil {
			return nil, err
		}
		if err := d.db.QueryRowContext(ctx, `
			select count(*)
			from changeset_stacks
			where authoring_account = $1 and target_ref = $2 and status <> 'closed'
		`, item.Slug, DefaultTargetRef).Scan(&item.OpenStackCount); err != nil {
			return nil, err
		}
		if err := d.db.QueryRowContext(ctx, `
			select count(*)
			from git_imports
			where authoring_account = $1 and target_ref = $2 and status = 'running'
		`, item.Slug, DefaultTargetRef).Scan(&item.RunningGitImportCount); err != nil {
			return nil, err
		}
		if err := d.db.QueryRowContext(ctx, `
			select count(*)
			from slice_git_mirrors m
			join slices s on s.id = m.slice_id and s.deleted_at is null
			where s.account_id = $1
		`, item.AccountID).Scan(&item.MirrorCount); err != nil {
			return nil, err
		}
		if err := d.db.QueryRowContext(ctx, `
			select count(distinct commit_id)
			from commit_changed_paths
			where target_ref = $1
			  and committed_at >= $2
			  and (path = $3 or path like $4 escape '\')
		`, DefaultTargetRef, cutoff, root, prefix).Scan(&item.RecentCommitCount14d); err != nil {
			return nil, err
		}
		if err := d.db.QueryRowContext(ctx, `
			select count(*)
			from changesets
			where authoring_account = $1 and updated_at >= $2
		`, item.Slug, cutoff).Scan(&item.RecentChangesetCount14d); err != nil {
			return nil, err
		}
		if err := d.db.QueryRowContext(ctx, `
			select count(*)
			from automation_runs
			where account_id = $1 and created_at >= $2
		`, item.AccountID, cutoff).Scan(&item.RecentAutomationRunCount14d); err != nil {
			return nil, err
		}
		switch {
		case item.Slug == "gitslice":
			item.Tier = "gitslice_org"
		case item.MirrorCount > 0:
			item.Tier = "mirrored"
		case item.OpenDraftCount > 0 || item.OpenStackCount > 0 || item.RunningGitImportCount > 0 ||
			item.RecentCommitCount14d > 0 || item.RecentChangesetCount14d > 0 || item.RecentAutomationRunCount14d > 0:
			item.Tier = "active"
		default:
			item.Tier = "inactive"
		}
	}
	return out, nil
}

// AuditProjectorCheckpoints checks whether every account's authoritative target
// ref has synchronized, error-free checkpoints for every required projector.
func (d *DB) AuditProjectorCheckpoints(ctx context.Context, requiredProjectors []string) (*storage.ProjectorCheckpointAudit, error) {
	audit := &storage.ProjectorCheckpointAudit{
		RequiredProjectors: append([]string(nil), requiredProjectors...),
	}
	if len(requiredProjectors) == 0 {
		return audit, nil
	}

	type acctRef struct {
		slug      string
		targetRef string
		refHead   string
	}
	rows, err := d.db.QueryContext(ctx, `
		select a.slug, a.default_target_ref, coalesce(r.commit_id, '')
		from accounts a
		left join refs r on r.name = a.default_target_ref
		order by a.slug asc
	`)
	if err != nil {
		return nil, err
	}
	var accounts []acctRef
	for rows.Next() {
		var ar acctRef
		if err := rows.Scan(&ar.slug, &ar.targetRef, &ar.refHead); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ar.targetRef = normalizeTargetRef(ar.targetRef)
		accounts = append(accounts, ar)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	type cpKey struct {
		projector string
		ref       string
	}
	type cpVal struct {
		lastCommit string
		lastError  string
	}
	cpMap := map[cpKey]cpVal{}
	cpRows, err := d.db.QueryContext(ctx, `
		select projector_name, ref, coalesce(last_commit_id, ''), coalesce(last_error, '')
		from projector_checkpoints
	`)
	if err != nil {
		return nil, err
	}
	for cpRows.Next() {
		var name, ref, lastCommit, lastErr string
		if err := cpRows.Scan(&name, &ref, &lastCommit, &lastErr); err != nil {
			_ = cpRows.Close()
			return nil, err
		}
		cpMap[cpKey{projector: name, ref: normalizeTargetRef(ref)}] = cpVal{
			lastCommit: strings.TrimSpace(lastCommit),
			lastError:  strings.TrimSpace(lastErr),
		}
	}
	if err := cpRows.Err(); err != nil {
		_ = cpRows.Close()
		return nil, err
	}
	if err := cpRows.Close(); err != nil {
		return nil, err
	}

	audit.TotalAccounts = len(accounts)
	for _, ar := range accounts {
		allSynced := true
		for _, projName := range requiredProjectors {
			cp, ok := cpMap[cpKey{projector: projName, ref: ar.targetRef}]
			switch {
			case !ok:
				allSynced = false
				audit.OutOfSync = append(audit.OutOfSync, storage.ProjectorCheckpointDrift{
					Account:       ar.slug,
					TargetRef:     ar.targetRef,
					RefHead:       ar.refHead,
					ProjectorName: projName,
					Status:        "missing",
				})
			case cp.lastError != "":
				allSynced = false
				audit.OutOfSync = append(audit.OutOfSync, storage.ProjectorCheckpointDrift{
					Account:          ar.slug,
					TargetRef:        ar.targetRef,
					RefHead:          ar.refHead,
					ProjectorName:    projName,
					CheckpointCommit: cp.lastCommit,
					LastError:        cp.lastError,
					Status:           "error",
				})
			case ar.refHead != "" && cp.lastCommit != ar.refHead:
				allSynced = false
				audit.OutOfSync = append(audit.OutOfSync, storage.ProjectorCheckpointDrift{
					Account:          ar.slug,
					TargetRef:        ar.targetRef,
					RefHead:          ar.refHead,
					ProjectorName:    projName,
					CheckpointCommit: cp.lastCommit,
					Status:           "lagging",
				})
			}
		}
		if allSynced {
			audit.SyncedAccounts++
		}
	}
	return audit, nil
}

// MigrateAccountRef atomically migrates a legacy account from refs/global/main
// to refs/accounts/<slug>/main with parent-linked history continuity, bulk-copied
// account-scoped derived indexes, an immutable pre-fork entity baseline,
// atomic retargeting of open drafts/stacks/resumable Git imports, and a durable
// migration journal entry.
func (d *DB) MigrateAccountRef(ctx context.Context, account string, opts MigrateAccountRefOptions) (*AccountRefMigrationResult, error) {
	return d.repository.MigrateAccountRef(ctx, account, opts)
}

// RollbackAccountRef strictly verifies that zero post-cutover mutations have
// occurred since migration (via account_ref_mutations watermark, ref head
// equality, live dependency checks, and unchanged global subtree hash) and
// atomically reverts the account back to refs/global/main, invalidating the
// forked ref.
func (d *DB) RollbackAccountRef(ctx context.Context, account string, dryRun bool) (*AccountRefMigrationResult, error) {
	return d.repository.RollbackAccountRef(ctx, account, dryRun)
}

// RebuildAccountDerivedIndexes runs a strict, migration-boundary-aware derived
// index rebuild for targetRef (used by -verify-rebuild during staging rehearsals).
func (d *DB) RebuildAccountDerivedIndexes(ctx context.Context, targetRef string) error {
	return d.changesets.RebuildDerivedIndexes(ctx, targetRef)
}

// FailStaleRunningGitImports audits (dryRun=true) or marks as 'failed'
// (dryRun=false) stale 'running' git_imports rows on refs/global/main for an
// account whose updated_at is older than minAge (fail-closed minimum: 1 hour).
// It preserves all git_imports and git_import_commits history and acquires
// locks in canonical accounts -> git_imports order.
func (d *DB) FailStaleRunningGitImports(ctx context.Context, account string, minAge time.Duration, dryRun bool) ([]AccountGitImportDiagnostic, error) {
	return d.repository.FailStaleRunningGitImports(ctx, account, minAge, dryRun)
}

func (s *RepositoryStore) MigrateAccountRef(ctx context.Context, account string, opts MigrateAccountRefOptions) (*AccountRefMigrationResult, error) {
	slug, err := storage.NormalizeSlug(account, "account")
	if err != nil {
		return nil, err
	}
	targetRef := storage.AccountMainRef(slug)
	accountRoot := "/" + slug
	prefix := likePrefixPattern(accountRoot)
	dialect := dialectForDB(s.db)

	const maxCASAttempts = 5
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		var (
			accountID     string
			configuredRef string
		)
		err := s.db.QueryRowContext(ctx, `select id, default_target_ref from accounts where slug = $1`, slug).Scan(&accountID, &configuredRef)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		configuredRef = normalizeTargetRef(configuredRef)

		// Idempotent check: if already pointing to targetRef and targetRef exists,
		// return the latest journal summary without mutating anything.
		if configuredRef == targetRef {
			var existingHead string
			err := s.db.QueryRowContext(ctx, `select commit_id from refs where name = $1`, targetRef).Scan(&existingHead)
			if err == nil && existingHead != "" {
				res := &AccountRefMigrationResult{
					AccountID:    accountID,
					AccountSlug:  slug,
					SourceRef:    DefaultTargetRef,
					TargetRef:    targetRef,
					State:        "already_migrated",
					ForkCommitID: existingHead,
				}
				j, jErr := s.loadLatestMigrationJournal(ctx, s.db, slug)
				if jErr != nil {
					return nil, fmt.Errorf("load migration journal for %s: %w", slug, jErr)
				}
				if j != nil {
					res.MigrationID = j.MigrationID
					res.SourceHeadCommitID = j.SourceHeadCommitID
					res.SourceAccountTreeID = j.SourceAccountTreeID
					res.ForkCommitID = j.ForkCommitID
					res.BaselineMutationID = j.BaselineMutationID
					res.RetargetedChangesetIDs = j.RetargetedChangesetIDs
					res.RetargetedStackIDs = j.RetargetedStackIDs
					res.RetargetedGitImportIDs = j.RetargetedGitImportIDs
					res.PreMigrationGitHeads = j.PreMigrationGitHeads
					res.VerificationStatus = j.VerificationStatus
					res.VerificationError = j.VerificationError
				}
				return res, nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
		}

		// Read refs/global/main outside any DB transaction and build the isolated
		// 1-entry root tree "/" -> "<slug>" so slow object-store I/O never holds locks.
		var observedGlobalCommitID, globalRootTreeID string
		err = s.db.QueryRowContext(ctx, `
			select r.commit_id, c.root_tree_id
			from refs r
			join commits c on c.id = r.commit_id
			where r.name = $1
		`, DefaultTargetRef).Scan(&observedGlobalCommitID, &globalRootTreeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}

		if opts.DryRun {
			blockers, err := s.checkMigrationPreflight(ctx, s.db, slug, observedGlobalCommitID, true)
			if err != nil {
				return nil, err
			}
			draftIDs, err := querySlice(ctx, s.db, scanString, `
				select id from changesets
				where authoring_account = $1 and target_ref = $2 and status = 'draft'
				order by id asc
			`, slug, DefaultTargetRef)
			if err != nil {
				return nil, err
			}
			stackIDs, err := querySlice(ctx, s.db, scanString, `
				select id from changeset_stacks
				where authoring_account = $1 and target_ref = $2
				  and (status <> 'closed' or exists (
					select 1 from changesets c where c.stack_id = changeset_stacks.id and c.status = 'draft'
				  ))
				order by id asc
			`, slug, DefaultTargetRef)
			if err != nil {
				return nil, err
			}
			importIDs, err := querySlice(ctx, s.db, scanString, `
				select id from git_imports
				where authoring_account = $1 and target_ref = $2 and status <> 'running'
				order by id asc
			`, slug, DefaultTargetRef)
			if err != nil {
				return nil, err
			}
			gitImportDiags, err := listAccountGlobalGitImports(ctx, s.db, slug)
			if err != nil {
				return nil, err
			}
			var baselineMutID int64
			if err := s.db.QueryRowContext(ctx, `select coalesce(max(id), 0) from account_ref_mutations where account_slug = $1`, slug).Scan(&baselineMutID); err != nil {
				return nil, err
			}
			return &AccountRefMigrationResult{
				AccountID:              accountID,
				AccountSlug:            slug,
				SourceRef:              DefaultTargetRef,
				TargetRef:              targetRef,
				State:                  "dry_run",
				SourceHeadCommitID:     observedGlobalCommitID,
				BaselineMutationID:     baselineMutID,
				RetargetedChangesetIDs: draftIDs,
				RetargetedStackIDs:     stackIDs,
				RetargetedGitImportIDs: importIDs,
				GitImports:             gitImportDiags,
				PreMigrationGitHeads:   opts.PreMigrationGitHeads,
				PreflightBlockers:      blockers,
			}, nil
		}

		accountRootTreeID, hasAccountDir, accountRootEntry, err := buildAccountRootTree(ctx, s.trees, globalRootTreeID, slug)
		if err != nil {
			return nil, err
		}

		migrationID, err := objectid.RandomID("armig")
		if err != nil {
			return nil, err
		}

		var (
			result   *AccountRefMigrationResult
			retryCAS bool
		)
		txErr := execInTx(ctx, s.db, func(tx *sql.Tx) error {
			if !isMySQLDialect(dialect) {
				if _, err := tx.ExecContext(ctx, `set local lock_timeout = '15s'`); err != nil {
					return err
				}
			}
			// Canonical lock order: accounts FOR UPDATE -> refs(global) FOR SHARE -> stacks -> changesets -> git_imports.
			var txAccountID, txConfiguredRef string
			if err := tx.QueryRowContext(ctx, `
				select id, default_target_ref
				from accounts
				where slug = $1
				for update
			`, slug).Scan(&txAccountID, &txConfiguredRef); errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}
			txConfiguredRef = normalizeTargetRef(txConfiguredRef)
			if txConfiguredRef == targetRef {
				var existingHead string
				if err := tx.QueryRowContext(ctx, `select commit_id from refs where name = $1`, targetRef).Scan(&existingHead); err == nil && existingHead != "" {
					j, jErr := s.loadLatestMigrationJournal(ctx, tx, slug)
					if jErr != nil {
						return fmt.Errorf("load migration journal for %s: %w", slug, jErr)
					}
					res := &AccountRefMigrationResult{
						AccountID:    txAccountID,
						AccountSlug:  slug,
						SourceRef:    DefaultTargetRef,
						TargetRef:    targetRef,
						State:        "already_migrated",
						ForkCommitID: existingHead,
					}
					if j != nil {
						res.MigrationID = j.MigrationID
						res.SourceHeadCommitID = j.SourceHeadCommitID
						res.SourceAccountTreeID = j.SourceAccountTreeID
						res.ForkCommitID = j.ForkCommitID
						res.BaselineMutationID = j.BaselineMutationID
						res.RetargetedChangesetIDs = j.RetargetedChangesetIDs
						res.RetargetedStackIDs = j.RetargetedStackIDs
						res.RetargetedGitImportIDs = j.RetargetedGitImportIDs
						res.PreMigrationGitHeads = j.PreMigrationGitHeads
						res.VerificationStatus = j.VerificationStatus
						res.VerificationError = j.VerificationError
					}
					result = res
					return nil
				} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}

			// Lock refs/global/main with rowLockShareFor(s.db) to block concurrent
			// global ref advances during cutover while keeping canonical lock order.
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

			// Check for an existing ref row on targetRef (should not exist unless
			// leftover from an aborted manual operation).
			var leftoverHead string
			if err := tx.QueryRowContext(ctx, `select commit_id from refs where name = $1 for update`, targetRef).Scan(&leftoverHead); err == nil && leftoverHead != "" {
				return fmt.Errorf("%w: target ref %s already exists at %s while account %s still targets %s", ErrConflict, targetRef, leftoverHead, slug, txConfiguredRef)
			} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			// Re-verify all preflight gates inside the locked transaction.
			blockers, err := s.checkMigrationPreflight(ctx, tx, slug, currentGlobalCommitID, hasAccountDir)
			if err != nil {
				return err
			}
			if len(blockers) > 0 {
				return fmt.Errorf("%w: migration preflight blocked for %s: %s", ErrConflict, slug, strings.Join(blockers, "; "))
			}

			// Capture the current append-only mutation watermark BEFORE updating
			// default_target_ref. Any post-cutover write acquires accounts FOR SHARE
			// after this tx commits and therefore inserts id > baselineMutationID.
			var baselineMutationID int64
			if err := tx.QueryRowContext(ctx, `
				select coalesce(max(id), 0)
				from account_ref_mutations
				where account_slug = $1
			`, slug).Scan(&baselineMutationID); err != nil {
				return err
			}

			// Create the parent-linked fork commit C_fork (Option A).
			now := time.Now().UTC().Truncate(time.Microsecond)
			var parentIDs []string
			var firstParent any
			if currentGlobalCommitID != "" {
				parentIDs = []string{currentGlobalCommitID}
				firstParent = currentGlobalCommitID
			} else {
				parentIDs = []string{}
			}
			changedPaths := []string{}
			if hasAccountDir {
				changedPaths = []string{accountRoot}
			}
			forkCommitID := objectid.CommitID(objectid.CommitObject{
				ParentIDs:    parentIDs,
				RootTreeID:   accountRootTreeID,
				Author:       "system",
				Message:      "Migrate account ref " + targetRef,
				CreatedAt:    now,
				ChangedPaths: changedPaths,
			})
			parentJSON, err := encodeJSON(parentIDs)
			if err != nil {
				return err
			}
			changedJSON, err := encodeJSON(changedPaths)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, dialect.UpsertDoNothingSQL(
				"commits",
				[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
				[]string{"id"},
				1,
			), forkCommitID, parentJSON, firstParent, accountRootTreeID, "system", "Migrate account ref "+targetRef, now, changedJSON, "{}"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, dialect.UpsertDoNothingSQL(
				"refs",
				[]string{"name", "commit_id", "version", "updated_at", "updated_by"},
				[]string{"name"},
				1,
			), targetRef, forkCommitID, 1, now, "system"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				update accounts
				set default_target_ref = $1, updated_at = $2
				where id = $3
			`, targetRef, now, txAccountID); err != nil {
				return err
			}

			// Bulk-copy account-scoped operational and derived tables.
			copiedPathHeads, err := copyAccountPathHeadsTx(ctx, tx, dialect, DefaultTargetRef, targetRef, accountRoot, prefix)
			if err != nil {
				return err
			}
			if hasAccountDir && accountRootEntry != nil {
				if err := upsertPathHeadTx(ctx, tx, dialect, targetRef, pathHeadFromTreeEntry(*accountRootEntry), "", ""); err != nil {
					return err
				}
			}

			copiedCurrentEntities, err := copyAccountCurrentPathEntitiesTx(ctx, tx, dialect, DefaultTargetRef, targetRef, txAccountID, accountRoot, prefix)
			if err != nil {
				return err
			}
			if hasAccountDir && copiedCurrentEntities == 0 {
				if err := backfillCurrentEntitiesFromTreeWithAllocsTx(ctx, tx, s.trees, dialect, targetRef, forkCommitID, accountRootTreeID, now, slug, nil, nil); err != nil {
					return err
				}
			}

			copiedChangedPaths, err := copyAccountCommitChangedPathsTx(ctx, tx, dialect, DefaultTargetRef, targetRef, accountRoot, prefix)
			if err != nil {
				return err
			}
			if hasAccountDir {
				if err := insertCommitChangedPathsTx(ctx, tx, dialect, targetRef, forkCommitID, changedPaths, now); err != nil {
					return err
				}
			}

			copiedEntityChanges, err := copyAccountCommitEntityChangesTx(ctx, tx, dialect, DefaultTargetRef, targetRef, txAccountID, accountRoot, prefix)
			if err != nil {
				return err
			}

			// Snapshot the complete immutable pre-fork entity baseline (fs_entities
			// including copy lineage, current_path_entities, commit_entity_changes).
			if err := captureAccountEntityBaselineTx(ctx, tx, dialect, txAccountID, slug, DefaultTargetRef, targetRef, currentGlobalCommitID, forkCommitID); err != nil {
				return err
			}

			// Atomically retarget open/draft-bearing stacks, open draft changesets,
			// and completed/resumable Git imports (canonical lock order: stacks -> changesets -> git_imports).
			retargetedStackIDs, err := retargetAccountStacksTx(ctx, tx, slug, DefaultTargetRef, targetRef)
			if err != nil {
				return err
			}
			retargetedChangesetIDs, err := retargetAccountDraftsTx(ctx, tx, slug, DefaultTargetRef, targetRef)
			if err != nil {
				return err
			}
			retargetedImportIDs, err := retargetAccountGitImportsTx(ctx, tx, slug, DefaultTargetRef, targetRef)
			if err != nil {
				return err
			}

			if err := setMaterializedHeadTx(ctx, tx, dialect, targetRef, forkCommitID); err != nil {
				return err
			}

			// Cancel any stale interrupted 'prepared' journal entries for slug.
			if _, err := tx.ExecContext(ctx, `
				update account_ref_migrations
				set state = 'canceled', updated_at = $2
				where account_slug = $1 and state = 'prepared'
			`, slug, now); err != nil {
				return err
			}

			// Record migration journal entry.
			preHeads := opts.PreMigrationGitHeads
			if preHeads == nil {
				preHeads = map[string]string{}
			}
			if retargetedChangesetIDs == nil {
				retargetedChangesetIDs = []string{}
			}
			if retargetedStackIDs == nil {
				retargetedStackIDs = []string{}
			}
			if retargetedImportIDs == nil {
				retargetedImportIDs = []string{}
			}
			csJSON, err := encodeJSON(retargetedChangesetIDs)
			if err != nil {
				return err
			}
			stkJSON, err := encodeJSON(retargetedStackIDs)
			if err != nil {
				return err
			}
			impJSON, err := encodeJSON(retargetedImportIDs)
			if err != nil {
				return err
			}
			gitHeadsJSON, err := encodeJSON(preHeads)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				insert into account_ref_migrations(
					id, account_id, account_slug, source_ref, target_ref, state,
					source_head_commit_id, source_account_tree_id, fork_commit_id, baseline_mutation_id,
					retargeted_changeset_ids, retargeted_stack_ids, retargeted_git_import_ids,
					pre_migration_git_heads, created_at, updated_at
				)
				values ($1, $2, $3, $4, $5, 'migrated', $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)
			`, migrationID, txAccountID, slug, DefaultTargetRef, targetRef,
				currentGlobalCommitID, accountRootTreeID, forkCommitID, baselineMutationID,
				csJSON, stkJSON, impJSON, gitHeadsJSON, now); err != nil {
				return err
			}

			result = &AccountRefMigrationResult{
				MigrationID:               migrationID,
				AccountID:                 txAccountID,
				AccountSlug:               slug,
				SourceRef:                 DefaultTargetRef,
				TargetRef:                 targetRef,
				State:                     "migrated",
				SourceHeadCommitID:        currentGlobalCommitID,
				SourceAccountTreeID:       accountRootTreeID,
				ForkCommitID:              forkCommitID,
				BaselineMutationID:        baselineMutationID,
				RetargetedChangesetIDs:    retargetedChangesetIDs,
				RetargetedStackIDs:        retargetedStackIDs,
				RetargetedGitImportIDs:    retargetedImportIDs,
				PreMigrationGitHeads:      preHeads,
				CopiedPathHeads:           copiedPathHeads,
				CopiedCurrentPathEntities: copiedCurrentEntities,
				CopiedCommitChangedPaths:  copiedChangedPaths,
				CopiedCommitEntityChanges: copiedEntityChanges,
			}
			return nil
		})
		if errors.Is(txErr, errRetryAccountRefFork) && retryCAS {
			continue
		}
		if txErr != nil {
			return nil, txErr
		}
		return result, nil
	}
	return nil, ErrConflict
}

func (s *RepositoryStore) RollbackAccountRef(ctx context.Context, account string, dryRun bool) (*AccountRefMigrationResult, error) {
	slug, err := storage.NormalizeSlug(account, "account")
	if err != nil {
		return nil, err
	}

	const maxCASAttempts = 5
	for attempt := 0; attempt < maxCASAttempts; attempt++ {
		// Precompute the current global /<slug> subtree outside the write lock
		// so we can verify that /<slug> on refs/global/main has not diverged
		// since migration.
		var observedGlobalCommitID, globalRootTreeID string
		err := s.db.QueryRowContext(ctx, `
			select r.commit_id, c.root_tree_id
			from refs r
			join commits c on c.id = r.commit_id
			where r.name = $1
		`, DefaultTargetRef).Scan(&observedGlobalCommitID, &globalRootTreeID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		currentGlobalAccountTreeID, _, _, err := buildAccountRootTree(ctx, s.trees, globalRootTreeID, slug)
		if err != nil {
			return nil, err
		}

		var (
			result   *AccountRefMigrationResult
			retryCAS bool
		)
		dialect := dialectForDB(s.db)
		txErr := execInTx(ctx, s.db, func(tx *sql.Tx) error {
			if !isMySQLDialect(dialect) {
				if _, err := tx.ExecContext(ctx, `set local lock_timeout = '15s'`); err != nil {
					return err
				}
			}
			var accountID, configuredRef string
			if err := tx.QueryRowContext(ctx, `
				select id, default_target_ref
				from accounts
				where slug = $1
				for update
			`, slug).Scan(&accountID, &configuredRef); errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			} else if err != nil {
				return err
			}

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

			journal, err := s.loadLatestMigrationJournal(ctx, tx, slug)
			if err != nil {
				return err
			}
			if journal == nil {
				return ErrNotFound
			}
			if journal.State == "rolled_back" || journal.State == "canceled" {
				result = journal
				return nil
			}
			if journal.State == "prepared" {
				if dryRun {
					cp := *journal
					cp.State = "dry_run"
					result = &cp
					return nil
				}
				if _, err := tx.ExecContext(ctx, `
					update account_ref_migrations
					set state = 'canceled', updated_at = now()
					where id = $1
				`, journal.MigrationID); err != nil {
					return err
				}
				journal.State = "canceled"
				result = journal
				return nil
			}
			if journal.State != "migrated" {
				return fmt.Errorf("%w: cannot roll back migration %s in state %q", ErrConflict, journal.MigrationID, journal.State)
			}

			var blockers []string

			// 0. Verify account currently targets the journaled targetRef and
			// matches the journaled account ID.
			if normalizeTargetRef(configuredRef) != journal.TargetRef {
				blockers = append(blockers, fmt.Sprintf("account %s default_target_ref is %s, expected %s", slug, normalizeTargetRef(configuredRef), journal.TargetRef))
			}
			if journal.AccountID != "" && journal.AccountID != accountID {
				blockers = append(blockers, fmt.Sprintf("account %s id %s does not match journal account_id %s", slug, accountID, journal.AccountID))
			}

			// 1. Check append-only mutation log for ANY post-cutover mutation.
			var newMutations int
			if err := tx.QueryRowContext(ctx, `
				select count(*)
				from account_ref_mutations
				where account_slug = $1 and id > $2
			`, slug, journal.BaselineMutationID).Scan(&newMutations); err != nil {
				return err
			}
			if newMutations > 0 {
				blockers = append(blockers, fmt.Sprintf("%d post-cutover mutation(s) recorded after baseline %d", newMutations, journal.BaselineMutationID))
			}

			// 2. Verify targetRef exists and its head has not advanced past fork_commit_id.
			var currentTargetHead string
			err = tx.QueryRowContext(ctx, `select commit_id from refs where name = $1 for update`, journal.TargetRef).Scan(&currentTargetHead)
			if errors.Is(err, sql.ErrNoRows) {
				blockers = append(blockers, fmt.Sprintf("target ref %s is missing", journal.TargetRef))
			} else if err != nil {
				return err
			} else if currentTargetHead == "" || currentTargetHead != journal.ForkCommitID {
				blockers = append(blockers, fmt.Sprintf("target ref %s head %s moved past fork commit %s", journal.TargetRef, currentTargetHead, journal.ForkCommitID))
			}

			// 3. Verify zero pending publishes or active land queue entries on targetRef.
			var pendingPub int
			if err := tx.QueryRowContext(ctx, `
				select count(*)
				from pending_publish
				where target_ref = $1 and status in ('pending', 'publishing')
			`, journal.TargetRef).Scan(&pendingPub); err != nil {
				return err
			}
			if pendingPub > 0 {
				blockers = append(blockers, fmt.Sprintf("%d pending_publish row(s) active on %s", pendingPub, journal.TargetRef))
			}
			var activeQueue int
			if err := tx.QueryRowContext(ctx, `
				select count(*)
				from land_queue_entries
				where target_ref = $1 and state not in ('landed', 'evicted', 'errored', 'canceled')
			`, journal.TargetRef).Scan(&activeQueue); err != nil {
				return err
			}
			if activeQueue > 0 {
				blockers = append(blockers, fmt.Sprintf("%d active land_queue_entries on %s", activeQueue, journal.TargetRef))
			}

			// 4. Verify zero non-journaled changesets, stacks, or git imports exist on targetRef.
			if n, err := countNonJournaledRowsTx(ctx, tx, "changesets", journal.TargetRef, journal.RetargetedChangesetIDs); err != nil {
				return err
			} else if n > 0 {
				blockers = append(blockers, fmt.Sprintf("%d non-journaled changeset(s) target %s", n, journal.TargetRef))
			}
			if n, err := countNonJournaledRowsTx(ctx, tx, "changeset_stacks", journal.TargetRef, journal.RetargetedStackIDs); err != nil {
				return err
			} else if n > 0 {
				blockers = append(blockers, fmt.Sprintf("%d non-journaled stack(s) target %s", n, journal.TargetRef))
			}
			if n, err := countNonJournaledRowsTx(ctx, tx, "git_imports", journal.TargetRef, journal.RetargetedGitImportIDs); err != nil {
				return err
			} else if n > 0 {
				blockers = append(blockers, fmt.Sprintf("%d non-journaled git_import(s) target %s", n, journal.TargetRef))
			}

			// 5. Verify global /<slug> subtree has not changed since migration.
			if journal.SourceAccountTreeID != "" && currentGlobalAccountTreeID != journal.SourceAccountTreeID {
				blockers = append(blockers, fmt.Sprintf("global subtree for %s changed (%s != %s)", slug, currentGlobalAccountTreeID, journal.SourceAccountTreeID))
			}

			// 6. Enforce global ref write-freeze interlock: cannot restore
			// authority to refs/global/main while physical global is frozen.
			freezeBlocked := s.globalFreeze.isEnabled() && normalizeTargetRef(journal.SourceRef) == DefaultTargetRef
			if freezeBlocked {
				blockers = append(blockers, fmt.Sprintf("global ref %s is frozen read-only (disable GITSLICE_FREEZE_GLOBAL_REF before approved rollback)", DefaultTargetRef))
			}

			if dryRun {
				cp := *journal
				cp.State = "dry_run"
				cp.PreflightBlockers = blockers
				result = &cp
				return nil
			}
			if freezeBlocked {
				return s.globalFreeze.check("rollback_account_ref", journal.SourceRef, slug, journal.MigrationID)
			}
			if len(blockers) > 0 {
				return fmt.Errorf("%w: rollback refused for %s: %s", ErrConflict, slug, strings.Join(blockers, "; "))
			}

			now := time.Now().UTC().Truncate(time.Microsecond)
			// Revert accounts.default_target_ref -> source_ref.
			if _, err := tx.ExecContext(ctx, `
				update accounts
				set default_target_ref = $1, updated_at = $2
				where id = $3
			`, journal.SourceRef, now, accountID); err != nil {
				return err
			}

			// Revert retargeted stacks, changesets, and git_imports back to source_ref.
			if err := revertTableTargetRefTx(ctx, tx, "changeset_stacks", journal.TargetRef, journal.SourceRef, journal.RetargetedStackIDs); err != nil {
				return err
			}
			if err := revertTableTargetRefTx(ctx, tx, "changesets", journal.TargetRef, journal.SourceRef, journal.RetargetedChangesetIDs); err != nil {
				return err
			}
			if err := revertTableTargetRefTx(ctx, tx, "git_imports", journal.TargetRef, journal.SourceRef, journal.RetargetedGitImportIDs); err != nil {
				return err
			}

			// Remove all derived/operational state for targetRef and delete refs[targetRef]
			// so EnsureAccountRef can never silently snap back to a stale fork.
			for _, stmt := range []string{
				`delete from path_heads where target_ref = $1`,
				`delete from current_path_entities where target_ref = $1`,
				`delete from commit_changed_paths where target_ref = $1`,
				`delete from commit_entity_changes where target_ref = $1`,
				`delete from ref_materialized_heads where target_ref = $1`,
				`delete from outbox where target_ref = $1`,
				`delete from projector_checkpoints where ref = $1`,
			} {
				if _, err := tx.ExecContext(ctx, stmt, journal.TargetRef); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `
				delete from account_ref_entity_baselines
				where account_id = $1 and fork_commit_id = $2
			`, accountID, journal.ForkCommitID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `delete from refs where name = $1`, journal.TargetRef); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, `
				update account_ref_migrations
				set state = 'rolled_back', rolled_back_at = $2, updated_at = $2
				where id = $1
			`, journal.MigrationID, now); err != nil {
				return err
			}

			journal.State = "rolled_back"
			result = journal
			return nil
		})
		if errors.Is(txErr, errRetryAccountRefFork) && retryCAS {
			continue
		}
		if txErr != nil {
			return nil, txErr
		}
		return result, nil
	}
	return nil, ErrConflict
}

func (s *RepositoryStore) checkMigrationPreflight(ctx context.Context, q dbtx, slug, observedGlobalCommitID string, hasAccountDir bool) ([]string, error) {
	var blockers []string

	var pendingPub int
	if err := q.QueryRowContext(ctx, `
		select count(*)
		from pending_publish p
		join changesets cs on cs.id = p.changeset_id
		where p.target_ref = $1
		  and p.status in ('pending', 'publishing')
		  and cs.authoring_account = $2
	`, DefaultTargetRef, slug).Scan(&pendingPub); err != nil {
		return nil, err
	}
	if pendingPub > 0 {
		blockers = append(blockers, fmt.Sprintf("%d pending_publish row(s) on %s", pendingPub, DefaultTargetRef))
	}

	var activeQueue int
	if err := q.QueryRowContext(ctx, `
		select count(*)
		from land_queue_entries
		where account = $1
		  and target_ref = $2
		  and state not in ('landed', 'evicted', 'errored', 'canceled')
	`, slug, DefaultTargetRef).Scan(&activeQueue); err != nil {
		return nil, err
	}
	if activeQueue > 0 {
		blockers = append(blockers, fmt.Sprintf("%d active land_queue_entries on %s", activeQueue, DefaultTargetRef))
	}

	var runningImports int
	if err := q.QueryRowContext(ctx, `
		select count(*)
		from git_imports
		where authoring_account = $1
		  and target_ref = $2
		  and status = 'running'
	`, slug, DefaultTargetRef).Scan(&runningImports); err != nil {
		return nil, err
	}
	if runningImports > 0 {
		blockers = append(blockers, fmt.Sprintf("%d running git_import(s) on %s", runningImports, DefaultTargetRef))
	}

	var unprocessedOutbox int
	if err := q.QueryRowContext(ctx, `
		select count(*)
		from outbox
		where target_ref = $1
		  and processed_at is null
		  and kind in ($2, $3)
	`, DefaultTargetRef, outboxKindCommitPublished, outboxKindGitImportBatchPublished).Scan(&unprocessedOutbox); err != nil {
		return nil, err
	}
	if unprocessedOutbox > 0 {
		blockers = append(blockers, fmt.Sprintf("%d unprocessed outbox row(s) on %s", unprocessedOutbox, DefaultTargetRef))
	}

	if observedGlobalCommitID != "" && hasAccountDir {
		var matHead string
		err := q.QueryRowContext(ctx, `select commit_id from ref_materialized_heads where target_ref = $1`, DefaultTargetRef).Scan(&matHead)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if matHead != "" && matHead != observedGlobalCommitID {
			blockers = append(blockers, fmt.Sprintf("%s materialized head %s != ref head %s", DefaultTargetRef, matHead, observedGlobalCommitID))
		}
	}
	return blockers, nil
}

func (s *RepositoryStore) loadLatestMigrationJournal(ctx context.Context, q dbtx, slug string) (*AccountRefMigrationResult, error) {
	var (
		res          AccountRefMigrationResult
		csRaw        []byte
		stkRaw       []byte
		impRaw       []byte
		headsRaw     []byte
		verStatus    sql.NullString
		verErrString sql.NullString
	)
	err := q.QueryRowContext(ctx, `
		select id, account_id, account_slug, source_ref, target_ref, state,
		       source_head_commit_id, source_account_tree_id, fork_commit_id, baseline_mutation_id,
		       retargeted_changeset_ids, retargeted_stack_ids, retargeted_git_import_ids, pre_migration_git_heads,
		       coalesce(verification_status, ''), coalesce(verification_error, '')
		from account_ref_migrations
		where account_slug = $1
		order by created_at desc, id desc
		limit 1
	`, slug).Scan(
		&res.MigrationID, &res.AccountID, &res.AccountSlug, &res.SourceRef, &res.TargetRef, &res.State,
		&res.SourceHeadCommitID, &res.SourceAccountTreeID, &res.ForkCommitID, &res.BaselineMutationID,
		&csRaw, &stkRaw, &impRaw, &headsRaw, &verStatus, &verErrString,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := decodeJSON(csRaw, &res.RetargetedChangesetIDs); err != nil {
		return nil, fmt.Errorf("decode retargeted_changeset_ids for %s: %w", res.MigrationID, err)
	}
	if err := decodeJSON(stkRaw, &res.RetargetedStackIDs); err != nil {
		return nil, fmt.Errorf("decode retargeted_stack_ids for %s: %w", res.MigrationID, err)
	}
	if err := decodeJSON(impRaw, &res.RetargetedGitImportIDs); err != nil {
		return nil, fmt.Errorf("decode retargeted_git_import_ids for %s: %w", res.MigrationID, err)
	}
	if err := decodeJSON(headsRaw, &res.PreMigrationGitHeads); err != nil {
		return nil, fmt.Errorf("decode pre_migration_git_heads for %s: %w", res.MigrationID, err)
	}
	res.VerificationStatus = verStatus.String
	res.VerificationError = verErrString.String
	return &res, nil
}

func copyAccountPathHeadsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, sourceRef, targetRef, accountRoot, prefix string) (int64, error) {
	var q string
	if isMySQLDialect(d) {
		q = `
			insert ignore into path_heads(
				target_ref, path, "exists", entry_fingerprint, blob_id, content_hash,
				mode, size, accepted_changeset_id, accepted_patchset_id, updated_at
			)
			select $1, path, "exists", entry_fingerprint, blob_id, content_hash,
			       mode, size, accepted_changeset_id, accepted_patchset_id, updated_at
			from path_heads
			where target_ref = $2 and (path = $3 or path like $4 escape '\')
		`
	} else {
		q = `
			insert into path_heads(
				target_ref, path, "exists", entry_fingerprint, blob_id, content_hash,
				mode, size, accepted_changeset_id, accepted_patchset_id, updated_at
			)
			select $1, path, "exists", entry_fingerprint, blob_id, content_hash,
			       mode, size, accepted_changeset_id, accepted_patchset_id, updated_at
			from path_heads
			where target_ref = $2 and (path = $3 or path like $4 escape '\')
			on conflict (target_ref, path) do nothing
		`
	}
	res, err := tx.ExecContext(ctx, q, targetRef, sourceRef, accountRoot, prefix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func copyAccountCurrentPathEntitiesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, sourceRef, targetRef, accountID, accountRoot, prefix string) (int64, error) {
	var q string
	if isMySQLDialect(d) {
		q = `
			insert ignore into current_path_entities(
				target_ref, path, account_id, entity_id, kind, content_hash, mode, updated_at
			)
			select $1, path, account_id, entity_id, kind, content_hash, mode, updated_at
			from current_path_entities
			where target_ref = $2 and account_id = $3 and (path = $4 or path like $5 escape '\')
		`
	} else {
		q = `
			insert into current_path_entities(
				target_ref, path, account_id, entity_id, kind, content_hash, mode, updated_at
			)
			select $1, path, account_id, entity_id, kind, content_hash, mode, updated_at
			from current_path_entities
			where target_ref = $2 and account_id = $3 and (path = $4 or path like $5 escape '\')
			on conflict (target_ref, path) do nothing
		`
	}
	res, err := tx.ExecContext(ctx, q, targetRef, sourceRef, accountID, accountRoot, prefix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func copyAccountCommitChangedPathsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, sourceRef, targetRef, accountRoot, prefix string) (int64, error) {
	var q string
	if isMySQLDialect(d) {
		q = `
			insert ignore into commit_changed_paths(target_ref, commit_id, path, change_kind, committed_at)
			select $1, commit_id, path, change_kind, committed_at
			from commit_changed_paths
			where target_ref = $2 and (path = $3 or path like $4 escape '\')
		`
	} else {
		q = `
			insert into commit_changed_paths(target_ref, commit_id, path, change_kind, committed_at)
			select $1, commit_id, path, change_kind, committed_at
			from commit_changed_paths
			where target_ref = $2 and (path = $3 or path like $4 escape '\')
			on conflict (target_ref, commit_id, path) do nothing
		`
	}
	res, err := tx.ExecContext(ctx, q, targetRef, sourceRef, accountRoot, prefix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func copyAccountCommitEntityChangesTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, sourceRef, targetRef, accountID, accountRoot, prefix string) (int64, error) {
	var q string
	if isMySQLDialect(d) {
		q = `
			insert ignore into commit_entity_changes(
				target_ref, commit_id, account_id, entity_id, kind, path, old_path,
				change_kind, source, confidence, content_hash, mode, committed_at
			)
			select $1, commit_id, account_id, entity_id, kind, path, old_path,
			       change_kind, source, confidence, content_hash, mode, committed_at
			from commit_entity_changes
			where target_ref = $2 and account_id = $3 and (path = $4 or path like $5 escape '\')
		`
	} else {
		q = `
			insert into commit_entity_changes(
				target_ref, commit_id, account_id, entity_id, kind, path, old_path,
				change_kind, source, confidence, content_hash, mode, committed_at
			)
			select $1, commit_id, account_id, entity_id, kind, path, old_path,
			       change_kind, source, confidence, content_hash, mode, committed_at
			from commit_entity_changes
			where target_ref = $2 and account_id = $3 and (path = $4 or path like $5 escape '\')
			on conflict do nothing
		`
	}
	res, err := tx.ExecContext(ctx, q, targetRef, sourceRef, accountID, accountRoot, prefix)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func retargetAccountStacksTx(ctx context.Context, tx *sql.Tx, slug, sourceRef, targetRef string) ([]string, error) {
	ids, err := querySlice(ctx, tx, scanString, `
		select id
		from changeset_stacks
		where authoring_account = $1
		  and target_ref = $2
		  and (status <> 'closed' or exists (
			select 1 from changesets c where c.stack_id = changeset_stacks.id and c.status = 'draft'
		  ))
		order by id asc
		for update
	`, slug, sourceRef)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	sort.Strings(ids)
	err = sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		_, err := tx.ExecContext(ctx, `
			update changeset_stacks
			set target_ref = $1, updated_at = now()
			where id in (`+inSQL+`)
		`, args...)
		return err
	})
	return ids, err
}

func retargetAccountDraftsTx(ctx context.Context, tx *sql.Tx, slug, sourceRef, targetRef string) ([]string, error) {
	ids, err := querySlice(ctx, tx, scanString, `
		select id
		from changesets
		where authoring_account = $1
		  and target_ref = $2
		  and status = 'draft'
		order by id asc
		for update
	`, slug, sourceRef)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	sort.Strings(ids)
	err = sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		_, err := tx.ExecContext(ctx, `
			update changesets
			set target_ref = $1, updated_at = now()
			where id in (`+inSQL+`)
		`, args...)
		return err
	})
	return ids, err
}

func retargetAccountGitImportsTx(ctx context.Context, tx *sql.Tx, slug, sourceRef, targetRef string) ([]string, error) {
	ids, err := querySlice(ctx, tx, scanString, `
		select id
		from git_imports
		where authoring_account = $1
		  and target_ref = $2
		  and status <> 'running'
		order by id asc
		for update
	`, slug, sourceRef)
	if err != nil || len(ids) == 0 {
		return ids, err
	}
	sort.Strings(ids)
	err = sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		_, err := tx.ExecContext(ctx, `
			update git_imports
			set target_ref = $1, updated_at = now()
			where id in (`+inSQL+`)
		`, args...)
		return err
	})
	return ids, err
}

func countNonJournaledRowsTx(ctx context.Context, tx *sql.Tx, table, targetRef string, journalIDs []string) (int, error) {
	var count int
	if len(journalIDs) == 0 {
		err := tx.QueryRowContext(ctx, `select count(*) from `+table+` where target_ref = $1`, targetRef).Scan(&count)
		return count, err
	}
	inSQL, inArgs := inClauseStrings(2, journalIDs)
	args := append([]any{targetRef}, inArgs...)
	err := tx.QueryRowContext(ctx, `select count(*) from `+table+` where target_ref = $1 and id not in (`+inSQL+`)`, args...).Scan(&count)
	return count, err
}

func revertTableTargetRefTx(ctx context.Context, tx *sql.Tx, table, fromRef, toRef string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var totalAffected int64
	err := sqldb.ChunkSlice(ids, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(3, chunk)
		args := append([]any{toRef, fromRef}, inArgs...)
		res, err := tx.ExecContext(ctx, `
			update `+table+`
			set target_ref = $1, updated_at = now()
			where target_ref = $2 and id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		totalAffected += n
		return nil
	})
	if err != nil {
		return err
	}
	if totalAffected != int64(len(ids)) {
		return fmt.Errorf("%w: rollback revert %s expected %d row(s) on %s, affected %d", ErrConflict, table, len(ids), fromRef, totalAffected)
	}
	return nil
}

func listAccountGlobalGitImports(ctx context.Context, q dbtx, slug string) ([]AccountGitImportDiagnostic, error) {
	rows, err := q.QueryContext(ctx, `
		select g.id, g.source, g.mount_path, g.authoring_slice, g.authoring_slice_id,
		       g.target_ref, g.mode, g.status, g.imported_count, g.total_commits,
		       (select count(*) from git_import_commits c where c.import_id = g.id) as recorded_commit_rows,
		       coalesce(g.last_git_commit_id, ''), coalesce(g.final_native_commit_id, ''),
		       g.created_at, g.updated_at
		from git_imports g
		where g.authoring_account = $1 and g.target_ref = $2
		order by g.status asc, g.updated_at desc, g.id asc
	`, slug, DefaultTargetRef)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	now := time.Now().UTC()
	var out []AccountGitImportDiagnostic
	for rows.Next() {
		var d AccountGitImportDiagnostic
		var createdAt, updatedAt sql.NullTime
		if err := rows.Scan(
			&d.ID, &d.Source, &d.MountPath, &d.AuthoringSlice, &d.AuthoringSliceID,
			&d.TargetRef, &d.Mode, &d.Status, &d.ImportedCount, &d.TotalCommits,
			&d.RecordedCommitRows, &d.LastGitCommitID, &d.FinalNativeCommit,
			&createdAt, &updatedAt,
		); err != nil {
			return nil, err
		}
		d.NormalizedSource = storage.NormalizeGitImportSource(d.Source)
		if createdAt.Valid {
			d.CreatedAt = formatTime(createdAt.Time.UTC())
		}
		if updatedAt.Valid {
			u := updatedAt.Time.UTC()
			d.UpdatedAt = formatTime(u)
			if d.Status == "running" {
				if age := int64(now.Sub(u).Seconds()); age > 0 {
					d.StaleAgeSeconds = age
				}
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *RepositoryStore) FailStaleRunningGitImports(ctx context.Context, account string, minAge time.Duration, dryRun bool) ([]AccountGitImportDiagnostic, error) {
	slug, err := storage.NormalizeSlug(account, "account")
	if err != nil {
		return nil, err
	}
	if minAge < time.Hour {
		return nil, fmt.Errorf("%w: min stale import age must be at least 1h, got %s", ErrInvalid, minAge)
	}
	cutoff := time.Now().UTC().Add(-minAge)
	all, err := listAccountGlobalGitImports(ctx, s.db, slug)
	if err != nil {
		return nil, err
	}
	var candidates []AccountGitImportDiagnostic
	for _, item := range all {
		if item.Status != "running" {
			continue
		}
		updatedAt, parseErr := time.Parse(time.RFC3339Nano, item.UpdatedAt)
		if parseErr != nil {
			continue
		}
		if !updatedAt.After(cutoff) {
			candidates = append(candidates, item)
		}
	}
	if dryRun || len(candidates) == 0 {
		return candidates, nil
	}
	var failed []AccountGitImportDiagnostic
	err = execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if !isMySQLDialect(dialectForDB(s.db)) {
			if _, err := tx.ExecContext(ctx, `set local lock_timeout = '15s'`); err != nil {
				return err
			}
		}
		authoritativeRef, exists, err := lockAccountTargetRefTx(ctx, tx, s.db, slug)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
		if authoritativeRef != DefaultTargetRef {
			return fmt.Errorf("%w: account %q already targets %s, not %s", storage.ErrAccountRefChanged, slug, authoritativeRef, DefaultTargetRef)
		}
		for _, cand := range candidates {
			var status, targetRef string
			var updatedAt time.Time
			err := tx.QueryRowContext(ctx, `
				select status, target_ref, updated_at
				from git_imports
				where id = $1 and authoring_account = $2
				for update
			`, cand.ID, slug).Scan(&status, &targetRef, &updatedAt)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if status != "running" || normalizeTargetRef(targetRef) != DefaultTargetRef || updatedAt.UTC().After(cutoff) {
				continue
			}
			res, err := tx.ExecContext(ctx, `
				update git_imports
				set status = 'failed', updated_at = now()
				where id = $1 and authoring_account = $2 and target_ref = $3 and status = 'running'
			`, cand.ID, slug, DefaultTargetRef)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				if err := recordAccountMutationTx(ctx, tx, slug, DefaultTargetRef, "git_import_stale_failed", cand.ID); err != nil {
					return err
				}
				cand.Status = "failed"
				failed = append(failed, cand)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return failed, nil
}
