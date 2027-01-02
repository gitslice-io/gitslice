package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

type ChangesetStore struct {
	db                *sql.DB
	readPool          *sql.DB
	publishDB         *sql.DB
	trees             *treestore.Store
	objects           objectstore.Store
	repository        *RepositoryStore
	slices            *SliceStore
	leases            storage.LeaseCoordinator
	globalFreeze      *globalRefFreezeState
	onPendingPublish  func()
	onPublishReverted func(changesetIDs []string)
	numberAlloc       sliceNumberAllocator
}

// SetLeaseCoordinator overrides the LeaseCoordinator used by direct ref
// publishers such as PublishGitImportBatch.
func (s *ChangesetStore) SetLeaseCoordinator(coord storage.LeaseCoordinator) {
	s.leases = coord
}

func (s *ChangesetStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	if s.slices != nil && s.slices.readPool != nil {
		return s.slices.readPool
	}
	if s.repository != nil && s.repository.readPool != nil {
		return s.repository.readPool
	}
	return s.db
}

func (s *ChangesetStore) pubDB() *sql.DB {
	if s.publishDB != nil {
		return s.publishDB
	}
	return s.db
}

func (s *ChangesetStore) Create(ctx context.Context, subjectID string, req *corev1.CreateChangesetRequest) (*corev1.Changeset, error) {
	if req.AuthoringSlice == nil {
		return nil, fmt.Errorf("authoring slice is required")
	}
	targetRef := normalizeTargetRef(req.TargetRef)
	if err := s.globalFreeze.check("create_changeset", targetRef, req.AuthoringSlice.Account, ""); err != nil {
		return nil, err
	}
	// One-line title, the rest of a message in the description, whoever calls.
	title, description := storage.NormalizeChangesetText(req.Title, req.Description)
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
	id, err := objectid.RandomID("cs")
	if err != nil {
		return nil, err
	}
	// Resolve actor attribution before allocating a changeset number so
	// read-only lookups never delay batch allocation.
	attr := resolveAttributionQuery(ctx, s.db, subjectID)
	number, err := s.numberAlloc.Allocate(ctx, s.db, slice.Id)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	const insertChangesetSQL = `
		insert into changesets(
			id, number, authoring_account, authoring_slice, authoring_slice_id, author_subject_id,
			target_ref, base_commit_id, title, description, status, affected_paths,
			current_patchset_number, created_at, updated_at,
			acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'draft', $11, 0, $12, $12, $13, $14, $15, $16, $17)
	`
	if req.StackId == "" {
		// Guard non-stacked creation inside a transaction locking accounts first
		// so concurrent account-ref migrations cannot miss newly created drafts.
		if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
			accountExists, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, s.db, req.AuthoringSlice.Account, targetRef)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, insertChangesetSQL,
				id, number, req.AuthoringSlice.Account, req.AuthoringSlice.Slice, slice.Id, subjectID,
				targetRef, baseCommitID, title, description, jsonVal([]string{}), now,
				attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
			); err != nil {
				return err
			}
			if accountExists {
				return recordAccountMutationTx(ctx, tx, req.AuthoringSlice.Account, targetRef, "changeset_created", id)
			}
			return nil
		}); err != nil {
			return nil, err
		}
		createdAttr := attr
		if createdAttr.ActingSubjectID == "" {
			createdAttr.ActingSubjectID = subjectID
		}
		cs := &corev1.Changeset{
			Id:                 id,
			Number:             number,
			AuthoringSlice:     &corev1.SliceRef{Account: req.AuthoringSlice.Account, Slice: req.AuthoringSlice.Slice},
			Author:             subjectID,
			TargetRef:          targetRef,
			BaseCommitId:       baseCommitID,
			Title:              title,
			Description:        description,
			Status:             "draft",
			AffectedPaths:      []string{},
			BaseKind:           "commit",
			Attribution:        createdAttr.ToProto(),
			SubmitRequirements: &corev1.SubmitRequirements{},
			CreatedAt:          formatTime(now),
			UpdatedAt:          formatTime(now),
		}
		storage.PopulateChangesetHandles(cs)
		return cs, nil
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		accountExists, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, s.db, req.AuthoringSlice.Account, targetRef)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, insertChangesetSQL,
			id, number, req.AuthoringSlice.Account, req.AuthoringSlice.Slice, slice.Id, subjectID,
			targetRef, baseCommitID, title, description, jsonVal([]string{}), now,
			attr.ActingSubjectID, attr.ControllerSubjectID, attr.KeyID, attr.DaemonID, attr.ConversationID,
		); err != nil {
			return err
		}
		if err := attachStackEntryTx(ctx, tx, id, req.StackId, req.ParentChangesetId, req.ParentPatchsetId); err != nil {
			return err
		}
		if accountExists {
			return recordAccountMutationTx(ctx, tx, req.AuthoringSlice.Account, targetRef, "changeset_created", id)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, id)
}

func (s *ChangesetStore) Get(ctx context.Context, changesetID string) (*corev1.Changeset, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	items, err := s.getManyByIDs(ctx, []string{changesetID})
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, ErrNotFound
	}
	return items[0], nil
}

// AuthoringSlicesByIDs resolves authoring slices for canonical changeset IDs
// directly from the changesets table without hydrating patchsets, offloaded
// object-store payloads, conversation summaries, or approvals.
func (s *ChangesetStore) AuthoringSlicesByIDs(ctx context.Context, changesetIDs []string) (map[string]*corev1.SliceRef, error) {
	ids := dedupeNonEmptyStrings(changesetIDs)
	out := make(map[string]*corev1.SliceRef, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	if err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := s.db.QueryContext(ctx, `
			select id, authoring_account, authoring_slice
			from changesets
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, account, slice string
			if err := rows.Scan(&id, &account, &slice); err != nil {
				return err
			}
			if account != "" && slice != "" {
				out[id] = &corev1.SliceRef{Account: account, Slice: slice}
			} else {
				out[id] = nil
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// GetForDiff loads a changeset for DiffChangeset while hydrating offloaded
// object-store patchset payloads only for the patchsets needed by fromSelector
// and toSelector (skipping approvals, conversation summaries, and unrelated
// patchsets).
func (s *ChangesetStore) GetForDiff(ctx context.Context, changesetID, fromSelector, toSelector string) (*corev1.Changeset, error) {
	db := s.readDB()
	changesetID, err := s.resolveChangesetSelectorWith(ctx, db, changesetID)
	if err != nil {
		return nil, err
	}
	d := dialectForDB(db)
	row := db.QueryRowContext(ctx, `
		select `+changesetRowColumnsFor(d)+`, null
		from changesets c
		left join pending_publish p on p.changeset_id = c.id and p.status <> 'failed'
		where c.id = $1
	`, changesetID)
	cs, _, _, err := scanChangesetRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if isMySQLDialect(d) {
		collabsByCS, err := s.listCollaboratorsForChangesetsWith(ctx, db, []string{cs.Id})
		if err != nil {
			return nil, err
		}
		if collabs := collabsByCS[cs.Id]; len(collabs) > 0 {
			cs.Collaborators = collabs
		}
	}
	if cs.CurrentPatchsetNumber > 0 || cs.CurrentPatchsetId != "" {
		scanned, err := s.scanPatchsetsForChangesetWith(ctx, db, cs.Id)
		if err != nil {
			return nil, err
		}
		hydrateIdx := selectDiffPatchsetIndexes(cs, scanned, fromSelector, toSelector)
		cs.Patchsets = make([]*corev1.Patchset, len(scanned))
		for i, item := range scanned {
			if _, needed := hydrateIdx[i]; needed {
				if err := hydratePatchsetPayloadForDiff(ctx, s.objects, item.patchset, item.payloadKey); err != nil {
					return nil, err
				}
			} else {
				// Drop non-diff SQL JSONB slices on unselected patchsets too.
				item.patchset.Coverage = nil
				item.patchset.PathBases = nil
				item.patchset.ReadSet = nil
				item.patchset.WriteSet = nil
				item.patchset.Conflicts = nil
			}
			cs.Patchsets[i] = item.patchset
		}
	}
	storage.PopulateChangesetHandles(cs)
	if current := currentPatchset(cs); current != nil {
		cs.SubmitRequirements = current.SubmitRequirements
	} else {
		cs.SubmitRequirements = &corev1.SubmitRequirements{}
	}
	return cs, nil
}

func selectDiffPatchsetIndexes(cs *corev1.Changeset, scanned []scannedPatchset, fromSelector, toSelector string) map[int]struct{} {
	needed := map[int]struct{}{}
	if len(scanned) == 0 {
		return needed
	}
	matchSelector := func(raw string) (idx int, useBase bool, ok bool) {
		trimmed := strings.TrimSpace(raw)
		if strings.HasPrefix(trimmed, "base:") {
			useBase = true
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "base:"))
			if trimmed == "" {
				return -1, true, false
			}
		}
		if trimmed == "" {
			if cs.CurrentPatchsetId == "" {
				return len(scanned) - 1, useBase, true
			}
			trimmed = cs.CurrentPatchsetId
		}
		if n, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			for i, item := range scanned {
				if item.patchset.Number == n {
					return i, useBase, true
				}
			}
			return -1, useBase, false
		}
		if dot := strings.LastIndex(trimmed, "."); dot > 0 && dot < len(trimmed)-1 {
			if n, err := strconv.ParseInt(trimmed[dot+1:], 10, 64); err == nil && n > 0 {
				for i, item := range scanned {
					if item.patchset.Number == n {
						return i, useBase, true
					}
				}
			}
		}
		for i, item := range scanned {
			if item.patchset.Id == trimmed {
				return i, useBase, true
			}
		}
		return -1, useBase, false
	}

	toIdx, toUseBase, toOK := matchSelector(toSelector)
	if toOK {
		needed[toIdx] = struct{}{}
	}
	if strings.TrimSpace(fromSelector) != "" {
		if fromIdx, _, fromOK := matchSelector(fromSelector); fromOK {
			needed[fromIdx] = struct{}{}
		}
	} else if toOK && toUseBase {
		// Mirror firstChangesetPatchset(cs) when diffing base:<to> without explicit from.
		firstIdx := 0
		for i := 1; i < len(scanned); i++ {
			if scanned[i].patchset.Number < scanned[firstIdx].patchset.Number {
				firstIdx = i
			}
		}
		needed[firstIdx] = struct{}{}
	}
	return needed
}

// changesetRowColumnsFor returns a changeset's own fields, read with the
// pending_publish row joined as p. scanChangesetRow reads them, plus one more
// column: the current patchset's submit requirements (or null).
func changesetRowColumnsFor(d sqldb.Dialect) string {
	collabExpr := `coalesce((select json_agg(cc.subject_id order by cc.created_at asc, cc.subject_id asc) from changeset_collaborators cc where cc.changeset_id = c.id), '[]'::json)`
	reqRevExpr := `coalesce(c.requested_reviewers::text, '[]')`
	if isMySQLDialect(d) {
		collabExpr = `'[]'`
		reqRevExpr = `coalesce(cast(c.requested_reviewers as char), '[]')`
	}
	return `c.id, c.authoring_account, c.authoring_slice, c.author_subject_id, coalesce(c.original_author_subject_id, ''), c.target_ref,
			       c.base_commit_id, c.title, coalesce(c.description, ''), c.status, c.affected_paths,
			       coalesce(c.current_patchset_number, 0), c.current_patchset_id,
			       c.commit_id, p.id, c.number, coalesce(c.submit_blocked_reason, ''),
			       c.stack_id, c.stack_order, c.parent_changeset_id, c.parent_patchset_id,
			       case when c.parent_changeset_id is null then 'commit' else 'patchset' end,
			       c.stack_depth, c.sibling_order,
			       c.acting_subject_id, c.controller_subject_id, c.key_id, c.daemon_id, c.conversation_id,
			       c.submitted_by_subject_id, c.submitted_controller_subject_id, c.submitted_key_id, c.submitted_daemon_id, c.submitted_conversation_id,
			       c.created_at, c.updated_at,
			       ` + collabExpr + `,
			       exists (select 1 from approvals a where a.changeset_id = c.id),
			       c.waiting_on, ` + reqRevExpr
}

func scanChangesetRow(row scanner) (*corev1.Changeset, []byte, bool, error) {
	var cs corev1.Changeset
	var account, slice, currentPatchsetID, commitID, pendingPublishID sql.NullString
	var stackID, parentChangesetID, parentPatchsetID sql.NullString
	var stackOrder, stackDepth, siblingOrder sql.NullInt64
	var collaboratorsJSON, requestedReviewersJSON, submitRequirementsJSON []byte
	var createdAt, updatedAt sql.NullTime
	var hasApprovals bool
	var createdAttr, submittedAttr storage.ActorAttribution
	if err := row.Scan(&cs.Id, &account, &slice, &cs.Author, &cs.OriginalAuthor, &cs.TargetRef,
		&cs.BaseCommitId, &cs.Title, &cs.Description, &cs.Status, jsonCol(&cs.AffectedPaths),
		&cs.CurrentPatchsetNumber, &currentPatchsetID, &commitID, &pendingPublishID, &cs.Number, &cs.SubmitBlockedReason,
		&stackID, &stackOrder, &parentChangesetID, &parentPatchsetID, &cs.BaseKind, &stackDepth, &siblingOrder,
		&createdAttr.ActingSubjectID, &createdAttr.ControllerSubjectID, &createdAttr.KeyID, &createdAttr.DaemonID, &createdAttr.ConversationID,
		&submittedAttr.ActingSubjectID, &submittedAttr.ControllerSubjectID, &submittedAttr.KeyID, &submittedAttr.DaemonID, &submittedAttr.ConversationID,
		&createdAt, &updatedAt,
		&collaboratorsJSON, &hasApprovals,
		&cs.WaitingOn, &requestedReviewersJSON,
		&submitRequirementsJSON); err != nil {
		return nil, nil, false, err
	}
	if createdAt.Valid {
		cs.CreatedAt = formatTime(createdAt.Time)
	}
	if updatedAt.Valid {
		cs.UpdatedAt = formatTime(updatedAt.Time)
	}
	if len(collaboratorsJSON) > 0 {
		var collabs []string
		if err := decodeJSON(collaboratorsJSON, &collabs); err != nil {
			return nil, nil, false, err
		}
		if len(collabs) > 0 {
			cs.Collaborators = collabs
		}
	}
	if len(requestedReviewersJSON) > 0 {
		var reviewers []string
		if err := decodeJSON(requestedReviewersJSON, &reviewers); err == nil && len(reviewers) > 0 {
			cs.RequestedReviewers = reviewers
		}
	}
	if createdAttr.ActingSubjectID == "" && cs.OriginalAuthor != "" {
		createdAttr.ActingSubjectID = cs.OriginalAuthor
	} else if createdAttr.ActingSubjectID == "" {
		createdAttr.ActingSubjectID = cs.Author
	}
	cs.Attribution = createdAttr.ToProto()
	cs.SubmittedAttribution = submittedAttr.ToProto()
	if account.Valid || slice.Valid {
		cs.AuthoringSlice = &corev1.SliceRef{Account: account.String, Slice: slice.String}
	}
	cs.CurrentPatchsetId = currentPatchsetID.String
	cs.CommitId = commitID.String
	cs.PendingPublishId = pendingPublishID.String
	cs.StackId = stackID.String
	cs.StackOrder = stackOrder.Int64
	cs.ParentChangesetId = parentChangesetID.String
	cs.ParentPatchsetId = parentPatchsetID.String
	cs.StackDepth = stackDepth.Int64
	cs.SiblingOrder = siblingOrder.Int64
	return &cs, submitRequirementsJSON, hasApprovals, nil
}

// listSummaries reads changesets without their patchsets, in one query, in the
// order of ids. Submit requirements come from each current patchset.
func (s *ChangesetStore) listSummaries(ctx context.Context, ids []string) ([]*corev1.Changeset, error) {
	if len(ids) == 0 {
		return []*corev1.Changeset{}, nil
	}
	db := s.readDB()
	d := dialectForDB(db)
	byID := map[string]*corev1.Changeset{}
	approvalCSIDs := make([]string, 0)
	if err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := db.QueryContext(ctx, `
			select `+changesetRowColumnsFor(d)+`, cp.submit_requirements
			from changesets c
			left join pending_publish p on p.changeset_id = c.id and p.status <> 'failed'
			left join patchsets cp on cp.id = c.current_patchset_id
			where c.id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			cs, requirementsJSON, hasApprovals, err := scanChangesetRow(rows)
			if err != nil {
				return err
			}
			cs.SubmitRequirements = &corev1.SubmitRequirements{}
			if len(requirementsJSON) > 0 {
				if err := decodeJSON(requirementsJSON, &cs.SubmitRequirements); err != nil {
					return err
				}
			}
			storage.PopulateChangesetHandles(cs)
			byID[cs.Id] = cs
			if hasApprovals {
				approvalCSIDs = append(approvalCSIDs, cs.Id)
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	if len(approvalCSIDs) > 0 {
		approvalsByCS, err := s.listApprovalsForChangesets(ctx, approvalCSIDs)
		if err != nil {
			return nil, err
		}
		for id, apps := range approvalsByCS {
			if cs := byID[id]; cs != nil && len(apps) > 0 {
				cs.Approvals = apps
			}
		}
	}
	if isMySQLDialect(d) {
		collabsByCS, err := s.listCollaboratorsForChangesetsWith(ctx, db, ids)
		if err != nil {
			return nil, err
		}
		for id, collabs := range collabsByCS {
			if cs := byID[id]; cs != nil && len(collabs) > 0 {
				cs.Collaborators = collabs
			}
		}
	}
	out := make([]*corev1.Changeset, 0, len(ids))
	for _, id := range ids {
		if cs := byID[id]; cs != nil {
			out = append(out, cs)
		}
	}
	return out, nil
}

// List pages through changesets, most recently updated first. A page asks for
// one more than it returns, to know whether another follows; the token it
// hands back is the last returned changeset's (updated_at, id), so a changeset
// updated between two requests moves to the front without shifting the rest.
func (s *ChangesetStore) List(ctx context.Context, filter storage.ChangesetListFilter) ([]*corev1.Changeset, string, error) {
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var where []string
	var args []any
	arg := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	if filter.Slice != nil {
		where = append(where, "authoring_account = "+arg(filter.Slice.Account)+" and authoring_slice = "+arg(filter.Slice.Slice))
	}
	if len(filter.Slices) > 0 {
		if clause := sliceRefsWhereClause(filter.Slices, arg); clause != "" {
			where = append(where, clause)
		}
	}
	if len(filter.Statuses) > 0 {
		statusPlaceholders := make([]string, len(filter.Statuses))
		for i, st := range filter.Statuses {
			statusPlaceholders[i] = arg(st)
		}
		where = append(where, "status in ("+strings.Join(statusPlaceholders, ", ")+")")
	}
	if filter.FilterAuthor {
		where = append(where, "author_subject_id = "+arg(filter.AuthorSubjectID))
	}
	if query := strings.TrimSpace(filter.Query); query != "" {
		// position() rather than like, so a % or _ in the title text means itself.
		idPrefix := "cs_" + strings.TrimPrefix(strings.ToLower(query), "cs_")
		where = append(where, "(position("+arg(strings.ToLower(query))+" in lower(title)) > 0 or id like "+arg(escapeLikePrefix(idPrefix)+"%")+" escape '\\')")
	}
	if filter.PageToken != "" {
		updatedAt, id, err := decodeChangesetPageToken(filter.PageToken)
		if err != nil {
			return nil, "", err
		}
		where = append(where, "(updated_at, id) < ("+arg(updatedAt)+", "+arg(id)+")")
	}
	query := "select id, updated_at from changesets"
	if len(where) > 0 {
		query += " where " + strings.Join(where, " and ")
	}
	query += " order by updated_at desc, id desc limit " + arg(limit+1)
	db := s.readDB()
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var ids []string
	var updated []time.Time
	for rows.Next() {
		var id string
		var updatedAt time.Time
		if err := rows.Scan(&id, &updatedAt); err != nil {
			return nil, "", err
		}
		ids = append(ids, id)
		updated = append(updated, updatedAt)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	nextToken := ""
	if len(ids) > limit {
		ids, updated = ids[:limit], updated[:limit]
		nextToken = encodeChangesetPageToken(updated[limit-1], ids[limit-1])
	}
	if filter.Summary {
		out, err := s.listSummaries(ctx, ids)
		return out, nextToken, err
	}
	out, err := s.getManyByIDsWith(ctx, db, ids)
	return out, nextToken, err
}

func sliceRefsWhereClause(refs []*corev1.SliceRef, arg func(any) string) string {
	byAccount := make(map[string][]string)
	seen := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		if ref == nil {
			continue
		}
		account := strings.TrimSpace(ref.Account)
		sliceName := strings.TrimSpace(ref.Slice)
		if account == "" || sliceName == "" {
			continue
		}
		key := account + "\x00" + sliceName
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		byAccount[account] = append(byAccount[account], sliceName)
	}
	if len(byAccount) == 0 {
		return "1 = 0"
	}
	accounts := make([]string, 0, len(byAccount))
	for account := range byAccount {
		accounts = append(accounts, account)
	}
	sort.Strings(accounts)
	clauses := make([]string, 0, len(accounts))
	for _, account := range accounts {
		acctPlaceholder := arg(account)
		sliceNames := byAccount[account]
		sort.Strings(sliceNames)
		placeholders := make([]string, len(sliceNames))
		for i, name := range sliceNames {
			placeholders[i] = arg(name)
		}
		clauses = append(clauses, "(authoring_account = "+acctPlaceholder+" and authoring_slice in ("+strings.Join(placeholders, ", ")+"))")
	}
	if len(clauses) == 1 {
		return clauses[0]
	}
	return "(" + strings.Join(clauses, " or ") + ")"
}

func (s *ChangesetStore) getManyByIDs(ctx context.Context, ids []string) ([]*corev1.Changeset, error) {
	return s.getManyByIDsWith(ctx, s.db, ids)
}

func (s *ChangesetStore) getManyByIDsWith(ctx context.Context, q *sql.DB, ids []string) ([]*corev1.Changeset, error) {
	if len(ids) == 0 {
		return []*corev1.Changeset{}, nil
	}
	d := dialectForDB(q)
	byID := make(map[string]*corev1.Changeset, len(ids))
	patchsetCSIDs := make([]string, 0, len(ids))
	approvalCSIDs := make([]string, 0)
	if err := sqldb.ChunkSlice(ids, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select `+changesetRowColumnsFor(d)+`, null
			from changesets c
			left join pending_publish p on p.changeset_id = c.id and p.status <> 'failed'
			where c.id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			cs, _, hasApprovals, err := scanChangesetRow(rows)
			if err != nil {
				return err
			}
			byID[cs.Id] = cs
			if cs.CurrentPatchsetNumber > 0 || cs.CurrentPatchsetId != "" {
				patchsetCSIDs = append(patchsetCSIDs, cs.Id)
			}
			if hasApprovals {
				approvalCSIDs = append(approvalCSIDs, cs.Id)
			}
		}
		return rows.Err()
	}); err != nil {
		return nil, err
	}
	if isMySQLDialect(d) {
		collabsByCS, err := s.listCollaboratorsForChangesetsWith(ctx, q, ids)
		if err != nil {
			return nil, err
		}
		for id, collabs := range collabsByCS {
			if cs := byID[id]; cs != nil && len(collabs) > 0 {
				cs.Collaborators = collabs
			}
		}
	}
	var patchsetsByCS map[string][]*corev1.Patchset
	var convSummariesByPS map[string]*corev1.PatchsetConversationSummary
	if len(patchsetCSIDs) > 0 {
		var err error
		patchsetsByCS, err = s.listPatchsetsForChangesetsWith(ctx, q, patchsetCSIDs)
		if err != nil {
			return nil, err
		}
		convSummariesByPS, err = s.listPatchsetConversationSummariesWith(ctx, q, patchsetCSIDs)
		if err != nil {
			return nil, err
		}
	}
	var approvalsByCS map[string][]*corev1.ChangesetApproval
	if len(approvalCSIDs) > 0 {
		var err error
		approvalsByCS, err = s.listApprovalsForChangesets(ctx, approvalCSIDs)
		if err != nil {
			return nil, err
		}
	}
	out := make([]*corev1.Changeset, 0, len(ids))
	for _, id := range ids {
		cs := byID[id]
		if cs == nil {
			continue
		}
		cs.Patchsets = patchsetsByCS[id]
		for _, ps := range cs.Patchsets {
			if ps != nil && convSummariesByPS[ps.Id] != nil {
				ps.ConversationSummary = convSummariesByPS[ps.Id]
			}
		}
		cs.Approvals = approvalsByCS[id]
		storage.PopulateChangesetHandles(cs)
		if current := currentPatchset(cs); current != nil {
			cs.SubmitRequirements = current.SubmitRequirements
		} else {
			cs.SubmitRequirements = &corev1.SubmitRequirements{}
		}
		out = append(out, cs)
	}
	return out, nil
}

func encodeChangesetPageToken(updatedAt time.Time, id string) string {
	return storage.EncodeTimeIDCursor(updatedAt, id)
}

func decodeChangesetPageToken(token string) (time.Time, string, error) {
	return storage.DecodeTimeIDCursor(token)
}

func (s *ChangesetStore) resolveChangesetSelector(ctx context.Context, selector string) (string, error) {
	return s.resolveChangesetSelectorWith(ctx, s.db, selector)
}

func (s *ChangesetStore) resolveChangesetSelectorWith(ctx context.Context, q *sql.DB, selector string) (string, error) {
	prefix, isChangeset := storage.ChangesetIDLookupPrefix(selector)
	commitPrefix, isCommit := storage.CommitIDLookupPrefix(selector)
	if !isChangeset && !isCommit {
		return selector, nil
	}
	var changesetMatches []string
	if isChangeset {
		var err error
		if len(prefix) == len("cs_")+32 {
			changesetMatches, err = s.selectChangesetIDsWith(ctx, q, `select id from changesets where id = $1`, prefix)
		} else if upper, ok := hexPrefixUpperBound(prefix); ok {
			changesetMatches, err = s.selectChangesetIDsWith(ctx, q, `select id from changesets where id >= $1 and id < $2 and id like $3 escape '\' order by id limit 2`, prefix, upper, escapeLikePrefix(prefix)+"%")
		} else {
			changesetMatches, err = s.selectChangesetIDsWith(ctx, q, `select id from changesets where id like $1 escape '\' order by id limit 2`, escapeLikePrefix(prefix)+"%")
		}
		if err != nil {
			return "", err
		}
		if len(changesetMatches) == 1 {
			return changesetMatches[0], nil
		}
	}
	var commitMatches []string
	if isCommit && len(changesetMatches) == 0 {
		var err error
		if len(commitPrefix) == len("sha256:")+64 {
			commitMatches, err = s.selectChangesetIDsWith(ctx, q, `select id from changesets where commit_id = $1 order by id limit 2`, commitPrefix)
		} else {
			commitMatches, err = s.selectChangesetIDsWith(ctx, q, `select id from changesets where commit_id like $1 order by id limit 2`, commitPrefix+"%")
		}
		if err != nil {
			return "", err
		}
	}
	return storage.ResolveChangesetSelectorMatches(selector, isChangeset, isCommit, changesetMatches, commitMatches)
}

// hexPrefixUpperBound returns an exclusive upper bound for a lowercase hex
// prefix (such as "cs_<hex>") whose ordering holds under both C and Unicode
// collations (mapping '9' -> 'a' rather than ASCII ':' and 'f' -> 'g').
func hexPrefixUpperBound(prefix string) (string, bool) {
	if prefix == "" {
		return "", false
	}
	last := prefix[len(prefix)-1]
	var next byte
	switch {
	case last >= '0' && last <= '8':
		next = last + 1
	case last == '9':
		next = 'a'
	case last >= 'a' && last <= 'e':
		next = last + 1
	case last == 'f':
		next = 'g'
	default:
		return "", false
	}
	return prefix[:len(prefix)-1] + string(next), true
}

func (s *ChangesetStore) selectChangesetIDs(ctx context.Context, query string, args ...any) ([]string, error) {
	return s.selectChangesetIDsWith(ctx, s.db, query, args...)
}

func (s *ChangesetStore) selectChangesetIDsWith(ctx context.Context, q *sql.DB, query string, args ...any) ([]string, error) {
	return querySlice(ctx, q, scanString, query, args...)
}

func nullString(value string) sql.NullString {
	value = strings.TrimSpace(value)
	return sql.NullString{String: value, Valid: value != ""}
}

func (s *ChangesetStore) UpdateInfo(ctx context.Context, changesetID string, title, description *string) (*corev1.Changeset, error) {
	changesetID, err := s.resolveChangesetSelector(ctx, changesetID)
	if err != nil {
		return nil, err
	}
	if err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		// Peek owning account and target_ref before locking to preserve
		// canonical lock order: accounts -> changesets.
		var peekAccount, peekTargetRef string
		if err := tx.QueryRowContext(ctx, `
			select authoring_account, target_ref
			from changesets
			where id = $1
		`, changesetID).Scan(&peekAccount, &peekTargetRef); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := lockAndVerifyAccountTargetRefTx(ctx, tx, s.db, peekAccount, peekTargetRef); err != nil {
			return err
		}
		var currentTitle, currentDescription, status, authoringAccount, targetRef string
		err := tx.QueryRowContext(ctx, `
			select title, coalesce(description, ''), status, authoring_account, target_ref
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&currentTitle, &currentDescription, &status, &authoringAccount, &targetRef)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if normalizeTargetRef(targetRef) != normalizeTargetRef(peekTargetRef) || authoringAccount != peekAccount {
			return storage.ErrAccountRefChanged
		}
		if status != "draft" {
			return fmt.Errorf("%w: a changeset's title and description can be changed while it is open; this one is %s", ErrConflict, status)
		}
		if err := s.globalFreeze.check("update_changeset_info", targetRef, authoringAccount, changesetID); err != nil {
			return err
		}
		if title != nil {
			currentTitle = *title
		}
		if description != nil {
			currentDescription = *description
		}
		currentTitle, currentDescription = storage.NormalizeChangesetText(currentTitle, currentDescription)
		if currentTitle == "" {
			return fmt.Errorf("%w: a changeset needs a title", ErrInvalid)
		}
		if _, err := tx.ExecContext(ctx, `
			update changesets set title = $2, description = $3, updated_at = now() where id = $1
		`, changesetID, currentTitle, currentDescription); err != nil {
			return err
		}
		return recordAccountMutationTx(ctx, tx, authoringAccount, targetRef, "changeset_update_info", changesetID)
	}); err != nil {
		return nil, err
	}
	return s.Get(ctx, changesetID)
}

func (s *ChangesetStore) Abandon(ctx context.Context, changesetID string) error {
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		// Peek owning account, target_ref, and stack_id before locking to
		// enforce canonical lock order: accounts -> changeset_stacks -> changesets.
		var peekAccount, peekTargetRef, peekStackID string
		if err := tx.QueryRowContext(ctx, `
			select authoring_account, target_ref, coalesce(stack_id, '')
			from changesets
			where id = $1
		`, changesetID).Scan(&peekAccount, &peekTargetRef, &peekStackID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := lockAndVerifyAccountTargetRefTx(ctx, tx, s.db, peekAccount, peekTargetRef); err != nil {
			return err
		}
		if peekStackID != "" {
			var lockedStackID string
			if err := tx.QueryRowContext(ctx, `
				select id
				from changeset_stacks
				where id = $1
				for update
			`, peekStackID).Scan(&lockedStackID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var status, stackID, authoringAccount, targetRef string
		err := tx.QueryRowContext(ctx, `
			select status, coalesce(stack_id, ''), authoring_account, target_ref
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&status, &stackID, &authoringAccount, &targetRef)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if normalizeTargetRef(targetRef) != normalizeTargetRef(peekTargetRef) || authoringAccount != peekAccount {
			return storage.ErrAccountRefChanged
		}
		if stackID != peekStackID {
			return ErrConflict
		}
		if status != "draft" {
			return ErrConflict
		}
		var activeChildren int
		if err := tx.QueryRowContext(ctx, `
			select count(*)
			from changeset_stack_entries e
			join changesets child on child.id = e.changeset_id
			where e.parent_changeset_id = $1
			  and child.status not in ('submitted', 'abandoned')
		`, changesetID).Scan(&activeChildren); err != nil {
			return err
		}
		if activeChildren > 0 {
			return ErrConflict
		}
		res, err := tx.ExecContext(ctx, `
			update changesets
			set status = 'abandoned', updated_at = now()
			where id = $1 and status = 'draft'
		`, changesetID)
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
		if err := recordAccountMutationTx(ctx, tx, authoringAccount, targetRef, "changeset_abandon", changesetID); err != nil {
			return err
		}
		if err := refreshStackRootAndActiveTx(ctx, tx, stackID, ""); err != nil {
			return err
		}
		return refreshClosedStackStatusTx(ctx, tx, stackID)
	})
}

// MarkSubmittedFromExternal transitions a draft changeset to submitted once its
// mirrored GitHub PR has been merged and ingested into the followed slice. It
// returns (false, nil) if the changeset is already submitted or abandoned.
func (s *ChangesetStore) MarkSubmittedFromExternal(ctx context.Context, changesetID, commitID string) (bool, error) {
	changesetID = strings.TrimSpace(changesetID)
	commitID = strings.TrimSpace(commitID)
	if changesetID == "" || commitID == "" {
		return false, fmt.Errorf("%w: changeset_id and commit_id are required", ErrInvalid)
	}
	var transitioned bool
	err := execInTx(ctx, s.db, func(tx *sql.Tx) error {
		// Peek owning account, target_ref, and stack_id before locking to
		// enforce canonical lock order: accounts -> changeset_stacks -> changesets.
		var peekAccount, peekTargetRef, peekStackID string
		if err := tx.QueryRowContext(ctx, `
			select authoring_account, target_ref, coalesce(stack_id, '')
			from changesets
			where id = $1
		`, changesetID).Scan(&peekAccount, &peekTargetRef, &peekStackID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		if err := lockAndVerifyAccountTargetRefTx(ctx, tx, s.db, peekAccount, peekTargetRef); err != nil {
			return err
		}
		if peekStackID != "" {
			var lockedStackID string
			if err := tx.QueryRowContext(ctx, `
				select id
				from changeset_stacks
				where id = $1
				for update
			`, peekStackID).Scan(&lockedStackID); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var status, stackID, authoringAccount, targetRef string
		err := tx.QueryRowContext(ctx, `
			select status, coalesce(stack_id, ''), authoring_account, target_ref
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&status, &stackID, &authoringAccount, &targetRef)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if normalizeTargetRef(targetRef) != normalizeTargetRef(peekTargetRef) || authoringAccount != peekAccount {
			return storage.ErrAccountRefChanged
		}
		if stackID != peekStackID {
			return ErrConflict
		}
		if status != "draft" {
			return nil
		}
		if err := s.globalFreeze.check("mark_changeset_submitted_external", targetRef, authoringAccount, changesetID); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			update changesets
			set status = 'submitted',
				commit_id = $2,
				submit_blocked_reason = '',
				updated_at = now()
			where id = $1 and status = 'draft'
		`, changesetID, commitID)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 0 {
			return nil
		}
		transitioned = true
		if err := recordAccountMutationTx(ctx, tx, authoringAccount, targetRef, "changeset_mark_submitted_external", changesetID); err != nil {
			return err
		}
		if err := refreshStackRootAndActiveTx(ctx, tx, stackID, ""); err != nil {
			return err
		}
		return refreshClosedStackStatusTx(ctx, tx, stackID)
	})
	return transitioned, err
}

func currentPatchset(cs *corev1.Changeset) *corev1.Patchset {
	if cs == nil || len(cs.Patchsets) == 0 {
		return nil
	}
	for _, patchset := range cs.Patchsets {
		if patchset.Id == cs.CurrentPatchsetId {
			return patchset
		}
	}
	return cs.Patchsets[len(cs.Patchsets)-1]
}
