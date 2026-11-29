package postgres

import (
	"context"
	"database/sql"
	"strings"
)

// advanceSubmittedStackChildrenTx promotes direct open children of newly
// published changesets to root entries in their stack and updates stack base,
// root, and active entry pointers so remaining open changesets can restack
// cleanly onto the landed commit without manual detaching.
func advanceSubmittedStackChildrenTx(ctx context.Context, tx *sql.Tx, rows []submittedChangesetUpdate) error {
	for _, row := range rows {
		stackID := strings.TrimSpace(row.StackID)
		if stackID == "" {
			continue
		}
		if err := advanceSingleSubmittedStackEntryTx(ctx, tx, stackID, row.ChangesetID, row.CommitID); err != nil {
			return err
		}
	}
	return nil
}

func advanceSingleSubmittedStackEntryTx(ctx context.Context, tx *sql.Tx, stackID, submittedChangesetID, landedCommitID string) error {
	var activeEntryID, rootEntryID sql.NullString
	if err := tx.QueryRowContext(ctx, `
		select active_entry_changeset_id, root_entry_changeset_id
		from changeset_stacks
		where id = $1
		for update
	`, stackID).Scan(&activeEntryID, &rootEntryID); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}

	openChildIDs, err := querySlice(ctx, tx, func(rows *sql.Rows) (string, error) {
		var id string
		err := rows.Scan(&id)
		return id, err
	}, `
		select e.changeset_id
		from changeset_stack_entries e
		join changesets c on c.id = e.changeset_id
		where e.stack_id = $1
		  and e.parent_changeset_id = $2
		  and c.status not in ('submitted', 'abandoned')
		order by e.sibling_order, e.changeset_id
		for update of e, c
	`, stackID, submittedChangesetID)
	if err != nil {
		return err
	}

	var openCount int
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from changeset_stack_entries e
		join changesets c on c.id = e.changeset_id
		where e.stack_id = $1
		  and c.status not in ('submitted', 'abandoned')
	`, stackID).Scan(&openCount); err != nil {
		return err
	}
	if openCount == 0 && len(openChildIDs) == 0 {
		return nil
	}

	for _, childID := range openChildIDs {
		if _, err := tx.ExecContext(ctx, `
			update changeset_stack_entries
			set parent_changeset_id = null,
			    parent_patchset_id = null,
			    sibling_order = -1,
			    state = 'needs_restack',
			    updated_at = now()
			where stack_id = $1 and changeset_id = $2
		`, stackID, childID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			update changesets
			set parent_changeset_id = null,
			    parent_patchset_id = null,
			    base_kind = 'commit',
			    sibling_order = -1,
			    updated_at = now()
			where stack_id = $1 and id = $2
		`, stackID, childID); err != nil {
			return err
		}
		if err := markSubtreeNeedsRestackTx(ctx, tx, stackID, childID); err != nil {
			return err
		}
		if err := reorderStackSiblingsTx(ctx, tx, stackID, "", childID, 0); err != nil {
			return err
		}
	}

	if len(openChildIDs) > 0 {
		if err := recomputeStackDisplayTx(ctx, tx, stackID); err != nil {
			return err
		}
	}

	if strings.TrimSpace(landedCommitID) != "" && openCount > 0 {
		if _, err := tx.ExecContext(ctx, `
			update changeset_stacks
			set base_commit_id = $2,
			    updated_at = now()
			where id = $1
		`, stackID, strings.TrimSpace(landedCommitID)); err != nil {
			return err
		}
	}

	preferredActive := ""
	if activeEntryID.Valid && activeEntryID.String == submittedChangesetID && len(openChildIDs) > 0 {
		preferredActive = openChildIDs[0]
	}
	return refreshStackRootAndActiveTx(ctx, tx, stackID, preferredActive)
}

// refreshStackRootAndActiveTx keeps root_entry_changeset_id pointed at the
// first open root entry (when any open root exists) and advances
// active_entry_changeset_id if the previous active entry closed.
func refreshStackRootAndActiveTx(ctx context.Context, tx *sql.Tx, stackID, preferredActiveID string) error {
	if strings.TrimSpace(stackID) == "" {
		return nil
	}
	var currentRoot, currentActive sql.NullString
	if err := tx.QueryRowContext(ctx, `
		select root_entry_changeset_id, active_entry_changeset_id
		from changeset_stacks
		where id = $1
		for update
	`, stackID).Scan(&currentRoot, &currentActive); err != nil {
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}

	var firstOpenRoot sql.NullString
	if err := tx.QueryRowContext(ctx, `
		select e.changeset_id
		from changeset_stack_entries e
		join changesets c on c.id = e.changeset_id
		where e.stack_id = $1
		  and e.parent_changeset_id is null
		  and c.status not in ('submitted', 'abandoned')
		order by e.sibling_order, e.display_order, e.changeset_id
		limit 1
	`, stackID).Scan(&firstOpenRoot); err != nil && err != sql.ErrNoRows {
		return err
	}
	nextRoot := currentRoot
	if nextRoot.Valid {
		var inStack bool
		if err := tx.QueryRowContext(ctx, `
			select exists(select 1 from changeset_stack_entries where stack_id = $1 and changeset_id = $2)
		`, stackID, nextRoot.String).Scan(&inStack); err != nil {
			return err
		}
		if !inStack {
			nextRoot = sql.NullString{}
		}
	}
	if firstOpenRoot.Valid {
		nextRoot = firstOpenRoot
	} else {
		var anyRoot sql.NullString
		if err := tx.QueryRowContext(ctx, `
			select e.changeset_id
			from changeset_stack_entries e
			where e.stack_id = $1
			  and e.parent_changeset_id is null
			order by e.sibling_order, e.display_order, e.changeset_id
			limit 1
		`, stackID).Scan(&anyRoot); err != nil && err != sql.ErrNoRows {
			return err
		}
		if !nextRoot.Valid && anyRoot.Valid {
			nextRoot = anyRoot
		}
	}

	nextActive := currentActive
	if nextActive.Valid {
		var inStack bool
		if err := tx.QueryRowContext(ctx, `
			select exists(select 1 from changeset_stack_entries where stack_id = $1 and changeset_id = $2)
		`, stackID, nextActive.String).Scan(&inStack); err != nil {
			return err
		}
		if !inStack {
			nextActive = nextRoot
		}
	}
	if strings.TrimSpace(preferredActiveID) != "" {
		nextActive = sql.NullString{String: strings.TrimSpace(preferredActiveID), Valid: true}
	} else if currentActive.Valid {
		var activeStatus string
		err := tx.QueryRowContext(ctx, `select status from changesets where id = $1`, currentActive.String).Scan(&activeStatus)
		if err == nil && (activeStatus == "submitted" || activeStatus == "abandoned") {
			var firstOpen sql.NullString
			if scanErr := tx.QueryRowContext(ctx, `
				select e.changeset_id
				from changeset_stack_entries e
				join changesets c on c.id = e.changeset_id
				where e.stack_id = $1
				  and c.status not in ('submitted', 'abandoned')
				order by e.display_order, e.changeset_id
				limit 1
			`, stackID).Scan(&firstOpen); scanErr != nil && scanErr != sql.ErrNoRows {
				return scanErr
			}
			if firstOpen.Valid {
				nextActive = firstOpen
			}
		}
	}

	_, err := tx.ExecContext(ctx, `
		update changeset_stacks
		set root_entry_changeset_id = $2,
		    active_entry_changeset_id = $3,
		    updated_at = now()
		where id = $1
	`, stackID, nextRoot, nextActive)
	return err
}
