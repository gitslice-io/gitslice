package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

func (s *ChangesetStore) AddPatchset(ctx context.Context, changesetID, expectedCurrentPatchsetID string, patchset *corev1.Patchset) (*corev1.Patchset, error) {
	var preCurrentPatchsetID sql.NullString
	var preStatus string
	var preAccount string
	var preTargetRef string
	err := s.db.QueryRowContext(ctx, `
			select current_patchset_id, status, authoring_account, target_ref
			from changesets
			where id = $1
		`, changesetID).Scan(&preCurrentPatchsetID, &preStatus, &preAccount, &preTargetRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := s.globalFreeze.check("add_patchset", preTargetRef, preAccount, changesetID); err != nil {
		return nil, err
	}
	if preStatus != "draft" {
		return nil, ErrConflict
	}
	if expectedCurrentPatchsetID != "" && (!preCurrentPatchsetID.Valid || preCurrentPatchsetID.String != expectedCurrentPatchsetID) {
		return nil, ErrConflict
	}
	if patchset.BaseKind == "" {
		patchset.BaseKind = "commit"
	}
	if patchset.BaseKind == "patchset" && patchset.BasePatchsetId == "" {
		patchset.BasePatchsetId = patchset.StackParentPatchsetId
	}
	if patchset.StackParentPatchsetId == "" && patchset.BaseKind == "patchset" {
		patchset.StackParentPatchsetId = patchset.BasePatchsetId
	}
	baseTreeID, err := s.baseTreeForPatchset(ctx, s.db, patchset)
	if err != nil {
		return nil, err
	}
	patchset.BaseTreeId = baseTreeID
	resultTreeID := baseTreeID
	blobsVerified := false
	if len(patchset.FileEdits) > 0 {
		if s.trees == nil {
			return nil, fmt.Errorf("tree store is not configured")
		}
		treeEdits, err := treeEditsFromPatchset(ctx, s.db, patchset.FileEdits)
		if err != nil {
			return nil, err
		}
		blobsVerified = true
		resultTreeID, err = s.trees.ApplyDraftEdits(ctx, baseTreeID, treeEdits)
		if errors.Is(err, treestore.ErrNotFound) {
			return nil, ErrConflict
		}
		if err != nil {
			return nil, err
		}
	}
	patchset.ResultTreeId = resultTreeID

	// Optimistically pre-fetch the current patchset (including any offloaded
	// object-store payload) outside inTx so deduplication does not execute
	// remote object I/O while holding FOR UPDATE on changesets.
	var preCurrentPatchset *corev1.Patchset
	if preCurrentPatchsetID.Valid && preCurrentPatchsetID.String != "" && len(patchset.Conflicts) == 0 {
		if ps, preErr := s.getPatchset(ctx, s.db, preCurrentPatchsetID.String); preErr == nil {
			preCurrentPatchset = ps
		}
	}

	// Pre-generate the patchset ID and offload heavy JSONB fields to object
	// storage BEFORE opening the SQL transaction so no remote object I/O runs
	// while holding row locks.
	patchsetID, err := objectid.RandomID("ps")
	if err != nil {
		return nil, err
	}
	payloadObjectKey := ""
	if s.objects != nil {
		key, _, _, werr := storage.WriteArchivedPatchsetPayload(ctx, s.objects, patchsetID, storage.ArchivedPatchsetPayload{
			ChangedPaths: patchset.ChangedPaths,
			FileEdits:    patchset.FileEdits,
			Coverage:     patchset.Coverage,
			PathBases:    patchset.PathBases,
			ReadSet:      patchset.ReadSet,
			WriteSet:     patchset.WriteSet,
			Conflicts:    patchset.Conflicts,
		})
		if werr != nil {
			slog.Warn("patchset payload object-store write failed; falling back to SQL",
				"patchset_id", patchsetID, "error", werr)
		} else {
			payloadObjectKey = key
		}
	}

	inserted := false
	result, err := inTx(ctx, s.db, func(tx *sql.Tx) (*corev1.Patchset, error) {
		authoritativeRef, accountExists, err := lockAccountTargetRefTx(ctx, tx, s.db, preAccount)
		if err != nil {
			return nil, err
		}
		var currentPatchsetID sql.NullString
		var stackID sql.NullString
		var parentChangesetID sql.NullString
		var currentNumber int64
		var status string
		var sliceID string
		var targetRef string
		err = tx.QueryRowContext(ctx, `
			select current_patchset_id, coalesce(current_patchset_number, 0), status,
			       authoring_slice_id, stack_id, parent_changeset_id, target_ref
			from changesets
			where id = $1
			for update
		`, changesetID).Scan(&currentPatchsetID, &currentNumber, &status, &sliceID, &stackID, &parentChangesetID, &targetRef)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		if err := s.globalFreeze.check("add_patchset", targetRef, preAccount, changesetID); err != nil {
			return nil, err
		}
		if accountExists && normalizeTargetRef(targetRef) != authoritativeRef {
			return nil, fmt.Errorf("%w: changeset %s targets %s, account %q uses %s", storage.ErrAccountRefChanged, changesetID, targetRef, preAccount, authoritativeRef)
		}
		if status != "draft" {
			return nil, ErrConflict
		}
		if expectedCurrentPatchsetID != "" && (!currentPatchsetID.Valid || currentPatchsetID.String != expectedCurrentPatchsetID) {
			return nil, ErrConflict
		}
		if parentChangesetID.Valid && parentChangesetID.String != "" && patchset.BaseKind == "patchset" {
			var parentStatus string
			var parentCurrentPatchsetID sql.NullString
			err := tx.QueryRowContext(ctx, `
				select status, current_patchset_id
				from changesets
				where id = $1
				`+rowLockShareFor(s.db), parentChangesetID.String).Scan(&parentStatus, &parentCurrentPatchsetID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, ErrNotFound
			}
			if err != nil {
				return nil, err
			}
			if parentStatus == "abandoned" {
				return nil, fmt.Errorf("%w: parent changeset is abandoned", ErrConflict)
			}
			if !parentCurrentPatchsetID.Valid || patchset.BasePatchsetId == "" || patchset.BasePatchsetId != parentCurrentPatchsetID.String {
				return nil, fmt.Errorf("%w: parent patchset is no longer current", ErrConflict)
			}
		}
		if len(patchset.FileEdits) > 0 && !blobsVerified {
			blobs, err := getBlobsTx(ctx, tx, blobIDsForEdits(patchset.FileEdits))
			if err != nil {
				return nil, err
			}
			for _, blobID := range blobIDsForEdits(patchset.FileEdits) {
				if _, ok := blobs[blobID]; !ok {
					return nil, ErrNotFound
				}
			}
		}
		patchset.Id = patchsetID
		patchset.ChangesetId = changesetID
		patchset.Number = currentNumber + 1
		createdAt := time.Now().UTC()
		patchset.CreatedAt = formatTime(createdAt)
		if patchset.SubmitRequirements == nil || patchset.SubmitRequirements.SourceSliceDefinitionHash == "" {
			req, err := submitRequirementsForSliceTx(ctx, tx, sliceID)
			if err != nil {
				return nil, err
			}
			patchset.SubmitRequirements = req
		}
		if currentPatchsetID.Valid && len(patchset.Conflicts) == 0 {
			var current *corev1.Patchset
			if preCurrentPatchset != nil && preCurrentPatchset.Id == currentPatchsetID.String {
				current = preCurrentPatchset
			} else {
				current, err = s.getPatchsetTx(ctx, tx, currentPatchsetID.String)
				if err != nil {
					return nil, err
				}
			}
			canDedupe := len(current.Conflicts) == 0 &&
				current.Kind != "conflict" &&
				current.ResultTreeId == patchset.ResultTreeId &&
				current.BaseTreeId == patchset.BaseTreeId &&
				current.BaseKind == patchset.BaseKind &&
				current.BasePatchsetId == patchset.BasePatchsetId &&
				current.BaseCommitId == patchset.BaseCommitId
			if canDedupe && stackID.Valid {
				var entryState string
				if err := tx.QueryRowContext(ctx, `
					select state from changeset_stack_entries
					where stack_id = $1 and changeset_id = $2
				`, stackID.String, changesetID).Scan(&entryState); err == nil && entryState == "needs_restack" {
					canDedupe = false
				}
			}
			if canDedupe {
				return current, nil
			}
		}
		psAttr := resolveAttributionQuery(ctx, tx, patchset.Author)
		if patchset.Attribution != nil {
			explicit := storage.ActorAttributionFromProto(patchset.Attribution)
			if explicit.ActingSubjectID != "" {
				psAttr = explicit
			}
		}
		patchset.Attribution = psAttr.ToProto()
		var (
			fileEditsVal    any = jsonVal(patchset.FileEdits)
			changedPathsVal any = jsonVal(patchset.ChangedPaths)
			coverageVal     any = jsonVal(patchset.Coverage)
			pathBasesVal    any = jsonVal(patchset.PathBases)
			readSetVal      any = jsonVal(patchset.ReadSet)
			writeSetVal     any = jsonVal(patchset.WriteSet)
			conflictsVal    any = jsonVal(patchset.Conflicts)
		)
		if payloadObjectKey != "" {
			fileEditsVal = "[]"
			changedPathsVal = "[]"
			coverageVal = "[]"
			pathBasesVal = "[]"
			readSetVal = "[]"
			writeSetVal = "[]"
			conflictsVal = "[]"
		}
		_, err = tx.ExecContext(ctx, `
			insert into patchsets(
				id, changeset_id, number, base_commit_id, author_subject_id, file_edits,
				changed_paths, coverage, path_bases, read_set, write_set, conflicts, kind, submit_requirements,
				base_kind, base_patchset_id, base_tree_id, result_tree_id, stack_parent_patchset_id, created_at,
				acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id, payload_object_key,
				actor_model, actor_model_family, actor_model_attested
			)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29)
		`, patchset.Id, changesetID, patchset.Number, patchset.BaseCommitId, patchset.Author,
			fileEditsVal, changedPathsVal, coverageVal, pathBasesVal,
			readSetVal, writeSetVal, conflictsVal, patchset.Kind, jsonVal(patchset.SubmitRequirements),
			patchset.BaseKind, nullString(patchset.BasePatchsetId), nullString(patchset.BaseTreeId), nullString(patchset.ResultTreeId), nullString(patchset.StackParentPatchsetId), createdAt,
			psAttr.ActingSubjectID, psAttr.ControllerSubjectID, psAttr.KeyID, psAttr.DaemonID, psAttr.ConversationID, payloadObjectKey,
			psAttr.Model, psAttr.ModelFamily, psAttr.ModelAttested)
		if err != nil {
			return nil, err
		}
		inserted = true
		_, err = tx.ExecContext(ctx, `
			update changesets
			set current_patchset_id = $1,
			    current_patchset_number = $2,
			    affected_paths = $3,
			    submit_blocked_reason = '',
			    submit_blocked_code = '',
			    daemon_id = case when acting_subject_id = $5 and daemon_id = '' then $6 else daemon_id end,
			    conversation_id = case when acting_subject_id = $5 and conversation_id = '' then $7 else conversation_id end,
			    updated_at = now()
			where id = $4
		`, patchset.Id, patchset.Number, jsonVal(patchset.ChangedPaths), changesetID, psAttr.ActingSubjectID, psAttr.DaemonID, psAttr.ConversationID)
		if err != nil {
			return nil, err
		}
		if stackID.Valid {
			if err := updateStackEntryAfterPatchsetTx(ctx, tx, stackID.String, changesetID, patchset); err != nil {
				return nil, err
			}
			if err := markStaleStackChildrenTx(ctx, tx, stackID.String, changesetID, patchset.Id); err != nil {
				return nil, err
			}
		}
		if accountExists {
			if err := recordAccountMutationTx(ctx, tx, preAccount, targetRef, "patchset_added", patchset.Id); err != nil {
				return nil, err
			}
		}
		return patchset, nil
	})
	if (!inserted || err != nil) && s.objects != nil && payloadObjectKey != "" && payloadObjectKey != storage.EmptyObjectKeySentinel {
		_ = s.objects.Delete(ctx, payloadObjectKey)
	}
	return result, err
}

const patchsetSelectColumns = `id, changeset_id, number, base_commit_id, author_subject_id, created_at,
		       changed_paths, file_edits, coverage, path_bases, read_set, write_set, conflicts, kind, submit_requirements,
		       base_kind, base_patchset_id, base_tree_id, result_tree_id, stack_parent_patchset_id,
		       acting_subject_id, controller_subject_id, key_id, daemon_id, conversation_id, payload_object_key,
		       actor_model, actor_model_family, actor_model_attested`

type scannedPatchset struct {
	patchset   *corev1.Patchset
	payloadKey string
}

func hydratePatchsetPayload(ctx context.Context, objects objectstore.Store, ps *corev1.Patchset, payloadKey string) error {
	if ps == nil || payloadKey == "" || payloadKey == storage.EmptyObjectKeySentinel {
		return nil
	}
	if objects == nil {
		return fmt.Errorf("patchset %s payload is offloaded (%s) but object store is not configured", ps.Id, payloadKey)
	}
	payload, err := storage.ReadArchivedPatchsetPayload(ctx, objects, payloadKey)
	if err != nil {
		return err
	}
	if payload == nil {
		return nil
	}
	ps.ChangedPaths = payload.ChangedPaths
	ps.FileEdits = payload.FileEdits
	ps.Coverage = payload.Coverage
	ps.PathBases = payload.PathBases
	ps.ReadSet = payload.ReadSet
	ps.WriteSet = payload.WriteSet
	ps.Conflicts = payload.Conflicts
	return nil
}

// hydratePatchsetPayloadStrict loads an archived patchset payload strictly,
// failing explicitly if a required non-sentinel payload object is missing,
// empty, or corrupt (used by derived-index rebuilds so silent empty edits can
// never corrupt historical indexes).
func hydratePatchsetPayloadStrict(ctx context.Context, objects objectstore.Store, ps *corev1.Patchset, payloadKey string) error {
	if ps == nil || payloadKey == "" || payloadKey == storage.EmptyObjectKeySentinel {
		return nil
	}
	if objects == nil {
		return fmt.Errorf("%w: patchset %s payload is offloaded (%s) but object store is not configured", storage.ErrArchivedPayloadMissing, ps.Id, payloadKey)
	}
	payload, err := storage.ReadArchivedPatchsetPayloadStrict(ctx, objects, payloadKey)
	if err != nil {
		return fmt.Errorf("hydrate patchset %s (%s): %w", ps.Id, payloadKey, err)
	}
	if payload == nil {
		return nil
	}
	ps.ChangedPaths = payload.ChangedPaths
	ps.FileEdits = payload.FileEdits
	ps.Coverage = payload.Coverage
	ps.PathBases = payload.PathBases
	ps.ReadSet = payload.ReadSet
	ps.WriteSet = payload.WriteSet
	ps.Conflicts = payload.Conflicts
	return nil
}

// hydratePatchsetPayloadForDiff populates only the diff-relevant fields
// (ChangedPaths and FileEdits) so large Coverage/PathBases/ReadSet/WriteSet
// slices can be reclaimed immediately instead of staying live across a diff.
func hydratePatchsetPayloadForDiff(ctx context.Context, objects objectstore.Store, ps *corev1.Patchset, payloadKey string) error {
	if ps == nil || payloadKey == "" || payloadKey == storage.EmptyObjectKeySentinel {
		return nil
	}
	if objects == nil {
		return fmt.Errorf("patchset %s payload is offloaded (%s) but object store is not configured", ps.Id, payloadKey)
	}
	payload, err := storage.ReadArchivedPatchsetPayload(ctx, objects, payloadKey)
	if err != nil {
		return err
	}
	if payload == nil {
		return nil
	}
	ps.ChangedPaths = payload.ChangedPaths
	ps.FileEdits = payload.FileEdits
	return nil
}

func (s *ChangesetStore) scanPatchsetsForChangeset(ctx context.Context, changesetID string) ([]scannedPatchset, error) {
	return s.scanPatchsetsForChangesetWith(ctx, s.readDB(), changesetID)
}

func (s *ChangesetStore) scanPatchsetsForChangesetWith(ctx context.Context, q dbtx, changesetID string) ([]scannedPatchset, error) {
	return querySlice(ctx, q, func(rows *sql.Rows) (scannedPatchset, error) {
		ps, key, err := scanPatchset(rows)
		return scannedPatchset{patchset: ps, payloadKey: key}, err
	}, `
		select `+patchsetSelectColumns+`
		from patchsets
		where changeset_id = $1
		order by number
	`, changesetID)
}

func (s *ChangesetStore) listPatchsetsForChangesets(ctx context.Context, changesetIDs []string) (map[string][]*corev1.Patchset, error) {
	return s.listPatchsetsForChangesetsWith(ctx, s.db, changesetIDs)
}

func (s *ChangesetStore) listPatchsetsForChangesetsWith(ctx context.Context, q dbtx, changesetIDs []string) (map[string][]*corev1.Patchset, error) {
	out := make(map[string][]*corev1.Patchset, len(changesetIDs))
	if len(changesetIDs) == 0 {
		return out, nil
	}
	var scanned []scannedPatchset
	err := sqldb.ChunkSlice(changesetIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		list, err := querySlice(ctx, q, func(rows *sql.Rows) (scannedPatchset, error) {
			ps, key, err := scanPatchset(rows)
			return scannedPatchset{patchset: ps, payloadKey: key}, err
		}, `
			select `+patchsetSelectColumns+`
			from patchsets
			where changeset_id in (`+inSQL+`)
			order by changeset_id, number
		`, args...)
		if err != nil {
			return err
		}
		scanned = append(scanned, list...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, item := range scanned {
		if err := hydratePatchsetPayload(ctx, s.objects, item.patchset, item.payloadKey); err != nil {
			return nil, err
		}
		out[item.patchset.ChangesetId] = append(out[item.patchset.ChangesetId], item.patchset)
	}
	return out, nil
}

// AuthoringSlicesForTree returns the distinct authoring slices of changesets
// whose patchsets reference rootTreeID as a result_tree_id or base_tree_id.
func (s *ChangesetStore) AuthoringSlicesForTree(ctx context.Context, rootTreeID string) ([]*corev1.SliceRef, error) {
	if rootTreeID == "" {
		return nil, nil
	}
	rows, err := s.readDB().QueryContext(ctx, `
		select c.authoring_account, c.authoring_slice
		from patchsets p
		join changesets c on c.id = p.changeset_id
		where p.result_tree_id = $1
		union
		select c.authoring_account, c.authoring_slice
		from patchsets p
		join changesets c on c.id = p.changeset_id
		where p.base_tree_id = $1
	`, rootTreeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*corev1.SliceRef
	for rows.Next() {
		var account, slice string
		if err := rows.Scan(&account, &slice); err != nil {
			return nil, err
		}
		if account != "" && slice != "" {
			out = append(out, &corev1.SliceRef{Account: account, Slice: slice})
		}
	}
	return out, rows.Err()
}

func (s *ChangesetStore) getPatchsetTx(ctx context.Context, tx *sql.Tx, patchsetID string) (*corev1.Patchset, error) {
	return s.getPatchset(ctx, tx, patchsetID)
}

func (s *ChangesetStore) getPatchset(ctx context.Context, queryer dbtx, patchsetID string) (*corev1.Patchset, error) {
	row := queryer.QueryRowContext(ctx, `
		select `+patchsetSelectColumns+`
		from patchsets
		where id = $1
	`, patchsetID)
	ps, payloadKey, err := scanPatchset(row)
	if err != nil {
		return nil, err
	}
	if err := hydratePatchsetPayload(ctx, s.objects, ps, payloadKey); err != nil {
		return nil, err
	}
	return ps, nil
}

func (s *ChangesetStore) getPatchsets(ctx context.Context, queryer dbtx, patchsetIDs []string) (map[string]*corev1.Patchset, error) {
	return s.getPatchsetsWithMode(ctx, queryer, patchsetIDs, false)
}

func (s *ChangesetStore) getPatchsetsStrict(ctx context.Context, queryer dbtx, patchsetIDs []string) (map[string]*corev1.Patchset, error) {
	return s.getPatchsetsWithMode(ctx, queryer, patchsetIDs, true)
}

func (s *ChangesetStore) getPatchsetsWithMode(ctx context.Context, queryer dbtx, patchsetIDs []string, strict bool) (map[string]*corev1.Patchset, error) {
	out := make(map[string]*corev1.Patchset, len(patchsetIDs))
	if len(patchsetIDs) == 0 {
		return out, nil
	}
	hydrate := hydratePatchsetPayload
	if strict {
		hydrate = hydratePatchsetPayloadStrict
	}
	var scanned []scannedPatchset
	err := sqldb.ChunkSlice(uniqueSortedStrings(patchsetIDs), 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := queryer.QueryContext(ctx, `
			select `+patchsetSelectColumns+`
			from patchsets
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ps, key, err := scanPatchset(rows)
			if err != nil {
				return err
			}
			scanned = append(scanned, scannedPatchset{patchset: ps, payloadKey: key})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(scanned) > 1 && s.objects != nil {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(8)
		for i := range scanned {
			item := scanned[i]
			if item.payloadKey == "" || item.payloadKey == storage.EmptyObjectKeySentinel {
				continue
			}
			g.Go(func() error {
				return hydrate(gctx, s.objects, item.patchset, item.payloadKey)
			})
		}
		if err := g.Wait(); err != nil {
			return nil, err
		}
		for _, item := range scanned {
			out[item.patchset.Id] = item.patchset
		}
		return out, nil
	}
	for _, item := range scanned {
		if err := hydrate(ctx, s.objects, item.patchset, item.payloadKey); err != nil {
			return nil, err
		}
		out[item.patchset.Id] = item.patchset
	}
	return out, nil
}

func scanPatchset(row scanner) (*corev1.Patchset, string, error) {
	var patchset corev1.Patchset
	var basePatchsetID, baseTreeID, resultTreeID, stackParentPatchsetID sql.NullString
	var payloadObjectKey string
	var createdAt time.Time
	var attr storage.ActorAttribution
	err := row.Scan(&patchset.Id, &patchset.ChangesetId, &patchset.Number, &patchset.BaseCommitId,
		&patchset.Author, &createdAt,
		jsonCol(&patchset.ChangedPaths), jsonCol(&patchset.FileEdits), jsonCol(&patchset.Coverage),
		jsonCol(&patchset.PathBases), jsonCol(&patchset.ReadSet), jsonCol(&patchset.WriteSet),
		jsonCol(&patchset.Conflicts), &patchset.Kind, jsonCol(&patchset.SubmitRequirements),
		&patchset.BaseKind, &basePatchsetID, &baseTreeID, &resultTreeID, &stackParentPatchsetID,
		&attr.ActingSubjectID, &attr.ControllerSubjectID, &attr.KeyID, &attr.DaemonID, &attr.ConversationID,
		&payloadObjectKey,
		&attr.Model, &attr.ModelFamily, &attr.ModelAttested)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	patchset.CreatedAt = formatTime(createdAt)
	if patchset.SubmitRequirements == nil {
		patchset.SubmitRequirements = &corev1.SubmitRequirements{}
	}
	if basePatchsetID.Valid {
		patchset.BasePatchsetId = basePatchsetID.String
	}
	if baseTreeID.Valid {
		patchset.BaseTreeId = baseTreeID.String
	}
	if resultTreeID.Valid {
		patchset.ResultTreeId = resultTreeID.String
	}
	if stackParentPatchsetID.Valid {
		patchset.StackParentPatchsetId = stackParentPatchsetID.String
	}
	if attr.ActingSubjectID == "" {
		attr.ActingSubjectID = patchset.Author
	}
	patchset.Attribution = attr.ToProto()
	return &patchset, payloadObjectKey, nil
}

func treeEditsFromPatchsetTx(ctx context.Context, tx *sql.Tx, edits []*corev1.FileEdit) ([]treestore.FileEdit, error) {
	return treeEditsFromPatchset(ctx, tx, edits)
}

func treeEditsFromPatchset(ctx context.Context, queryer dbtx, edits []*corev1.FileEdit) ([]treestore.FileEdit, error) {
	blobs, err := getBlobs(ctx, queryer, blobIDsForEdits(edits))
	if err != nil {
		return nil, err
	}
	return treeEditsFromPatchsetWithBlobs(edits, blobs)
}

func treeEditsFromPatchsetWithBlobs(edits []*corev1.FileEdit, blobs map[string]*corev1.BlobRecord) ([]treestore.FileEdit, error) {
	out := make([]treestore.FileEdit, 0, len(edits))
	for _, edit := range edits {
		treeEdit := treestore.FileEdit{
			Op:      edit.Op,
			Path:    edit.Path,
			OldPath: edit.OldPath,
		}
		switch edit.Op {
		case "delete", "rename", "copy", "mkdir":
		default:
			blob, ok := blobs[edit.BlobId]
			if !ok {
				return nil, ErrNotFound
			}
			treeEdit.File = &treestore.FileEntry{
				Path:        edit.Path,
				BlobID:      blob.Id,
				ContentHash: blob.ContentHash,
				Mode:        edit.Mode,
				Size:        blob.Size,
			}
		}
		out = append(out, treeEdit)
	}
	return out, nil
}

func blobIDsForEdits(edits []*corev1.FileEdit) []string {
	seen := map[string]struct{}{}
	var ids []string
	for _, edit := range edits {
		switch edit.Op {
		case "delete", "rename", "copy", "mkdir":
			continue
		}
		if _, ok := seen[edit.BlobId]; ok {
			continue
		}
		seen[edit.BlobId] = struct{}{}
		ids = append(ids, edit.BlobId)
	}
	sort.Strings(ids)
	return ids
}

func getBlobsTx(ctx context.Context, tx *sql.Tx, blobIDs []string) (map[string]*corev1.BlobRecord, error) {
	return getBlobs(ctx, tx, blobIDs)
}

func getBlobs(ctx context.Context, queryer dbtx, blobIDs []string) (map[string]*corev1.BlobRecord, error) {
	blobs := make(map[string]*corev1.BlobRecord, len(blobIDs))
	if len(blobIDs) == 0 {
		return blobs, nil
	}
	err := sqldb.ChunkSlice(blobIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := queryer.QueryContext(ctx, `
			select id, content_hash, size
			from blobs
			where id in (`+inSQL+`) and state = 'available'
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var blob corev1.BlobRecord
			if err := rows.Scan(&blob.Id, &blob.ContentHash, &blob.Size); err != nil {
				return err
			}
			blobs[blob.Id] = &blob
		}
		return rows.Err()
	})
	return blobs, err
}
