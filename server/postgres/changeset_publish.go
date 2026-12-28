package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

const (
	outboxKindCommitPublished         = "commit_published"
	outboxKindGitImportBatchPublished = "git_import_batch_published"

	submitRetryAttempts        = 5
	submitRetryBaseWait        = 5 * time.Millisecond
	pendingPublishClaimTimeout = 60 * time.Second
)

func isRetryableSerializationError(err error) bool {
	return isRetryableTxError(err)
}

type commitPublishedPayload struct {
	TargetRef    string             `json:"target_ref"`
	CommitID     string             `json:"commit_id"`
	BaseCommitID string             `json:"base_commit_id"`
	ChangesetID  string             `json:"changeset_id"`
	PatchsetID   string             `json:"patchset_id"`
	ChangedPaths []string           `json:"changed_paths"`
	FileEdits    []*corev1.FileEdit `json:"file_edits,omitempty"`
	CommittedAt  time.Time          `json:"committed_at"`
}

type publishCommitInsert struct {
	ID              string
	FirstParentID   string
	ParentIDsJSON   []byte
	RootTreeID      string
	AuthorSubjectID string
	Message         string
	CreatedAt       time.Time
	ChangedJSON     []byte
}

type publishedPendingUpdate struct {
	PendingID string
	CommitID  string
}

type submittedChangesetUpdate struct {
	ChangesetID       string
	CommitID          string
	StackID           string
	AuthoringSliceID  string
	Author            string
	Title             string
	Description       string
	ChangedPaths      []string
	ObservedUpdatedAt time.Time
}

type pendingPublishClaim struct {
	ClaimToken       string
	Rows             []pendingPublishRow
	TargetRef        string
	OriginalCommitID string
	RootTreeID       string
}

type failedPendingUpdate struct {
	PendingID     string
	ChangesetID   string
	Error         string
	RevertToDraft bool
}

type failedPathHeadReconcile struct {
	ChangesetID string
	Head        PathHead
}

type pendingPublishBuild struct {
	CurrentCommitID   string
	UpdatedBy         string
	CommitInserts     []publishCommitInsert
	PathHeadMutations []publishPathHeadMutation
	OutboxPayloads    []commitPublishedPayload
	PendingUpdates    []publishedPendingUpdate
	ChangesetUpdates  []submittedChangesetUpdate
	FailedPending     []failedPendingUpdate
	FailedPathHeads   []failedPathHeadReconcile
	SkippedPendingIDs []string
	PublishLatencies  []time.Duration
}

type publishPathHeadMutation struct {
	Heads       []PathHead
	Rows        []publishPathHeadRow
	DeletePath  string
	ChangesetID string
	PatchsetID  string
}

func (s *ChangesetStore) PublishPending(ctx context.Context, limit int) (published int, err error) {
	return s.publishPendingForRef(ctx, "", limit)
}

func (s *ChangesetStore) PublishPendingForRef(ctx context.Context, targetRef string, limit int) (published int, err error) {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		return s.publishPendingForRef(ctx, "", limit)
	}
	return s.publishPendingForRef(ctx, targetRef, limit)
}

func (s *ChangesetStore) publishPendingForRef(ctx context.Context, targetRef string, limit int) (published int, err error) {
	defer func() {
		storage.RecordPublishBatch(published, err)
	}()
	if err := s.globalFreeze.checkExplicit("publish_pending_for_ref", targetRef, "", ""); err != nil {
		return 0, err
	}
	if s.trees == nil {
		return 0, fmt.Errorf("tree store is not configured")
	}
	if limit <= 0 {
		limit = 64
	}
	if err := s.reapStalePendingPublishClaimsForRef(ctx, targetRef); err != nil {
		return 0, err
	}
	claim, err := s.claimPendingPublishBatchForRef(ctx, targetRef, limit)
	if err != nil {
		return 0, err
	}
	if len(claim.Rows) == 0 {
		return 0, nil
	}
	build, err := s.buildPendingPublishBatch(ctx, claim)
	if err != nil {
		s.releasePendingPublishClaims(ctx, claim)
		return 0, err
	}
	resetCommitted, err := s.finalizePendingPublishBatch(ctx, claim, build)
	if err != nil {
		if !resetCommitted {
			s.releasePendingPublishClaims(ctx, claim)
		}
		return 0, err
	}
	for _, latency := range build.PublishLatencies {
		storage.ObservePublishLatency(latency)
	}
	return len(build.PendingUpdates), nil
}

// ListPendingPublishRefs returns up to limit distinct target_ref values that
// currently have queued (or stale-claimed) pending_publish rows, ordered by
// oldest pending sequence first.
func (s *ChangesetStore) ListPendingPublishRefs(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 64
	}
	staleBefore := time.Now().UTC().Add(-pendingPublishClaimTimeout)
	var (
		rows *sql.Rows
		err  error
	)
	if s.globalFreeze.isEnabled() {
		rows, err = s.pubDB().QueryContext(ctx, `
			select target_ref
			from pending_publish
			where (status = 'pending'
			   or (status = 'publishing' and updated_at < $1))
			  and target_ref <> $2
			group by target_ref
			order by min(sequence)
			limit $3
		`, staleBefore, DefaultTargetRef, limit)
	} else {
		rows, err = s.pubDB().QueryContext(ctx, `
			select target_ref
			from pending_publish
			where status = 'pending'
			   or (status = 'publishing' and updated_at < $1)
			group by target_ref
			order by min(sequence)
			limit $2
		`, staleBefore, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		if ref != "" {
			refs = append(refs, ref)
		}
	}
	return refs, rows.Err()
}

// releasePendingPublishClaims returns a failed batch's claimed rows to
// 'pending' so the next publisher pass retries them, instead of leaving them in
// 'publishing' until reapStalePendingPublishClaims times them out. Rows the
// batch already published are untouched (the reset only matches 'publishing').
// It uses a fresh context because the failure may be ctx cancellation.
func (s *ChangesetStore) releasePendingPublishClaims(ctx context.Context, claim *pendingPublishClaim) {
	ids := make([]string, 0, len(claim.Rows))
	for _, row := range claim.Rows {
		ids = append(ids, row.ID)
	}
	if len(ids) == 0 {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	inSQL, inArgs := inClauseStrings(1, ids)
	claimArg := len(ids) + 1
	args := append(inArgs, claim.ClaimToken)
	if _, err := s.pubDB().ExecContext(releaseCtx, fmt.Sprintf(`
		update pending_publish
		set status = 'pending', claim_token = null, updated_at = now()
		where id in (%s) and status = 'publishing' and claim_token = $%d
	`, inSQL, claimArg), args...); err != nil {
		slog.Warn("release pending publish claims failed", "error", err, "rows", len(ids))
	}
}

func (s *ChangesetStore) reapStalePendingPublishClaims(ctx context.Context) error {
	return s.reapStalePendingPublishClaimsForRef(ctx, "")
}

func (s *ChangesetStore) reapStalePendingPublishClaimsForRef(ctx context.Context, targetRef string) error {
	now := time.Now().UTC()
	staleBefore := now.Add(-pendingPublishClaimTimeout)
	if targetRef != "" {
		if err := s.globalFreeze.checkExplicit("reap_pending_publish", targetRef, "", ""); err != nil {
			return err
		}
		_, err := s.pubDB().ExecContext(ctx, `
			update pending_publish
			set status = 'pending', claim_token = null, updated_at = $1
			where target_ref = $2
			  and status = 'publishing'
			  and updated_at < $3
		`, now, targetRef, staleBefore)
		return err
	}
	if s.globalFreeze.isEnabled() {
		_, err := s.pubDB().ExecContext(ctx, `
			update pending_publish
			set status = 'pending', claim_token = null, updated_at = $1
			where status = 'publishing'
			  and updated_at < $2
			  and target_ref <> $3
		`, now, staleBefore, DefaultTargetRef)
		return err
	}
	_, err := s.pubDB().ExecContext(ctx, `
		update pending_publish
		set status = 'pending', claim_token = null, updated_at = $1
		where status = 'publishing'
		  and updated_at < $2
	`, now, staleBefore)
	return err
}

func (s *ChangesetStore) claimPendingPublishBatch(ctx context.Context, limit int) (*pendingPublishClaim, error) {
	return s.claimPendingPublishBatchForRef(ctx, "", limit)
}

func (s *ChangesetStore) claimPendingPublishBatchForRef(ctx context.Context, requestedRef string, limit int) (*pendingPublishClaim, error) {
	if err := s.globalFreeze.checkExplicit("claim_pending_publish", requestedRef, "", ""); err != nil {
		return nil, err
	}
	tx, err := s.pubDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var rows *sql.Rows
	if requestedRef != "" {
		rows, err = tx.QueryContext(ctx, `
			select id, changeset_id, patchset_id, target_ref, created_at
			from pending_publish
			where target_ref = $1 and status = 'pending'
			order by sequence
			limit $2
			for update skip locked
		`, requestedRef, limit)
	} else if s.globalFreeze.isEnabled() {
		rows, err = tx.QueryContext(ctx, `
			select id, changeset_id, patchset_id, target_ref, created_at
			from pending_publish
			where status = 'pending'
			  and target_ref <> $1
			order by sequence
			limit $2
			for update skip locked
		`, DefaultTargetRef, limit)
	} else {
		rows, err = tx.QueryContext(ctx, `
			select id, changeset_id, patchset_id, target_ref, created_at
			from pending_publish
			where status = 'pending'
			order by sequence
			limit $1
			for update skip locked
		`, limit)
	}
	if err != nil {
		return nil, err
	}
	var pending []pendingPublishRow
	for rows.Next() {
		var row pendingPublishRow
		if err := rows.Scan(&row.ID, &row.ChangesetID, &row.PatchsetID, &row.TargetRef, &row.CreatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		pending = append(pending, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(pending) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return &pendingPublishClaim{}, nil
	}
	targetRef := pending[0].TargetRef
	if err := s.globalFreeze.check("claim_pending_publish", targetRef, "", pending[0].ChangesetID); err != nil {
		return nil, err
	}
	batch := make([]pendingPublishRow, 0, len(pending))
	for _, row := range pending {
		if row.TargetRef == targetRef {
			batch = append(batch, row)
		}
	}
	var originalCommitID, rootTreeID string
	err = tx.QueryRowContext(ctx, `
		select r.commit_id, c.root_tree_id
		from refs r
		join commits c on c.id = r.commit_id
		where r.name = $1
	`, targetRef).Scan(&originalCommitID, &rootTreeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	claimToken, err := objectid.RandomID("pbc")
	if err != nil {
		return nil, err
	}
	claimedIDs := make([]string, 0, len(batch))
	for _, row := range batch {
		claimedIDs = append(claimedIDs, row.ID)
	}
	inSQL, inArgs := inClauseStrings(1, claimedIDs)
	claimArg := len(claimedIDs) + 1
	args := append(inArgs, claimToken)
	res, err := tx.ExecContext(ctx, fmt.Sprintf(`
		update pending_publish
		set status = 'publishing', claim_token = $%d, updated_at = now()
		where id in (%s) and status = 'pending'
	`, claimArg, inSQL), args...)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected != int64(len(batch)) {
		return nil, fmt.Errorf("claimed %d pending publish rows, want %d", affected, len(batch))
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &pendingPublishClaim{
		ClaimToken:       claimToken,
		Rows:             batch,
		TargetRef:        targetRef,
		OriginalCommitID: originalCommitID,
		RootTreeID:       rootTreeID,
	}, nil
}

type publishChangesetFields struct {
	AuthoringSliceID string
	Author           string
	Title            string
	Description      string
	Status           string
	StackID          string
	UpdatedAt        time.Time
}

type publishableEntry struct {
	row       pendingPublishRow
	cs        publishChangesetFields
	patchset  *corev1.Patchset
	treeEdits []treestore.FileEdit
}

func batchCanCoalescePathHeads(entries []publishableEntry) bool {
	for _, entry := range entries {
		for _, edit := range entry.patchset.FileEdits {
			if edit == nil {
				continue
			}
			switch edit.Op {
			case "delete", "rename", "copy":
				return false
			}
		}
	}
	return true
}

// coalescedPathHeadMutationForBatch collapses ancestor/mkdir path_heads
// refreshes across a batch of non-destructive (upsert/mkdir) patchsets into a
// single read against the final root tree (which ApplyEditChain already cached
// in memory) and a single bulk UPSERT. Without coalescing, publishing N
// changesets under a shared directory reads N-1 uncached intermediate roots
// from object storage only to overwrite the same directory rows in the same tx.
func (s *ChangesetStore) coalescedPathHeadMutationForBatch(ctx context.Context, finalRootTreeID string, entries []publishableEntry) (publishPathHeadMutation, bool, error) {
	type lastWriter struct {
		changesetID string
		patchsetID  string
	}
	writers := make(map[string]lastWriter)
	for _, entry := range entries {
		for _, target := range pathHeadRefreshTargetsForEdits(entry.patchset.FileEdits) {
			if target.Recursive {
				return publishPathHeadMutation{}, false, nil
			}
			writers[target.Path] = lastWriter{
				changesetID: entry.row.ChangesetID,
				patchsetID:  entry.row.PatchsetID,
			}
		}
	}
	if len(writers) == 0 {
		return publishPathHeadMutation{}, true, nil
	}
	paths := make([]string, 0, len(writers))
	for p := range writers {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	rows := make([]publishPathHeadRow, 0, len(paths))
	for _, p := range paths {
		entry, err := s.repository.getEntryFromTree(ctx, finalRootTreeID, p)
		if errors.Is(err, ErrNotFound) {
			return publishPathHeadMutation{}, false, nil
		}
		if err != nil {
			return publishPathHeadMutation{}, false, err
		}
		w := writers[p]
		rows = append(rows, publishPathHeadRow{
			Head:        pathHeadFromTreeEntry(*entry),
			ChangesetID: w.changesetID,
			PatchsetID:  w.patchsetID,
		})
	}
	return publishPathHeadMutation{Rows: rows}, true, nil
}

func (s *ChangesetStore) buildPendingPublishBatch(ctx context.Context, claim *pendingPublishClaim) (*pendingPublishBuild, error) {
	build := &pendingPublishBuild{
		CurrentCommitID: claim.OriginalCommitID,
		UpdatedBy:       "publisher",
	}
	baseTime := time.Now().UTC().Truncate(time.Microsecond)
	changesetIDs := make([]string, 0, len(claim.Rows))
	for _, row := range claim.Rows {
		changesetIDs = append(changesetIDs, row.ChangesetID)
	}
	changesetsByID := make(map[string]publishChangesetFields, len(claim.Rows))
	csInSQL, csArgs := inClauseStrings(1, uniqueSortedStrings(changesetIDs))
	csRows, err := s.pubDB().QueryContext(ctx, `
		select id, authoring_slice_id, author_subject_id, title, coalesce(description, ''), status, coalesce(stack_id, ''), updated_at
		from changesets
		where id in (`+csInSQL+`)
	`, csArgs...)
	if err != nil {
		return nil, err
	}
	for csRows.Next() {
		var id string
		var cs publishChangesetFields
		if err := csRows.Scan(&id, &cs.AuthoringSliceID, &cs.Author, &cs.Title, &cs.Description, &cs.Status, &cs.StackID, &cs.UpdatedAt); err != nil {
			_ = csRows.Close()
			return nil, err
		}
		changesetsByID[id] = cs
	}
	if err := csRows.Err(); err != nil {
		_ = csRows.Close()
		return nil, err
	}
	if err := csRows.Close(); err != nil {
		return nil, err
	}

	patchsetIDs := make([]string, 0, len(claim.Rows))
	for _, row := range claim.Rows {
		cs, ok := changesetsByID[row.ChangesetID]
		if !ok {
			return nil, ErrNotFound
		}
		if cs.Status == "pending_publish" {
			patchsetIDs = append(patchsetIDs, row.PatchsetID)
		}
	}
	patchsetsByID, err := s.getPatchsets(ctx, s.pubDB(), patchsetIDs)
	if err != nil {
		return nil, err
	}
	allBlobIDs := make([]string, 0, len(patchsetsByID))
	for _, ps := range patchsetsByID {
		allBlobIDs = append(allBlobIDs, blobIDsForEdits(ps.FileEdits)...)
	}
	blobsByID, err := getBlobs(ctx, s.pubDB(), uniqueSortedStrings(allBlobIDs))
	if err != nil {
		return nil, err
	}

	publishable := make([]publishableEntry, 0, len(claim.Rows))
	editSets := make([][]treestore.FileEdit, 0, len(claim.Rows))
	for _, row := range claim.Rows {
		cs, ok := changesetsByID[row.ChangesetID]
		if !ok {
			return nil, ErrNotFound
		}
		if cs.Status != "pending_publish" {
			build.FailedPending = append(build.FailedPending, failedPendingUpdate{
				PendingID:   row.ID,
				ChangesetID: row.ChangesetID,
				Error:       fmt.Sprintf("changeset status is %s, want pending_publish", cs.Status),
			})
			continue
		}
		patchset, ok := patchsetsByID[row.PatchsetID]
		if !ok {
			return nil, ErrNotFound
		}
		treeEdits, err := treeEditsFromPatchsetWithBlobs(patchset.FileEdits, blobsByID)
		if errors.Is(err, ErrNotFound) {
			build.FailedPending = append(build.FailedPending, failedPendingUpdate{
				PendingID:     row.ID,
				ChangesetID:   row.ChangesetID,
				Error:         fmt.Sprintf("publish failed: missing blob for patchset (%v)", err),
				RevertToDraft: true,
			})
			continue
		}
		if err != nil {
			return nil, err
		}
		publishable = append(publishable, publishableEntry{row: row, cs: cs, patchset: patchset, treeEdits: treeEdits})
		editSets = append(editSets, treeEdits)
	}
	roots, err := s.trees.ApplyEditChain(ctx, claim.RootTreeID, editSets)
	if err != nil {
		if !isDeterministicPublishTreeError(err) {
			return nil, err
		}
		// Isolate deterministic tree conflicts (e.g., concurrent file-vs-dir
		// ancestor creation or directory delete vs child rename) so one
		// poisoned changeset reverts cleanly to draft instead of wedging the
		// ref's publish queue forever.
		filtered := make([]publishableEntry, 0, len(publishable))
		filteredRoots := make([]string, 0, len(publishable))
		curTreeID := claim.RootTreeID
		for _, entry := range publishable {
			singleRoots, singleErr := s.trees.ApplyEditChain(ctx, curTreeID, [][]treestore.FileEdit{entry.treeEdits})
			if singleErr != nil {
				if isDeterministicPublishTreeError(singleErr) {
					build.FailedPending = append(build.FailedPending, failedPendingUpdate{
						PendingID:     entry.row.ID,
						ChangesetID:   entry.row.ChangesetID,
						Error:         fmt.Sprintf("publish conflict: %v", singleErr),
						RevertToDraft: true,
					})
					continue
				}
				return nil, singleErr
			}
			curTreeID = singleRoots[0]
			filtered = append(filtered, entry)
			filteredRoots = append(filteredRoots, curTreeID)
		}
		publishable = filtered
		roots = filteredRoots
	}
	coalescedPathHeads := false
	if len(publishable) > 0 && batchCanCoalescePathHeads(publishable) {
		mutation, ok, err := s.coalescedPathHeadMutationForBatch(ctx, roots[len(roots)-1], publishable)
		if err != nil {
			return nil, err
		}
		if ok {
			if len(mutation.Rows) > 0 {
				build.PathHeadMutations = append(build.PathHeadMutations, mutation)
			}
			coalescedPathHeads = true
		}
	}
	for i, entry := range publishable {
		row := entry.row
		cs := entry.cs
		patchset := entry.patchset
		rootTreeID := roots[i]
		baseCommitID := build.CurrentCommitID
		now := baseTime.Add(time.Duration(len(build.PendingUpdates)) * time.Microsecond)
		message := storage.CommitMessage(cs.Title, cs.Description)
		if message == "" {
			message = "Submit " + storage.ShortChangesetID(row.ChangesetID)
		}
		commitID := objectid.CommitID(objectid.CommitObject{
			ParentIDs:    []string{build.CurrentCommitID},
			RootTreeID:   rootTreeID,
			Author:       cs.Author,
			Message:      message,
			CreatedAt:    now,
			ChangedPaths: patchset.ChangedPaths,
		})
		parentJSON, err := encodeJSON([]string{build.CurrentCommitID})
		if err != nil {
			return nil, err
		}
		changedJSON, err := encodeJSON(patchset.ChangedPaths)
		if err != nil {
			return nil, err
		}
		build.CommitInserts = append(build.CommitInserts, publishCommitInsert{
			ID:              commitID,
			FirstParentID:   build.CurrentCommitID,
			ParentIDsJSON:   parentJSON,
			RootTreeID:      rootTreeID,
			AuthorSubjectID: cs.Author,
			Message:         message,
			CreatedAt:       now,
			ChangedJSON:     changedJSON,
		})
		if !coalescedPathHeads {
			mutations, err := s.pathHeadMutationsForPatchsetRoot(ctx, rootTreeID, row.ChangesetID, row.PatchsetID, patchset.FileEdits)
			if err != nil {
				return nil, err
			}
			build.PathHeadMutations = append(build.PathHeadMutations, mutations...)
		}
		build.OutboxPayloads = append(build.OutboxPayloads, commitPublishedPayload{
			TargetRef:    claim.TargetRef,
			CommitID:     commitID,
			BaseCommitID: baseCommitID,
			ChangesetID:  row.ChangesetID,
			PatchsetID:   row.PatchsetID,
			ChangedPaths: patchset.ChangedPaths,
			CommittedAt:  now,
		})
		build.PendingUpdates = append(build.PendingUpdates, publishedPendingUpdate{PendingID: row.ID, CommitID: commitID})
		build.ChangesetUpdates = append(build.ChangesetUpdates, submittedChangesetUpdate{
			ChangesetID:       row.ChangesetID,
			CommitID:          commitID,
			StackID:           cs.StackID,
			AuthoringSliceID:  cs.AuthoringSliceID,
			Author:            cs.Author,
			Title:             cs.Title,
			Description:       cs.Description,
			ChangedPaths:      append([]string(nil), patchset.ChangedPaths...),
			ObservedUpdatedAt: cs.UpdatedAt,
		})
		build.CurrentCommitID = commitID
		build.UpdatedBy = cs.Author
		build.PublishLatencies = append(build.PublishLatencies, time.Since(row.CreatedAt))
	}
	if len(build.FailedPending) > 0 {
		finalRootTreeID := claim.RootTreeID
		if len(roots) > 0 {
			finalRootTreeID = roots[len(roots)-1]
		}
		reconciles, err := s.buildFailedPathHeadReconciles(ctx, claim.TargetRef, finalRootTreeID, build.FailedPending)
		if err != nil {
			return nil, err
		}
		build.FailedPathHeads = reconciles
	}
	return build, nil
}

func (s *ChangesetStore) buildFailedPathHeadReconciles(ctx context.Context, targetRef, rootTreeID string, failed []failedPendingUpdate) ([]failedPathHeadReconcile, error) {
	targetRef = normalizeTargetRef(targetRef)
	var out []failedPathHeadReconcile
	for _, item := range failed {
		rows, err := s.pubDB().QueryContext(ctx, `
			select path
			from path_heads
			where target_ref = $1 and accepted_changeset_id = $2
			order by path
		`, targetRef, item.ChangesetID)
		if err != nil {
			return nil, err
		}
		var paths []string
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				_ = rows.Close()
				return nil, err
			}
			paths = append(paths, p)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		for _, p := range paths {
			entry, err := s.repository.getEntryFromTree(ctx, rootTreeID, p)
			if errors.Is(err, ErrNotFound) {
				out = append(out, failedPathHeadReconcile{
					ChangesetID: item.ChangesetID,
					Head: PathHead{
						Path:             p,
						Exists:           false,
						EntryFingerprint: MissingEntryFingerprint(),
					},
				})
				continue
			}
			if err != nil {
				return nil, err
			}
			out = append(out, failedPathHeadReconcile{
				ChangesetID: item.ChangesetID,
				Head:        pathHeadFromTreeEntry(*entry),
			})
		}
	}
	return out, nil
}

func isDeterministicPublishTreeError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, treestore.ErrNotFound) || errors.Is(err, ErrConflict) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "is not a directory") ||
		strings.Contains(msg, "not a directory") ||
		strings.Contains(msg, "is a directory")
}

func (s *ChangesetStore) finalizePendingPublishBatch(ctx context.Context, claim *pendingPublishClaim, build *pendingPublishBuild) (bool, error) {
	firstChangesetID := ""
	if claim != nil && len(claim.Rows) > 0 {
		firstChangesetID = claim.Rows[0].ChangesetID
	}
	if claim != nil {
		if err := s.globalFreeze.check("finalize_pending_publish", claim.TargetRef, "", firstChangesetID); err != nil {
			return false, err
		}
	}
	tx, err := s.pubDB().BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	claimedIDs := make([]string, 0, len(claim.Rows))
	for _, row := range claim.Rows {
		claimedIDs = append(claimedIDs, row.ID)
	}
	if len(build.PendingUpdates) == 0 && len(build.FailedPending) == 0 {
		if err := resetPendingPublishClaimsTx(ctx, tx, claimedIDs, claim.ClaimToken); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	}
	// FOR NO KEY UPDATE, not FOR UPDATE: the publisher only moves commit_id, and
	// a full FOR UPDATE also blocks the FOR KEY SHARE that every pending_publish
	// insert takes through its target_ref foreign key. Submit locks changesets
	// and then inserts pending_publish (-> refs), while this transaction locks
	// refs and then changesets, so FOR UPDATE here deadlocked with concurrent
	// submits (e.g. SubmitStack while an earlier entry publishes).
	d := dialectForDB(s.pubDB())
	var lockedCommitID string
	err = tx.QueryRowContext(ctx, `
		select commit_id
		from refs
		where name = $1
		`+rowLockNoKeyUpdateDialect(d), claim.TargetRef).Scan(&lockedCommitID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if lockedCommitID != claim.OriginalCommitID {
		if err := resetPendingPublishClaimsTx(ctx, tx, claimedIDs, claim.ClaimToken); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		storage.RecordRefCASFailure()
		return true, ErrConflict
	}
	if len(build.PendingUpdates) == 0 {
		if err := markPendingFailedTx(ctx, tx, d, build.FailedPending, claim.ClaimToken); err != nil {
			return false, err
		}
		if err := reconcileFailedPathHeadsTx(ctx, tx, claim.TargetRef, build.FailedPathHeads); err != nil {
			return false, err
		}
		if err := resetPendingPublishClaimsTx(ctx, tx, build.SkippedPendingIDs, claim.ClaimToken); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		s.notifyPublishReverted(build.FailedPending)
		return false, nil
	}
	if err := lockPendingPublishChangesetsTx(ctx, tx, build.ChangesetUpdates); err != nil {
		if errors.Is(err, ErrConflict) {
			if resetErr := resetPendingPublishClaimsTx(ctx, tx, claimedIDs, claim.ClaimToken); resetErr != nil {
				return false, resetErr
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return false, commitErr
			}
			return true, err
		}
		return false, err
	}
	if err := markPendingPublishedTx(ctx, tx, d, build.PendingUpdates, claim.ClaimToken); err != nil {
		return false, err
	}
	if err := markPendingFailedTx(ctx, tx, d, build.FailedPending, claim.ClaimToken); err != nil {
		return false, err
	}
	if err := insertPublishedCommitsTx(ctx, tx, d, build.CommitInserts); err != nil {
		return false, err
	}
	if err := applyPublishPathHeadMutationsTx(ctx, tx, d, claim.TargetRef, build.PathHeadMutations); err != nil {
		return false, err
	}
	if err := reconcileFailedPathHeadsTx(ctx, tx, claim.TargetRef, build.FailedPathHeads); err != nil {
		return false, err
	}
	if err := resetPendingPublishClaimsTx(ctx, tx, build.SkippedPendingIDs, claim.ClaimToken); err != nil {
		return false, err
	}
	if err := markChangesetsSubmittedTx(ctx, tx, d, build.ChangesetUpdates); err != nil {
		return false, err
	}
	if err := advanceSubmittedStackChildrenTx(ctx, tx, build.ChangesetUpdates); err != nil {
		return false, err
	}
	if err := refreshClosedStackStatusesForSubmittedTx(ctx, tx, build.ChangesetUpdates); err != nil {
		return false, err
	}
	if err := insertCommitPublishedOutboxTx(ctx, tx, build.OutboxPayloads); err != nil {
		return false, err
	}
	if err := insertSubmittedEventsTx(ctx, tx, build); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `
		update refs
		set commit_id = $1, version = version + 1, updated_at = now(), updated_by = $2
		where name = $3 and commit_id = $4
	`, build.CurrentCommitID, build.UpdatedBy, claim.TargetRef, claim.OriginalCommitID)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected == 0 {
		storage.RecordRefCASFailure()
		return false, ErrConflict
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	s.notifyPublishReverted(build.FailedPending)
	return false, nil
}

func (s *ChangesetStore) notifyPublishReverted(failed []failedPendingUpdate) {
	if s == nil || s.onPublishReverted == nil || len(failed) == 0 {
		return
	}
	var ids []string
	for _, row := range failed {
		if row.RevertToDraft && row.ChangesetID != "" {
			ids = append(ids, row.ChangesetID)
		}
	}
	if len(ids) > 0 {
		s.onPublishReverted(ids)
	}
}

func (s *ChangesetStore) PendingPublishDepth(ctx context.Context) (int, error) {
	var depth int
	err := s.pubDB().QueryRowContext(ctx, `
		select count(*)
		from pending_publish
		where status = 'pending'
	`).Scan(&depth)
	return depth, err
}
