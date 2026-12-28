package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *ChangesetStore) Submit(ctx context.Context, changesetID, expectedCurrentPatchsetID string) (res *corev1.SubmitChangesetResponse, err error) {
	return s.SubmitChangeset(ctx, storage.SubmitInput{
		ChangesetID:               changesetID,
		ExpectedCurrentPatchsetID: expectedCurrentPatchsetID,
	})
}

func (s *ChangesetStore) SetPendingPublishListener(fn func()) {
	s.onPendingPublish = fn
}

func (s *ChangesetStore) SetPublishRevertedListener(fn func(changesetIDs []string)) {
	s.onPublishReverted = fn
}

func (s *ChangesetStore) SubmitChangeset(ctx context.Context, in storage.SubmitInput) (res *corev1.SubmitChangesetResponse, err error) {
	return s.submit(ctx, in.ChangesetID, in.ExpectedCurrentPatchsetID, in.ExtraCheckStatuses, in.ExtraRequiredChecks, in.BypassRequirements)
}

func (s *ChangesetStore) submit(ctx context.Context, changesetID, expectedCurrentPatchsetID string, extraCheckStatuses map[string]string, extraRequiredChecks []string, bypassRequirements bool) (res *corev1.SubmitChangesetResponse, err error) {
	defer func() {
		storage.RecordSubmitResult(err)
	}()
	changesetID, err = s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	// Optimistically pre-fetch the current patchset (including any offloaded
	// object-store payload) outside the write transaction so no remote object
	// I/O executes while holding FOR UPDATE row locks.
	var prefetchedPatchset *corev1.Patchset
	prePatchsetID := expectedCurrentPatchsetID
	if prePatchsetID == "" {
		_ = s.db.QueryRowContext(ctx, `select coalesce(current_patchset_id, '') from changesets where id = $1`, changesetID).Scan(&prePatchsetID)
	}
	if prePatchsetID != "" {
		if ps, preErr := s.getPatchset(ctx, s.db, prePatchsetID); preErr == nil {
			prefetchedPatchset = ps
		}
	}
retry:
	for attempt := 0; attempt < submitRetryAttempts; attempt++ {
		res, err = s.submitOnce(ctx, changesetID, expectedCurrentPatchsetID, prefetchedPatchset, extraCheckStatuses, extraRequiredChecks, bypassRequirements)
		if err == nil || !isRetryableSerializationError(err) || attempt == submitRetryAttempts-1 {
			break
		}
		wait := time.Duration(attempt+1) * submitRetryBaseWait
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			res, err = nil, ctx.Err()
			break retry
		case <-timer.C:
		}
	}
	if err == nil && res != nil && res.Status == "pending_publish" && s.onPendingPublish != nil {
		s.onPendingPublish()
	}
	return res, err
}

func (s *ChangesetStore) submitOnce(ctx context.Context, changesetID, expectedCurrentPatchsetID string, prefetchedPatchset *corev1.Patchset, extraCheckStatuses map[string]string, extraRequiredChecks []string, bypassRequirements bool) (*corev1.SubmitChangesetResponse, error) {
	// Look up the immutable authoring_account outside the transaction so we
	// acquire the accounts row lock BEFORE locking changesets FOR UPDATE,
	// enforcing the canonical accounts -> changesets -> path_heads -> refs order.
	var guardAccount string
	err := s.db.QueryRowContext(ctx, `select authoring_account from changesets where id = $1`, changesetID).Scan(&guardAccount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, guardAccount)
	if err != nil {
		return nil, err
	}
	var cs struct {
		ID                string
		Status            string
		CurrentPatchsetID string
		TargetRef         string
		BaseCommitID      string
		Author            string
		Title             string
		Account           string
		Slice             string
		SliceID           string
		Number            int64
		CommitID          sql.NullString
		ParentChangesetID sql.NullString
		StackID           sql.NullString
	}
	err = tx.QueryRowContext(ctx, `
			select id, status, coalesce(current_patchset_id, ''), target_ref,
			       base_commit_id, author_subject_id, title, authoring_account, authoring_slice, authoring_slice_id, number, commit_id,
			       parent_changeset_id, stack_id
			from changesets
			where id = $1
			for update
	`, changesetID).Scan(&cs.ID, &cs.Status, &cs.CurrentPatchsetID, &cs.TargetRef,
		&cs.BaseCommitID, &cs.Author, &cs.Title, &cs.Account, &cs.Slice, &cs.SliceID, &cs.Number, &cs.CommitID,
		&cs.ParentChangesetID, &cs.StackID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if cs.Status == "abandoned" {
		return nil, ErrConflict
	}
	if cs.Status == "submitted" && cs.CommitID.Valid {
		return &corev1.SubmitChangesetResponse{CommitId: cs.CommitID.String, TargetRef: cs.TargetRef, NewRefCommitId: cs.CommitID.String, Status: "submitted"}, nil
	}
	if err := s.globalFreeze.check("submit_changeset", cs.TargetRef, cs.Account, cs.ID); err != nil {
		return nil, err
	}
	if cs.Status == "pending_publish" {
		var pendingID string
		err := tx.QueryRowContext(ctx, `
			select id
			from pending_publish
			where changeset_id = $1 and status in ('pending', 'publishing')
			`, cs.ID).Scan(&pendingID)
		if err == nil {
			return &corev1.SubmitChangesetResponse{TargetRef: cs.TargetRef, Status: "pending_publish", PendingPublishId: pendingID}, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return nil, ErrConflict
	}
	if accountExists && normalizeTargetRef(cs.TargetRef) != authoritativeRef {
		return nil, fmt.Errorf("%w: changeset %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, cs.ID, cs.TargetRef, cs.Account, authoritativeRef)
	}
	if err := storage.ValidateSubmitDraftHeader(cs.Status, cs.CurrentPatchsetID, expectedCurrentPatchsetID); err != nil {
		return nil, err
	}
	var patchset *corev1.Patchset
	if prefetchedPatchset != nil && prefetchedPatchset.Id == cs.CurrentPatchsetID {
		patchset = prefetchedPatchset
	} else {
		patchset, err = s.getPatchsetTx(ctx, tx, cs.CurrentPatchsetID)
		if err != nil {
			return nil, err
		}
	}
	var parentStatus, parentCurrentPatchsetID string
	if cs.ParentChangesetID.Valid {
		err = tx.QueryRowContext(ctx, `
			select status, coalesce(current_patchset_id, '')
			from changesets
			where id = $1
			for update
		`, cs.ParentChangesetID.String).Scan(&parentStatus, &parentCurrentPatchsetID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
	}
	if cs.StackID.Valid {
		var entryState string
		err = tx.QueryRowContext(ctx, `
			select state
			from changeset_stack_entries
			where stack_id = $1 and changeset_id = $2
			`+rowLockShareFor(s.db), cs.StackID.String, cs.ID).Scan(&entryState)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if entryState == "needs_restack" {
			return nil, blockSubmitTx(ctx, tx, cs.ID, storage.SubmitBlockCodeNone, "NeedsBaseUpdate: changeset needs restack onto its parent before submit")
		}
	}
	if cs.ParentChangesetID.Valid && patchset.BaseKind == "patchset" && patchset.BasePatchsetId != "" && parentCurrentPatchsetID != "" && patchset.BasePatchsetId != parentCurrentPatchsetID {
		return nil, blockSubmitTx(ctx, tx, cs.ID, storage.SubmitBlockCodeNone, "NeedsBaseUpdate: changeset needs restack onto its parent's latest patchset before submit")
	}
	latestReq, latestIncludedPaths, archived, deleted, err := sliceSubmitMetadataTx(ctx, tx, cs.SliceID)
	if err != nil {
		return nil, err
	}
	blockCode, blockReason, err := storage.ValidateSubmitPreconditions(storage.SubmitPreconditionInput{
		Status:                    cs.Status,
		CurrentPatchsetID:         cs.CurrentPatchsetID,
		ExpectedCurrentPatchsetID: expectedCurrentPatchsetID,
		HasConflicts:              len(patchset.Conflicts) > 0,
		HasParent:                 cs.ParentChangesetID.Valid,
		ParentStatus:              parentStatus,
		SliceArchived:             archived,
		SliceDeleted:              deleted,
		ChangedPaths:              patchset.ChangedPaths,
		IncludedPaths:             latestIncludedPaths,
	})
	if err != nil {
		return nil, err
	}
	if blockReason != "" {
		return nil, blockSubmitTx(ctx, tx, cs.ID, blockCode, blockReason)
	}
	nonMechanicalAuthors, err := nonMechanicalPatchsetAuthorsTx(ctx, tx, cs.ID)
	if err != nil {
		return nil, err
	}
	approvalSubjectIDs, err := approvalSubjectsTx(ctx, tx, cs.ID, patchset.Id)
	if err != nil {
		return nil, err
	}
	excludedIDs := append([]string{cs.Author}, nonMechanicalAuthors...)
	allSubjectIDs := make([]string, 0, len(excludedIDs)+len(approvalSubjectIDs))
	allSubjectIDs = append(allSubjectIDs, excludedIDs...)
	allSubjectIDs = append(allSubjectIDs, approvalSubjectIDs...)
	subjectsMap, err := querySubjectsByIDs(ctx, tx, allSubjectIDs)
	if err != nil {
		return nil, err
	}
	excludedAuthors := resolveSubjectList(subjectsMap, excludedIDs)
	approvers := resolveSubjectList(subjectsMap, approvalSubjectIDs)
	checkStatuses, err := checkStatusesTx(ctx, tx, cs.ID, patchset.Id)
	if err != nil {
		return nil, err
	}
	mergeCheckStatuses(checkStatuses, extraCheckStatuses)
	var approverGroupMembers map[string]bool
	if latestReq.GetApprovers() != "" && !bypassRequirements {
		approverGroupMembers, err = groupMemberSubjectIDsTx(ctx, tx, latestReq.GetApprovers())
		if err != nil {
			return nil, err
		}
	}
	evalReq := storage.MergeRequiredChecks(latestReq, extraRequiredChecks)
	if code, reason := storage.EvaluateSubmitRequirementsWithCode(evalReq, excludedAuthors, approvers, checkStatuses, approverGroupMembers); reason != "" && !bypassRequirements {
		return nil, blockSubmitTx(ctx, tx, cs.ID, code, reason)
	}
	var currentCommitID string
	err = tx.QueryRowContext(ctx, `
		select commit_id
		from refs
		where name = $1
	`, cs.TargetRef).Scan(&currentCommitID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	lockedHeads, err := s.validateAcceptedPathBasesTx(ctx, tx, cs.TargetRef, currentCommitID, patchset.PathBases)
	if err != nil {
		if !errors.Is(err, ErrConflict) {
			return nil, err
		}
		return nil, blockSubmitTx(ctx, tx, cs.ID, storage.SubmitBlockCodeStalePathBase, storage.StaleBaseReason)
	}
	d := dialectForDB(s.db)
	if err := applyPathHeadEditsWithLockedHeadsTx(ctx, tx, d, cs.TargetRef, cs.ID, patchset.Id, patchset.FileEdits, lockedHeads); err != nil {
		return nil, err
	}
	pendingID, err := objectid.RandomID("pub")
	if err != nil {
		return nil, err
	}
	if isMySQLDialect(d) {
		var existingStatus string
		err := tx.QueryRowContext(ctx, `
			select status
			from pending_publish
			where changeset_id = $1
			for update
		`, cs.ID).Scan(&existingStatus)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// Insert new pending_publish row below.
		case err != nil:
			return nil, err
		case existingStatus == "failed":
			if _, err := tx.ExecContext(ctx, `
				delete from pending_publish
				where changeset_id = $1 and status = 'failed'
			`, cs.ID); err != nil {
				return nil, err
			}
		default:
			return nil, ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `
			insert into pending_publish(id, changeset_id, patchset_id, target_ref, base_ref_commit_id, status, created_at, updated_at)
			values ($1, $2, $3, $4, $5, 'pending', now(), now())
		`, pendingID, cs.ID, patchset.Id, cs.TargetRef, currentCommitID); err != nil {
			if isUniqueViolation(err) {
				return nil, ErrConflict
			}
			return nil, err
		}
	} else {
		res, err := tx.ExecContext(ctx, `
			insert into pending_publish(id, changeset_id, patchset_id, target_ref, base_ref_commit_id, status, created_at, updated_at)
			values ($1, $2, $3, $4, $5, 'pending', now(), now())
			on conflict (changeset_id) do update
			set id = excluded.id,
			    sequence = nextval(pg_get_serial_sequence('pending_publish', 'sequence')),
			    patchset_id = excluded.patchset_id,
			    target_ref = excluded.target_ref,
			    base_ref_commit_id = excluded.base_ref_commit_id,
			    status = 'pending',
			    claim_token = null,
			    commit_id = null,
			    error = null,
			    created_at = now(),
			    updated_at = now(),
			    published_at = null
			where pending_publish.status = 'failed'
		`, pendingID, cs.ID, patchset.Id, cs.TargetRef, currentCommitID)
		if err != nil {
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected == 0 {
			return nil, ErrConflict
		}
	}
	submitAttr := resolveAttributionQuery(ctx, tx, "")
	_, err = tx.ExecContext(ctx, `
		update changesets
		set status = 'pending_publish',
		    submit_blocked_reason = '',
		    submit_blocked_code = '',
		    submitted_by_subject_id = $2,
		    submitted_controller_subject_id = $3,
		    submitted_key_id = $4,
		    submitted_daemon_id = $5,
		    submitted_conversation_id = $6,
		    updated_at = now()
		where id = $1
	`, cs.ID, submitAttr.ActingSubjectID, submitAttr.ControllerSubjectID, submitAttr.KeyID, submitAttr.DaemonID, submitAttr.ConversationID)
	if err != nil {
		return nil, err
	}
	if accountExists {
		if err := recordAccountMutationTx(ctx, tx, cs.Account, cs.TargetRef, "changeset_submitted", cs.ID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &corev1.SubmitChangesetResponse{
		TargetRef:        cs.TargetRef,
		Status:           "pending_publish",
		PendingPublishId: pendingID,
		Attribution:      submitAttr.ToProto(),
	}, nil
}
