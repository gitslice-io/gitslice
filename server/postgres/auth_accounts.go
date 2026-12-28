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

// EnsureExternalSubject idempotently provisions a subject only
// for an externally authenticated identity (for example a verified Clerk user).
// Unlike SignupUser it issues no session token: the external provider's token is
// verified on every request, so there is no internal session to mint.
func (s *AuthStore) EnsureExternalSubject(ctx context.Context, provider, externalID, email string) (string, error) {
	subjectID := storage.ExternalSubjectID(externalID)
	displayName := strings.TrimSpace(email)
	if displayName == "" {
		displayName = subjectID
	}

	d := dialectForDB(s.db)
	// Record the provider identity and self-controller once; the conditional
	// update keeps this a no-op write on the per-request hot path after the
	// first sign-in.
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		prov := strings.TrimSpace(provider)
		ext := strings.TrimSpace(externalID)
		if isMySQLDialect(d) {
			// Insert without self-referencing controller_subject_id first because TiDB
			// checks self-referencing FKs before the row becomes visible; the UPDATE
			// immediately below sets controller_subject_id = id in the same tx.
			if _, err := tx.ExecContext(ctx, `
				insert ignore into subjects(id, kind, external_provider, external_subject, display_name, created_at)
				values ($1, 'user', nullif($3, ''), nullif($4, ''), $2, now())
			`, subjectID, displayName, prov, ext); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				update subjects
				set external_provider = nullif($2, ''),
				    external_subject = nullif($3, ''),
				    controller_subject_id = coalesce(controller_subject_id, $1)
				where id = $1
				  and ((external_subject is null and nullif($3, '') is not null)
				    or (kind = 'user' and controller_subject_id is null))
			`, subjectID, prov, ext)
			return err
		}
		_, err := tx.ExecContext(ctx, `
			insert into subjects(id, kind, external_provider, external_subject, display_name, controller_subject_id, created_at)
			values ($1, 'user', nullif($3, ''), nullif($4, ''), $2, $1, now())
			on conflict (id) do update
			set external_provider = excluded.external_provider,
			    external_subject = excluded.external_subject,
			    controller_subject_id = coalesce(subjects.controller_subject_id, excluded.controller_subject_id)
			where (subjects.external_subject is null and excluded.external_subject is not null)
			   or (subjects.kind = 'user' and subjects.controller_subject_id is null)
		`, subjectID, displayName, prov, ext)
		return err
	}); err != nil {
		return "", err
	}
	return subjectID, nil
}

// provisionAccountForSubject creates the personal account, admin membership,
// home slice (+ definition version + path index) and account-root directory for
// an existing subjectID under the chosen username, within tx. It backs
// ChooseUsername (provisioning the account for a pre-existing external subject).
func (s *AuthStore) provisionAccountForSubject(ctx context.Context, tx *sql.Tx, subjectID, username, displayName string) (accountID string, err error) {
	accountID = signupAccountID(username)

	defaultTargetRef, err := initialAccountTargetRef(username, s.perAccountRefs)
	if err != nil {
		return "", err
	}

	d := dialectForDB(s.db)
	var existingAccountID, existingKind string
	newlyCreatedAccount := false
	err = tx.QueryRowContext(ctx, `
		select id, kind
		from accounts
		where slug = $1
	`, username).Scan(&existingAccountID, &existingKind)
	if errors.Is(err, sql.ErrNoRows) {
		if err := s.globalFreeze.check("provision_account_for_subject", defaultTargetRef, username, accountID); err != nil {
			return "", err
		}
		now := time.Now().UTC()
		acctSQL := d.UpsertDoNothingSQL(
			"accounts",
			[]string{"id", "slug", "kind", "default_target_ref", "created_at", "updated_at"},
			[]string{"slug"},
			1,
		)
		res, insertErr := tx.ExecContext(ctx, acctSQL, accountID, username, "personal", defaultTargetRef, now, now)
		if insertErr != nil {
			return "", insertErr
		}
		affected, rowsErr := res.RowsAffected()
		if rowsErr != nil {
			return "", rowsErr
		}
		if affected == 0 {
			err = tx.QueryRowContext(ctx, `
				select id, kind
				from accounts
				where slug = $1
			`, username).Scan(&existingAccountID, &existingKind)
		} else {
			newlyCreatedAccount = true
			err = nil
		}
	}
	if err != nil {
		return "", err
	}
	if existingAccountID != "" {
		if existingKind != "personal" {
			return "", fmt.Errorf("%w: username %q is not available", ErrConflict, username)
		}
		var owns bool
		if err := tx.QueryRowContext(ctx, `
			select exists(
				select 1
				from account_memberships m
				join accounts a on a.id = m.account_id
				where m.account_id = $1 and m.subject_id = $2
				  and `+notOthersAgentAccountSQL+`
			)
		`, existingAccountID, subjectID).Scan(&owns); err != nil {
			return "", err
		}
		if !owns {
			return "", fmt.Errorf("%w: username %q is not available", ErrConflict, username)
		}
		accountID = existingAccountID
	}

	memSQL := d.UpsertDoNothingSQL(
		"account_memberships",
		[]string{"account_id", "subject_id", "role", "created_at"},
		[]string{"account_id", "subject_id", "role"},
		1,
	)
	if _, err := tx.ExecContext(ctx, memSQL, accountID, subjectID, "admin", time.Now().UTC()); err != nil {
		return "", err
	}

	if err := s.provisionHomeTx(ctx, tx, accountID, username, subjectID, newlyCreatedAccount); err != nil {
		return "", err
	}

	return accountID, nil
}

func (s *AuthStore) UsernameAvailable(ctx context.Context, username string) (bool, string, string, error) {
	normalized, err := normalizeSignupUsername(username)
	if err != nil {
		return false, "", err.Error(), nil
	}
	var exists bool
	if err := s.db.QueryRowContext(ctx, `
		select exists(select 1 from accounts where slug = $1)
	`, normalized).Scan(&exists); err != nil {
		return false, "", "", err
	}
	if exists {
		return false, normalized, "username is taken", nil
	}
	return true, normalized, "", nil
}

func (s *AuthStore) ChooseUsername(ctx context.Context, subjectID, username string) (string, error) {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return "", fmt.Errorf("%w: subject is required", ErrInvalid)
	}
	username, err := normalizeSignupUsername(username)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalid, err)
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (string, error) {
		var foundSubjectID string
		err = tx.QueryRowContext(ctx, `
			select id
			from subjects
			where id = $1
			for update
		`, subjectID).Scan(&foundSubjectID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		if err != nil {
			return "", err
		}

		var existingSlug string
		err = tx.QueryRowContext(ctx, `
			select a.slug
			from account_memberships m
			join accounts a on a.id = m.account_id
			where m.subject_id = $1 and a.kind = 'personal'
			  and `+notOthersAgentAccountSQL+`
			order by a.slug
			limit 1
		`, subjectID).Scan(&existingSlug)
		if err == nil {
			return existingSlug, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}

		if _, err := s.provisionAccountForSubject(ctx, tx, subjectID, username, username); err != nil {
			return "", err
		}
		return username, nil
	})
}

func (s *AuthStore) UsernamesForSubjects(ctx context.Context, subjectIDs []string) (map[string]string, error) {
	ids := make([]string, 0, len(subjectIDs))
	seen := map[string]struct{}{}
	for _, subjectID := range subjectIDs {
		subjectID = strings.TrimSpace(subjectID)
		if subjectID == "" {
			continue
		}
		if _, ok := seen[subjectID]; ok {
			continue
		}
		seen[subjectID] = struct{}{}
		ids = append(ids, subjectID)
	}
	if len(ids) == 0 {
		return map[string]string{}, nil
	}

	out := map[string]string{}
	err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select m.subject_id, a.slug
			from account_memberships m
			join accounts a on a.id = m.account_id
			where a.kind = 'personal' and m.subject_id in (`+inSQL+`)
			  and `+notOthersAgentAccountSQL+`
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var subjectID, slug string
			if err := rows.Scan(&subjectID, &slug); err != nil {
				return err
			}
			out[subjectID] = slug
		}
		return rows.Err()
	})
	return out, err
}

// provisionHomeTx creates an account's private home slice covering /<slug>
// (with its first definition version) and the account root directory. It is
// idempotent, and shared by personal and organization provisioning.
func (s *AuthStore) provisionHomeTx(ctx context.Context, tx *sql.Tx, accountID, slug, createdBy string, newlyCreatedAccount bool) error {
	candidateSliceID, err := objectid.RandomID("slice")
	if err != nil {
		return err
	}
	homeIncludedPaths := []string{"/" + slug}
	homeIncludedJSON, err := encodeJSON(homeIncludedPaths)
	if err != nil {
		return err
	}
	d := dialectForDB(s.db)
	now := time.Now().UTC()
	candidateDefinitionHash := definitionHash(candidateSliceID, 1, homeIncludedPaths, "private", 0)
	sliceSQL := d.UpsertDoNothingSQL(
		"slices",
		[]string{"id", "account_id", "slug", "version", "definition_hash", "visibility", "included_paths", "required_checks", "created_at", "updated_at"},
		[]string{"account_id", "slug"},
		1,
	)
	if _, err := tx.ExecContext(ctx, sliceSQL, candidateSliceID, accountID, "home", 1, candidateDefinitionHash, "private", homeIncludedJSON, "[]", now, now); err != nil {
		return err
	}
	var homeSliceID, homeDefinitionHash string
	if err := tx.QueryRowContext(ctx, `
		select id, definition_hash
		from slices
		where account_id = $1 and slug = 'home' and deleted_at is null
	`, accountID).Scan(&homeSliceID, &homeDefinitionHash); err != nil {
		return err
	}
	verSQL := d.UpsertDoNothingSQL(
		"slice_definition_versions",
		[]string{"slice_id", "version", "definition_hash", "visibility", "included_paths", "required_checks", "required_approvals", "created_at", "created_by"},
		[]string{"slice_id", "version"},
		1,
	)
	if _, err := tx.ExecContext(ctx, verSQL, homeSliceID, 1, homeDefinitionHash, "private", homeIncludedJSON, "[]", 0, now, createdBy); err != nil {
		return err
	}
	if err := syncSliceIncludedPathsTx(ctx, tx, d, homeSliceID, homeIncludedPaths); err != nil {
		return err
	}
	if s.perAccountRefs {
		if err := initPerAccountRefTx(ctx, tx, d, accountID, slug, createdBy, s.trees, newlyCreatedAccount); err != nil {
			return err
		}
		return nil
	}
	if err := s.globalFreeze.check("provision_home_legacy_global", DefaultTargetRef, slug, accountID); err != nil {
		return err
	}
	if err := ensureAccountRootDirectoryTxWithFreeze(ctx, tx, d, slug, createdBy, s.trees, s.globalFreeze); err != nil {
		return err
	}
	return nil
}

func ensureAccountRootDirectoryTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, accountSlug, subjectID string, trees *treestore.Store) error {
	return ensureAccountRootDirectoryTxWithFreeze(ctx, tx, d, accountSlug, subjectID, trees, nil)
}

func ensureAccountRootDirectoryTxWithFreeze(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, accountSlug, subjectID string, trees *treestore.Store, freeze *globalRefFreezeState) error {
	d = dialectOrDefault(d)
	accountSlug = strings.TrimSpace(accountSlug)
	if accountSlug == "" {
		return fmt.Errorf("%w: account slug is required", ErrInvalid)
	}
	if err := freeze.check("ensure_account_root_directory", DefaultTargetRef, accountSlug, ""); err != nil {
		return err
	}
	if trees == nil {
		return nil
	}

	accountRoot := "/" + accountSlug
	const maxAccountRootCASAttempts = 5
	for attempt := 0; attempt < maxAccountRootCASAttempts; attempt++ {
		var currentCommitID, rootTreeID string
		err := tx.QueryRowContext(ctx, `
			select r.commit_id, c.root_tree_id
			from refs r
			join commits c on c.id = r.commit_id
			where r.name = $1
		`, DefaultTargetRef).Scan(&currentCommitID, &rootTreeID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if _, err := trees.GetEntry(ctx, rootTreeID, accountRoot); err == nil {
			return nil
		} else if !errors.Is(err, treestore.ErrNotFound) {
			return err
		}

		// Build and persist the new root tree in object storage BEFORE taking any
		// row lock on refs so slow R2 writes cannot stall global ref publishers.
		newRootTreeID, err := trees.ApplyEdits(ctx, rootTreeID, []treestore.FileEdit{
			{Op: "mkdir", Path: accountRoot},
		})
		if err != nil {
			return err
		}
		entry, err := trees.GetEntry(ctx, newRootTreeID, accountRoot)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `savepoint account_root_ref_cas`); err != nil {
			return err
		}
		var lockedCommitID string
		err = tx.QueryRowContext(ctx, `
			select commit_id
			from refs
			where name = $1
			`+rowLockNoKeyUpdateDialect(d), DefaultTargetRef).Scan(&lockedCommitID)
		if errors.Is(err, sql.ErrNoRows) {
			_, _ = tx.ExecContext(ctx, `rollback to savepoint account_root_ref_cas`)
			return ErrNotFound
		}
		if err != nil {
			_, _ = tx.ExecContext(ctx, `rollback to savepoint account_root_ref_cas`)
			return err
		}
		if lockedCommitID != currentCommitID {
			if _, rbErr := tx.ExecContext(ctx, `rollback to savepoint account_root_ref_cas`); rbErr != nil {
				return rbErr
			}
			if _, relErr := tx.ExecContext(ctx, `release savepoint account_root_ref_cas`); relErr != nil {
				return relErr
			}
			continue
		}

		now := time.Now().UTC().Truncate(time.Microsecond)
		commitID := objectid.CommitID(objectid.CommitObject{
			ParentIDs:    []string{currentCommitID},
			RootTreeID:   newRootTreeID,
			Author:       subjectID,
			Message:      "Create account root " + accountRoot,
			CreatedAt:    now,
			ChangedPaths: []string{accountRoot},
		})
		parentJSON, err := encodeJSON([]string{currentCommitID})
		if err != nil {
			return err
		}
		changedJSON, err := encodeJSON([]string{accountRoot})
		if err != nil {
			return err
		}
		commitSQL := d.UpsertDoNothingSQL(
			"commits",
			[]string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author_subject_id", "message", "created_at", "changed_paths", "metadata"},
			[]string{"id"},
			1,
		)
		if _, err := tx.ExecContext(ctx, commitSQL, commitID, parentJSON, nullString(currentCommitID), newRootTreeID, subjectID, "Create account root "+accountRoot, now, changedJSON, "{}"); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			update refs
			set commit_id = $1, version = version + 1, updated_at = $2, updated_by = $3
			where name = $4 and commit_id = $5
		`, commitID, now, subjectID, DefaultTargetRef, currentCommitID)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return ErrConflict
		}
		if err := insertCommitChangedPathsTx(ctx, tx, d, DefaultTargetRef, commitID, []string{accountRoot}, now); err != nil {
			return err
		}
		if err := upsertPathHeadTx(ctx, tx, d, DefaultTargetRef, pathHeadFromTreeEntry(treeEntryFromTree(*entry)), "", ""); err != nil {
			return err
		}
		if err := recordAccountRootEntityUpdateTx(ctx, tx, d, currentCommitID, commitID, accountRoot, now); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `release savepoint account_root_ref_cas`)
		return err
	}
	return ErrConflict
}

func recordAccountRootEntityUpdateTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, baseCommitID, commitID, accountRoot string, committedAt time.Time) error {
	d = dialectOrDefault(d)
	var hasPendingOutbox bool
	if err := tx.QueryRowContext(ctx, `
		select exists(
			select 1
			from outbox
			where processed_at is null
			  and kind in ($1, $2)
			  and target_ref = $3
		)
	`, outboxKindCommitPublished, outboxKindGitImportBatchPublished, DefaultTargetRef).Scan(&hasPendingOutbox); err != nil {
		return err
	}
	if hasPendingOutbox {
		return insertCommitPublishedOutboxTx(ctx, tx, []commitPublishedPayload{{
			TargetRef:    DefaultTargetRef,
			CommitID:     commitID,
			BaseCommitID: baseCommitID,
			ChangedPaths: []string{accountRoot},
			FileEdits:    []*corev1.FileEdit{{Op: "mkdir", Path: accountRoot}},
			CommittedAt:  committedAt,
		}})
	}
	accountID, err := accountIDForPathTx(ctx, tx, accountRoot)
	if err != nil {
		return err
	}
	var entityID string
	err = tx.QueryRowContext(ctx, `
		select entity_id
		from current_path_entities
		where target_ref = $1 and path = $2
	`, DefaultTargetRef, accountRoot).Scan(&entityID)
	if errors.Is(err, sql.ErrNoRows) {
		entityID, err = objectid.RandomID("ent")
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
	} else if err != nil {
		return err
	}
	entity := pathEntity{
		Path:      accountRoot,
		AccountID: accountID,
		EntityID:  entityID,
		Kind:      "directory",
	}
	if err := upsertCurrentPathEntityTx(ctx, tx, d, DefaultTargetRef, entity); err != nil {
		return err
	}
	if err := insertEntityChangeTx(ctx, tx, d, DefaultTargetRef, commitID, entityChange{
		Entity:     entity,
		Path:       accountRoot,
		ChangeKind: "added",
		Source:     "explicit",
		Confidence: 100,
	}, committedAt); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		update ref_materialized_heads
		set commit_id = $2, updated_at = now()
		where target_ref = $1 and commit_id = $3
	`, DefaultTargetRef, commitID, baseCommitID)
	return err
}
