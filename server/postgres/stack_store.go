package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *ChangesetStore) CreateStack(ctx context.Context, subjectID string, req *corev1.CreateStackRequest) (*corev1.ChangesetStack, error) {
	if req.AuthoringSlice == nil {
		return nil, fmt.Errorf("authoring slice is required")
	}
	targetRef := normalizeTargetRef(req.TargetRef)
	if err := s.globalFreeze.check("create_stack", targetRef, req.AuthoringSlice.Account, ""); err != nil {
		return nil, err
	}
	baseCommitID := req.BaseCommitId
	if baseCommitID == "" {
		ref, err := s.repository.GetRef(ctx, targetRef)
		if err != nil {
			return nil, err
		}
		baseCommitID = ref.CommitId
	}
	slice, err := s.slices.Resolve(ctx, req.AuthoringSlice)
	if err != nil {
		return nil, err
	}
	id, err := objectid.RandomID("stk")
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		accountExists, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, s.db, req.AuthoringSlice.Account, targetRef)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			insert into changeset_stacks(
				id, authoring_account, authoring_slice, authoring_slice_id, target_ref,
				base_commit_id, title, status, created_by, created_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, 'open', $8, $9, $9)
		`, id, req.AuthoringSlice.Account, req.AuthoringSlice.Slice, slice.Id, targetRef, baseCommitID, req.Title, subjectID, now); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, req.AuthoringSlice.Account, targetRef, "stack_created", id)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.GetStack(ctx, id)
}

func (s *ChangesetStore) GetStack(ctx context.Context, stackID string) (*corev1.ChangesetStack, error) {
	var stack corev1.ChangesetStack
	var account, slice, activeEntryID, rootEntryID sql.NullString
	var createdAt, updatedAt time.Time
	err := s.db.QueryRowContext(ctx, `
		select id, authoring_account, authoring_slice, target_ref, base_commit_id,
		       title, status, active_entry_changeset_id, root_entry_changeset_id,
		       created_by, created_at, updated_at
		from changeset_stacks
		where id = $1
	`, stackID).Scan(&stack.Id, &account, &slice, &stack.TargetRef, &stack.BaseCommitId,
		&stack.Title, &stack.Status, &activeEntryID, &rootEntryID, &stack.CreatedBy, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	stack.AuthoringSlice = &corev1.SliceRef{Account: account.String, Slice: slice.String}
	if activeEntryID.Valid {
		stack.ActiveEntryId = activeEntryID.String
	}
	if rootEntryID.Valid {
		stack.RootEntryId = rootEntryID.String
	}
	stack.CreatedAt = formatTime(createdAt)
	stack.UpdatedAt = formatTime(updatedAt)
	entries, err := s.listStackEntries(ctx, stack.Id)
	if err != nil {
		return nil, err
	}
	stack.Entries = entries
	return &stack, nil
}

func (s *ChangesetStore) ListStacks(ctx context.Context, req *corev1.ListStacksRequest) ([]*corev1.ChangesetStack, error) {
	limit := int(req.Limit)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	status := strings.TrimSpace(req.Status)
	switch {
	case req.AuthoringSlice != nil && status != "":
		rows, err = s.db.QueryContext(ctx, `
			select id
			from changeset_stacks
			where authoring_account = $1 and authoring_slice = $2 and status = $3
			order by updated_at desc, id desc
			limit $4
		`, req.AuthoringSlice.Account, req.AuthoringSlice.Slice, status, limit)
	case req.AuthoringSlice != nil:
		rows, err = s.db.QueryContext(ctx, `
			select id
			from changeset_stacks
			where authoring_account = $1 and authoring_slice = $2 and status <> 'closed'
			order by updated_at desc, id desc
			limit $3
		`, req.AuthoringSlice.Account, req.AuthoringSlice.Slice, limit)
	case status != "":
		rows, err = s.db.QueryContext(ctx, `
			select id
			from changeset_stacks
			where status = $1
			order by updated_at desc, id desc
			limit $2
		`, status, limit)
	default:
		rows, err = s.db.QueryContext(ctx, `
			select id
			from changeset_stacks
			where status <> 'closed'
			order by updated_at desc, id desc
			limit $1
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*corev1.ChangesetStack, 0, len(ids))
	for _, id := range ids {
		stack, err := s.GetStack(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, stack)
	}
	return out, nil
}

func (s *ChangesetStore) SetStackBaseCommit(ctx context.Context, stackID, baseCommitID string) error {
	stackID = strings.TrimSpace(stackID)
	baseCommitID = strings.TrimSpace(baseCommitID)
	if stackID == "" || baseCommitID == "" {
		return ErrInvalid
	}
	var guardAccount string
	if err := s.db.QueryRowContext(ctx, `select authoring_account from changeset_stacks where id = $1`, stackID).Scan(&guardAccount); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, guardAccount)
		if err != nil {
			return err
		}
		var targetRef string
		if err := tx.QueryRowContext(ctx, `select target_ref from changeset_stacks where id = $1 for update`, stackID).Scan(&targetRef); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := s.globalFreeze.check("set_stack_base_commit", targetRef, guardAccount, stackID); err != nil {
			return err
		}
		if accountExists && normalizeTargetRef(targetRef) != authoritativeRef {
			return fmt.Errorf("%w: stack %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, stackID, targetRef, guardAccount, authoritativeRef)
		}
		if _, err := tx.ExecContext(ctx, `
			update changeset_stacks
			set base_commit_id = $2,
			    updated_at = now()
			where id = $1
		`, stackID, baseCommitID); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, guardAccount, targetRef, "stack_base_updated", stackID)
		}
		return nil
	})
}

func (s *ChangesetStore) SetStackStatus(ctx context.Context, stackID, stackStatus string) error {
	stackID = strings.TrimSpace(stackID)
	stackStatus = strings.TrimSpace(stackStatus)
	if stackID == "" || stackStatus == "" {
		return ErrInvalid
	}
	var guardAccount string
	if err := s.db.QueryRowContext(ctx, `select authoring_account from changeset_stacks where id = $1`, stackID).Scan(&guardAccount); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, guardAccount)
		if err != nil {
			return err
		}
		var targetRef, currentStatus string
		if err := tx.QueryRowContext(ctx, `select target_ref, status from changeset_stacks where id = $1 for update`, stackID).Scan(&targetRef, &currentStatus); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if stackStatus != "closed" {
			if err := s.globalFreeze.check("set_stack_status", targetRef, guardAccount, stackID); err != nil {
				return err
			}
		}
		if accountExists && normalizeTargetRef(targetRef) != authoritativeRef {
			return fmt.Errorf("%w: stack %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, stackID, targetRef, guardAccount, authoritativeRef)
		}
		if currentStatus == "closed" && stackStatus != "closed" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			update changeset_stacks
			set status = $2,
			    updated_at = now()
			where id = $1
		`, stackID, stackStatus); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, guardAccount, targetRef, "stack_status_updated", stackID)
		}
		return nil
	})
}

func (s *ChangesetStore) MoveStackEntry(ctx context.Context, req *corev1.MoveStackEntryRequest) (*corev1.ChangesetStack, error) {
	var guardAccount string
	if err := s.db.QueryRowContext(ctx, `select authoring_account from changeset_stacks where id = $1`, req.StackId).Scan(&guardAccount); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, guardAccount)
		if err != nil {
			return err
		}
		var targetRef string
		if err := tx.QueryRowContext(ctx, `select target_ref from changeset_stacks where id = $1 for update`, req.StackId).Scan(&targetRef); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := s.globalFreeze.check("move_stack_entry", targetRef, guardAccount, req.StackId); err != nil {
			return err
		}
		if accountExists && normalizeTargetRef(targetRef) != authoritativeRef {
			return fmt.Errorf("%w: stack %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, req.StackId, targetRef, guardAccount, authoritativeRef)
		}
		entry, status, err := lockStackEntryForMutationTx(ctx, tx, req.StackId, req.ChangesetId)
		if err != nil {
			return err
		}
		if status != "draft" {
			return ErrConflict
		}
		if err := reorderStackSiblingsTx(ctx, tx, req.StackId, entry.ParentChangesetID.String, entry.ChangesetID, req.SiblingOrder); err != nil {
			return err
		}
		if err := recomputeStackDisplayTx(ctx, tx, req.StackId); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `update changeset_stacks set updated_at = now() where id = $1`, req.StackId); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, guardAccount, targetRef, "stack_entry_moved", req.ChangesetId)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.GetStack(ctx, req.StackId)
}

func (s *ChangesetStore) ReparentStackEntry(ctx context.Context, req *corev1.ReparentStackEntryRequest) (*corev1.ChangesetStack, error) {
	sourceStackID := strings.TrimSpace(req.StackId)
	changesetID := strings.TrimSpace(req.ChangesetId)
	newParentID := strings.TrimSpace(req.NewParentChangesetId)
	var guardAccount string
	err := s.db.QueryRowContext(ctx, `select authoring_account from changeset_stacks where id = $1`, sourceStackID).Scan(&guardAccount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	resultStackID, err := inTx(ctx, s.db, func(tx *sql.Tx) (string, error) {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, guardAccount)
		if err != nil {
			return "", err
		}
		var hintedTargetStackID string
		if newParentID != "" {
			var parentStack sql.NullString
			err := tx.QueryRowContext(ctx, `select stack_id from changesets where id = $1`, newParentID).Scan(&parentStack)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if parentStack.Valid {
				hintedTargetStackID = strings.TrimSpace(parentStack.String)
			}
		}
		type stackMeta struct {
			ID        string
			SliceID   string
			TargetRef string
			Status    string
		}
		lockStack := func(id string) (stackMeta, error) {
			var m stackMeta
			err := tx.QueryRowContext(ctx, `
				select id, authoring_slice_id, target_ref, status
				from changeset_stacks
				where id = $1
				for update
			`, id).Scan(&m.ID, &m.SliceID, &m.TargetRef, &m.Status)
			if errors.Is(err, sql.ErrNoRows) {
				return stackMeta{}, ErrNotFound
			}
			return m, err
		}

		// Lock stacks in deterministic order when moving across stacks to avoid deadlocks.
		var sourceMeta, targetMeta stackMeta
		crossStackHint := hintedTargetStackID != "" && hintedTargetStackID != sourceStackID
		if crossStackHint {
			firstID, secondID := sourceStackID, hintedTargetStackID
			if firstID > secondID {
				firstID, secondID = secondID, firstID
			}
			firstMeta, err := lockStack(firstID)
			if err != nil {
				return "", err
			}
			secondMeta, err := lockStack(secondID)
			if err != nil {
				return "", err
			}
			if firstID == sourceStackID {
				sourceMeta, targetMeta = firstMeta, secondMeta
			} else {
				targetMeta, sourceMeta = firstMeta, secondMeta
			}
		} else {
			var err error
			sourceMeta, err = lockStack(sourceStackID)
			if err != nil {
				return "", err
			}
		}
		if err := s.globalFreeze.check("reparent_stack_entry", sourceMeta.TargetRef, guardAccount, sourceMeta.ID); err != nil {
			return "", err
		}
		if crossStackHint {
			if err := s.globalFreeze.check("reparent_stack_entry", targetMeta.TargetRef, guardAccount, targetMeta.ID); err != nil {
				return "", err
			}
		}
		if accountExists && normalizeTargetRef(sourceMeta.TargetRef) != authoritativeRef {
			return "", fmt.Errorf("%w: stack %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, sourceMeta.ID, sourceMeta.TargetRef, guardAccount, authoritativeRef)
		}

		entry, status, err := lockStackEntryForMutationTx(ctx, tx, sourceStackID, changesetID)
		if err != nil {
			return "", err
		}
		if status != "draft" {
			return "", ErrConflict
		}
		entries, err := stackEntriesForMutationTx(ctx, tx, sourceStackID)
		if err != nil {
			return "", err
		}
		newParentPatchsetID := strings.TrimSpace(req.NewParentPatchsetId)
		if newParentID == "" {
			newParentPatchsetID = ""
		} else if parent, ok := entries[newParentID]; ok && parent.ChangesetID != "" {
			// Same-stack reparent.
			if stackEntryHasAncestor(entries, newParentID, entry.ChangesetID) {
				return "", ErrConflict
			}
			var parentStatus string
			var parentCurrentPatchsetID sql.NullString
			err := tx.QueryRowContext(ctx, `
				select status, current_patchset_id
				from changesets
				where id = $1
				for update
			`, newParentID).Scan(&parentStatus, &parentCurrentPatchsetID)
			if errors.Is(err, sql.ErrNoRows) {
				return "", ErrNotFound
			}
			if err != nil {
				return "", err
			}
			if parentStatus == "abandoned" {
				return "", ErrConflict
			}
			if newParentPatchsetID == "" {
				newParentPatchsetID = parentCurrentPatchsetID.String
			}
			if !parentCurrentPatchsetID.Valid || newParentPatchsetID == "" || newParentPatchsetID != parentCurrentPatchsetID.String {
				return "", ErrConflict
			}
		} else {
			// Cross-stack reparent onto a parent in another open stack on the same slice.
			var parentStatus string
			var parentCurrentPatchsetID, parentStackID sql.NullString
			err := tx.QueryRowContext(ctx, `
				select status, current_patchset_id, stack_id
				from changesets
				where id = $1
				for update
			`, newParentID).Scan(&parentStatus, &parentCurrentPatchsetID, &parentStackID)
			if errors.Is(err, sql.ErrNoRows) {
				return "", ErrInvalid
			}
			if err != nil {
				return "", err
			}
			targetStackID := strings.TrimSpace(parentStackID.String)
			if !parentStackID.Valid || targetStackID == "" || targetStackID == sourceStackID {
				return "", ErrInvalid
			}
			if !crossStackHint || targetMeta.ID != targetStackID {
				targetMeta, err = lockStack(targetStackID)
				if err != nil {
					if errors.Is(err, ErrNotFound) {
						return "", ErrInvalid
					}
					return "", err
				}
			}
			if targetMeta.Status == "closed" {
				return "", fmt.Errorf("%w: target stack is closed", ErrConflict)
			}
			if targetMeta.SliceID != sourceMeta.SliceID || targetMeta.TargetRef != sourceMeta.TargetRef {
				return "", fmt.Errorf("%w: cannot reparent across different slices", ErrInvalid)
			}
			if parentStatus == "abandoned" || parentStatus == "submitted" {
				return "", ErrConflict
			}
			if newParentPatchsetID == "" {
				newParentPatchsetID = parentCurrentPatchsetID.String
			}
			if !parentCurrentPatchsetID.Valid || newParentPatchsetID == "" || newParentPatchsetID != parentCurrentPatchsetID.String {
				return "", ErrConflict
			}
			targetEntries, err := stackEntriesForMutationTx(ctx, tx, targetStackID)
			if err != nil {
				return "", err
			}
			if _, ok := targetEntries[newParentID]; !ok {
				return "", ErrInvalid
			}
			descendants := stackSubtreeChangesetIDs(entries, entry.ChangesetID)
			for _, id := range descendants {
				var descStatus string
				err := tx.QueryRowContext(ctx, `
					select status
					from changesets
					where id = $1
					for update
				`, id).Scan(&descStatus)
				if errors.Is(err, sql.ErrNoRows) {
					return "", ErrNotFound
				}
				if err != nil {
					return "", err
				}
				if descStatus != "draft" {
					return "", ErrConflict
				}
			}
			// Move the subtree into targetStackID using unique negative temporary
			// display_order and sibling_order values so unique constraints on
			// (stack_id, display_order) and (stack_id, parent_changeset_id, sibling_order)
			// are never violated before recomputation.
			for i, id := range descendants {
				tempDisplay := int64(-2000000 - i)
				if id == entry.ChangesetID {
					if _, err := tx.ExecContext(ctx, `
						update changeset_stack_entries
						set stack_id = $2,
						    parent_changeset_id = $4,
						    parent_patchset_id = $5,
						    sibling_order = -2000000,
						    display_order = $6,
						    state = 'needs_restack',
						    updated_at = now()
						where stack_id = $1 and changeset_id = $3
					`, sourceStackID, targetStackID, id, newParentID, newParentPatchsetID, tempDisplay); err != nil {
						return "", err
					}
					if _, err := tx.ExecContext(ctx, `
						update changesets
						set stack_id = $2,
						    parent_changeset_id = $4,
						    parent_patchset_id = $5,
						    base_kind = 'patchset',
						    sibling_order = -2000000,
						    updated_at = now()
						where stack_id = $1 and id = $3
					`, sourceStackID, targetStackID, id, newParentID, newParentPatchsetID); err != nil {
						return "", err
					}
				} else {
					if _, err := tx.ExecContext(ctx, `
						update changeset_stack_entries
						set stack_id = $2,
						    display_order = $4,
						    state = 'needs_restack',
						    updated_at = now()
						where stack_id = $1 and changeset_id = $3
					`, sourceStackID, targetStackID, id, tempDisplay); err != nil {
						return "", err
					}
					if _, err := tx.ExecContext(ctx, `
						update changesets
						set stack_id = $2,
						    updated_at = now()
						where stack_id = $1 and id = $3
					`, sourceStackID, targetStackID, id); err != nil {
						return "", err
					}
				}
			}
			if err := recomputeStackDisplayTx(ctx, tx, sourceStackID); err != nil {
				return "", err
			}
			if err := refreshStackRootAndActiveTx(ctx, tx, sourceStackID, ""); err != nil {
				return "", err
			}
			if err := refreshClosedStackStatusTx(ctx, tx, sourceStackID); err != nil {
				return "", err
			}
			if _, err := tx.ExecContext(ctx, `
				update changeset_stacks
				set status = 'closed',
				    updated_at = now()
				where id = $1
				  and not exists (
				    select 1 from changeset_stack_entries where stack_id = $1
				  )
			`, sourceStackID); err != nil {
				return "", err
			}
			if err := reorderStackSiblingsTx(ctx, tx, targetStackID, newParentID, entry.ChangesetID, req.SiblingOrder); err != nil {
				return "", err
			}
			if err := recomputeStackDisplayTx(ctx, tx, targetStackID); err != nil {
				return "", err
			}
			if err := refreshStackRootAndActiveTx(ctx, tx, targetStackID, entry.ChangesetID); err != nil {
				return "", err
			}
			if accountExists {
				if err := recordAccountMutationTx(ctx, tx, guardAccount, sourceMeta.TargetRef, "stack_entry_reparented", entry.ChangesetID); err != nil {
					return "", err
				}
			}
			return targetStackID, nil
		}

		if _, err := tx.ExecContext(ctx, `
			update changeset_stack_entries
			set parent_changeset_id = $3,
			    parent_patchset_id = $4,
			    sibling_order = -1,
			    state = 'needs_restack',
			    updated_at = now()
			where stack_id = $1 and changeset_id = $2
		`, sourceStackID, entry.ChangesetID, nullString(newParentID), nullString(newParentPatchsetID)); err != nil {
			return "", err
		}
		baseKind := "patchset"
		if newParentID == "" {
			baseKind = "commit"
		}
		if _, err := tx.ExecContext(ctx, `
			update changesets
			set parent_changeset_id = $3,
			    parent_patchset_id = $4,
			    base_kind = $5,
			    sibling_order = -1,
			    updated_at = now()
			where stack_id = $1 and id = $2
		`, sourceStackID, entry.ChangesetID, nullString(newParentID), nullString(newParentPatchsetID), baseKind); err != nil {
			return "", err
		}
		if err := markSubtreeNeedsRestackTx(ctx, tx, sourceStackID, entry.ChangesetID); err != nil {
			return "", err
		}
		if err := reorderStackSiblingsTx(ctx, tx, sourceStackID, newParentID, entry.ChangesetID, req.SiblingOrder); err != nil {
			return "", err
		}
		if err := recomputeStackDisplayTx(ctx, tx, sourceStackID); err != nil {
			return "", err
		}
		if err := refreshStackRootAndActiveTx(ctx, tx, sourceStackID, entry.ChangesetID); err != nil {
			return "", err
		}
		if accountExists {
			if err := recordAccountMutationTx(ctx, tx, guardAccount, sourceMeta.TargetRef, "stack_entry_reparented", entry.ChangesetID); err != nil {
				return "", err
			}
		}
		return sourceStackID, nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetStack(ctx, resultStackID)
}

func (s *ChangesetStore) DetachStackEntry(ctx context.Context, subjectID string, req *corev1.DetachStackEntryRequest) (*corev1.DetachStackEntryResponse, error) {
	sourceID := strings.TrimSpace(req.StackId)
	changesetID := strings.TrimSpace(req.ChangesetId)
	var guardAccount string
	err := s.db.QueryRowContext(ctx, `select authoring_account from changeset_stacks where id = $1`, sourceID).Scan(&guardAccount)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	detachedID, err := inTx(ctx, s.db, func(tx *sql.Tx) (string, error) {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, guardAccount)
		if err != nil {
			return "", err
		}
		var source struct {
			ID          string
			Account     string
			Slice       string
			SliceID     string
			TargetRef   string
			BaseCommit  string
			Title       string
			CreatedBy   string
			ActiveEntry sql.NullString
			RootEntry   sql.NullString
		}
		err = tx.QueryRowContext(ctx, `
			select id, authoring_account, authoring_slice, authoring_slice_id,
			       target_ref, base_commit_id, title, created_by,
			       active_entry_changeset_id, root_entry_changeset_id
			from changeset_stacks
			where id = $1
			for update
		`, sourceID).Scan(&source.ID, &source.Account, &source.Slice, &source.SliceID,
			&source.TargetRef, &source.BaseCommit, &source.Title, &source.CreatedBy,
			&source.ActiveEntry, &source.RootEntry)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		if err != nil {
			return "", err
		}
		if err := s.globalFreeze.check("detach_stack_entry", source.TargetRef, source.Account, source.ID); err != nil {
			return "", err
		}
		if accountExists && normalizeTargetRef(source.TargetRef) != authoritativeRef {
			return "", fmt.Errorf("%w: stack %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, source.ID, source.TargetRef, source.Account, authoritativeRef)
		}
		entries, err := stackEntriesForMutationTx(ctx, tx, sourceID)
		if err != nil {
			return "", err
		}
		entry, ok := entries[changesetID]
		if !ok {
			return "", ErrNotFound
		}
		descendants := stackSubtreeChangesetIDs(entries, changesetID)
		if !entry.ParentChangesetID.Valid {
			var closedOtherCount int
			inSQL, inArgs := inClauseStrings(2, descendants)
			qArgs := append([]any{sourceID}, inArgs...)
			if err := tx.QueryRowContext(ctx, `
				select count(*)
				from changeset_stack_entries e
				join changesets c on c.id = e.changeset_id
				where e.stack_id = $1
				  and e.changeset_id not in (`+inSQL+`)
				  and c.status in ('submitted', 'abandoned')
			`, qArgs...).Scan(&closedOtherCount); err != nil {
				return "", err
			}
			if closedOtherCount == 0 {
				return "", ErrInvalid
			}
		}
		selectedTitle := ""
		for _, id := range descendants {
			var status, title string
			err := tx.QueryRowContext(ctx, `
				select status, title
				from changesets
				where id = $1
				for update
			`, id).Scan(&status, &title)
			if errors.Is(err, sql.ErrNoRows) {
				return "", ErrNotFound
			}
			if err != nil {
				return "", err
			}
			if status != "draft" {
				return "", ErrConflict
			}
			if id == changesetID {
				selectedTitle = title
			}
		}
		detachedID, err := objectid.RandomID("stk")
		if err != nil {
			return "", err
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			title = strings.TrimSpace(selectedTitle)
		}
		if title == "" {
			title = strings.TrimSpace(source.Title)
		}
		if title == "" {
			title = "Detached stack"
		}
		createdBy := strings.TrimSpace(subjectID)
		if createdBy == "" {
			createdBy = source.CreatedBy
		}
		if _, err := tx.ExecContext(ctx, `
			insert into changeset_stacks(
				id, authoring_account, authoring_slice, authoring_slice_id,
				target_ref, base_commit_id, title, status,
				active_entry_changeset_id, root_entry_changeset_id,
				created_by, created_at, updated_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, 'open', $8, $8, $9, now(), now())
		`, detachedID, source.Account, source.Slice, source.SliceID, source.TargetRef,
			source.BaseCommit, title, changesetID, createdBy); err != nil {
			return "", err
		}
		for _, id := range descendants {
			if _, err := tx.ExecContext(ctx, `
				update changeset_stack_entries
				set stack_id = $2,
				    state = 'needs_restack',
				    updated_at = now()
				where stack_id = $1 and changeset_id = $3
			`, sourceID, detachedID, id); err != nil {
				return "", err
			}
			if _, err := tx.ExecContext(ctx, `
				update changesets
				set stack_id = $2,
				    updated_at = now()
				where stack_id = $1 and id = $3
			`, sourceID, detachedID, id); err != nil {
				return "", err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			update changeset_stack_entries
			set parent_changeset_id = null,
			    parent_patchset_id = null,
			    sibling_order = 1,
			    updated_at = now()
			where stack_id = $1 and changeset_id = $2
		`, detachedID, changesetID); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `
			update changesets
			set parent_changeset_id = null,
			    parent_patchset_id = null,
			    base_kind = 'commit',
			    sibling_order = 1,
			    updated_at = now()
			where stack_id = $1 and id = $2
		`, detachedID, changesetID); err != nil {
			return "", err
		}
		if err := recomputeStackDisplayTx(ctx, tx, sourceID); err != nil {
			return "", err
		}
		if err := refreshStackRootAndActiveTx(ctx, tx, sourceID, ""); err != nil {
			return "", err
		}
		if err := refreshClosedStackStatusTx(ctx, tx, sourceID); err != nil {
			return "", err
		}
		if err := recomputeStackDisplayTx(ctx, tx, detachedID); err != nil {
			return "", err
		}
		if accountExists {
			if err := recordAccountMutationTx(ctx, tx, guardAccount, source.TargetRef, "stack_entry_detached", detachedID); err != nil {
				return "", err
			}
		}
		return detachedID, nil
	})
	if err != nil {
		return nil, err
	}
	sourceStack, err := s.GetStack(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	detachedStack, err := s.GetStack(ctx, detachedID)
	if err != nil {
		return nil, err
	}
	return &corev1.DetachStackEntryResponse{SourceStack: sourceStack, DetachedStack: detachedStack}, nil
}
