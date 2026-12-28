package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const (
	gitImportPathHeadChunkSize = 2000
	gitImportPublishLeaseTTL   = 30 * time.Second
	gitImportPublishLeaseWait  = 2 * time.Second
)

// PublishGitImportBatch publishes a contiguous batch of imported Git commits
// onto TargetRef in one ApplyEditChain flush and one Postgres transaction,
// recording git_import_commits atomically with the ref update.
func (s *ChangesetStore) PublishGitImportBatch(ctx context.Context, in storage.GitImportBatchInput) ([]storage.GitImportPublishedCommit, error) {
	if len(in.Commits) == 0 {
		return nil, nil
	}
	if s.trees == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	targetRef := normalizeTargetRef(in.TargetRef)
	if err := s.globalFreeze.check("publish_git_import_batch", targetRef, "", in.ImportID); err != nil {
		return nil, err
	}
	if in.ImportID != "" {
		var storedImportRef, storedImportAccount string
		if err := s.db.QueryRowContext(ctx, `select target_ref, authoring_account from git_imports where id = $1`, in.ImportID).Scan(&storedImportRef, &storedImportAccount); err == nil {
			if ferr := s.globalFreeze.check("publish_git_import_batch", storedImportRef, storedImportAccount, in.ImportID); ferr != nil {
				return nil, ferr
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	// Resolve all referenced blobs once across the entire batch.
	allEdits := make([]*corev1.FileEdit, 0, len(in.Commits)*4)
	for _, commit := range in.Commits {
		allEdits = append(allEdits, commit.FileEdits...)
	}
	blobs, err := getBlobs(ctx, s.db, blobIDsForEdits(allEdits))
	if err != nil {
		return nil, err
	}
	editSets := make([][]treestore.FileEdit, len(in.Commits))
	for i, commit := range in.Commits {
		treeEdits := make([]treestore.FileEdit, 0, len(commit.FileEdits))
		for _, edit := range commit.FileEdits {
			te := treestore.FileEdit{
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
				te.File = &treestore.FileEntry{
					Path:        edit.Path,
					BlobID:      blob.Id,
					ContentHash: blob.ContentHash,
					Mode:        edit.Mode,
					Size:        blob.Size,
				}
			}
			treeEdits = append(treeEdits, te)
		}
		editSets[i] = treeEdits
	}

	if s.leases != nil {
		leaseName := storage.PublisherLeaseName(targetRef)
		leaseOwner, randErr := objectid.RandomID("imp")
		if randErr != nil || leaseOwner == "" {
			leaseOwner = "git_import"
		} else {
			leaseOwner = storage.FormatLeaseOwner("git_import", leaseOwner)
		}
		releaseLease, acquired, leaseErr := storage.AcquireLeaseWithRetry(
			ctx,
			s.leases,
			leaseName,
			leaseOwner,
			gitImportPublishLeaseTTL,
			gitImportPublishLeaseWait,
		)
		if leaseErr != nil {
			if ctx.Err() != nil {
				return nil, leaseErr
			}
			slog.Debug("git import publisher lease acquire failed; falling back to ref CAS", "ref", targetRef, "error", leaseErr)
		} else if acquired && releaseLease != nil {
			stopRenew := storage.KeepLeaseAlive(ctx, s.leases, leaseName, leaseOwner, gitImportPublishLeaseTTL)
			defer func() {
				stopRenew()
				releaseLease()
			}()
		}
	}

	var published []storage.GitImportPublishedCommit
	for attempt := 0; attempt < submitRetryAttempts; attempt++ {
		published, err = s.publishGitImportBatchOnce(ctx, in, targetRef, editSets, allEdits)
		if err == nil {
			storage.RecordPublishBatch(len(published), nil)
			return published, nil
		}
		if errors.Is(err, storage.ErrGlobalRefFrozen) || errors.Is(err, storage.ErrAccountRefChanged) || (!errors.Is(err, ErrConflict) && !isRetryableSerializationError(err)) || attempt == submitRetryAttempts-1 {
			storage.RecordPublishBatch(0, err)
			return nil, err
		}
		wait := time.Duration(attempt+1) * submitRetryBaseWait
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, err
}

func (s *ChangesetStore) publishGitImportBatchOnce(
	ctx context.Context,
	in storage.GitImportBatchInput,
	targetRef string,
	editSets [][]treestore.FileEdit,
	allEdits []*corev1.FileEdit,
) ([]storage.GitImportPublishedCommit, error) {
	var originalCommitID, originalRootTreeID string
	err := s.db.QueryRowContext(ctx, `
		select r.commit_id, c.root_tree_id
		from refs r
		join commits c on c.id = r.commit_id
		where r.name = $1
	`, targetRef).Scan(&originalCommitID, &originalRootTreeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	t0 := time.Now()
	roots, err := s.trees.ApplyEditChain(ctx, originalRootTreeID, editSets)
	if errors.Is(err, treestore.ErrNotFound) {
		return nil, ErrConflict
	}
	if err != nil {
		return nil, err
	}
	tApply := time.Now()
	finalRootTreeID := roots[len(roots)-1]
	pathHeadMutations, err := s.pathHeadMutationsForImportBatchRoot(ctx, originalRootTreeID, finalRootTreeID, allEdits)
	if err != nil {
		return nil, err
	}
	tPathHeads := time.Now()

	baseTime := time.Now().UTC().Truncate(time.Microsecond)
	currentCommitID := originalCommitID
	commitInserts := make([]publishCommitInsert, 0, len(in.Commits))
	changedPathRows := make([]batchCommitChangedPathRow, 0, len(allEdits))
	importRecords := make([]GitImportedCommitRecord, 0, len(in.Commits))
	published := make([]storage.GitImportPublishedCommit, 0, len(in.Commits))

	var finalCommittedAt time.Time
	for i, spec := range in.Commits {
		rootTreeID := roots[i]
		now := baseTime.Add(time.Duration(i) * time.Microsecond)
		finalCommittedAt = now
		message := storage.CommitMessage(spec.Title, spec.Description)
		if message == "" {
			message = "Import git commit " + spec.GitCommitID
		}
		commitID := objectid.CommitID(objectid.CommitObject{
			ParentIDs:    []string{currentCommitID},
			RootTreeID:   rootTreeID,
			Author:       in.SubjectID,
			Message:      message,
			CreatedAt:    now,
			ChangedPaths: spec.ChangedPaths,
		})
		parentJSON, err := encodeJSON([]string{currentCommitID})
		if err != nil {
			return nil, err
		}
		changedJSON, err := encodeJSON(spec.ChangedPaths)
		if err != nil {
			return nil, err
		}
		commitInserts = append(commitInserts, publishCommitInsert{
			ID:              commitID,
			FirstParentID:   currentCommitID,
			ParentIDsJSON:   parentJSON,
			RootTreeID:      rootTreeID,
			AuthorSubjectID: in.SubjectID,
			Message:         message,
			CreatedAt:       now,
			ChangedJSON:     changedJSON,
		})
		for _, p := range spec.ChangedPaths {
			changedPathRows = append(changedPathRows, batchCommitChangedPathRow{
				CommitID:    commitID,
				Path:        p,
				CommittedAt: now,
			})
		}
		if in.ImportID != "" {
			importRecords = append(importRecords, GitImportedCommitRecord{
				ImportID:         in.ImportID,
				GitCommitID:      spec.GitCommitID,
				NativeCommitID:   commitID,
				Message:          spec.Title,
				Position:         spec.Position,
				ChangedPathCount: len(spec.FileEdits),
				AuthorName:       spec.AuthorName,
				AuthorEmail:      spec.AuthorEmail,
				AuthoredAt:       spec.AuthoredAt,
				FullMessage:      spec.FullMessage,
			})
		}
		published = append(published, storage.GitImportPublishedCommit{
			GitCommitID:    spec.GitCommitID,
			NativeCommitID: commitID,
			Message:        spec.Title,
		})
		currentCommitID = commitID
	}

	batchOutbox := buildGitImportBatchOutboxPayload(targetRef, currentCommitID, finalCommittedAt, pathHeadMutations)

	guardAccount := ""
	if acct, ok := storage.ParseAccountMainRef(targetRef); ok {
		guardAccount = acct
	} else if in.ImportID != "" {
		_ = s.db.QueryRowContext(ctx, `select authoring_account from git_imports where id = $1`, in.ImportID).Scan(&guardAccount)
	}
	if guardAccount == "" {
		editPaths := make([]string, 0, len(allEdits))
		for _, edit := range allEdits {
			if edit != nil && edit.Path != "" {
				editPaths = append(editPaths, edit.Path)
			}
		}
		guardAccount = singleAccountForPaths(editPaths)
	}

	tTxStart := time.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if err := s.globalFreeze.check("publish_git_import_batch", targetRef, guardAccount, in.ImportID); err != nil {
		return nil, err
	}

	accountExists, err := lockAndVerifyAccountTargetRefWithExistsTx(ctx, tx, s.db, guardAccount, targetRef)
	if err != nil {
		return nil, err
	}
	if in.ImportID != "" {
		var storedImportRef string
		if err := tx.QueryRowContext(ctx, `select target_ref from git_imports where id = $1`, in.ImportID).Scan(&storedImportRef); err == nil {
			if ferr := s.globalFreeze.check("publish_git_import_batch", storedImportRef, guardAccount, in.ImportID); ferr != nil {
				return nil, ferr
			}
			if normalizeTargetRef(storedImportRef) != targetRef {
				return nil, fmt.Errorf("%w: git import %s targets %s, not %s", storage.ErrAccountRefChanged, in.ImportID, storedImportRef, targetRef)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	dialect := dialectForDB(s.db)
	var lockedCommitID string
	err = tx.QueryRowContext(ctx, `
		select commit_id
		from refs
		where name = $1
		`+rowLockNoKeyUpdateDialect(dialect), targetRef).Scan(&lockedCommitID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if lockedCommitID != originalCommitID {
		storage.RecordRefCASFailure()
		return nil, ErrConflict
	}
	var provisionalExact, provisionalPrefixes []string
	for _, m := range pathHeadMutations {
		if m.DeletePath != "" {
			provisionalPrefixes = append(provisionalPrefixes, m.DeletePath)
		}
		for _, h := range m.Heads {
			provisionalExact = append(provisionalExact, h.Path)
		}
	}
	hasProvisional, err := hasConflictingProvisionalPathHeadsTx(ctx, tx, targetRef, provisionalExact, provisionalPrefixes)
	if err != nil {
		return nil, err
	}
	if hasProvisional {
		return nil, ErrConflict
	}
	if err := insertPublishedCommitsTx(ctx, tx, dialect, commitInserts); err != nil {
		return nil, err
	}
	if err := insertBatchCommitChangedPathsTx(ctx, tx, dialect, targetRef, changedPathRows); err != nil {
		return nil, err
	}
	if err := applyPublishPathHeadMutationsTx(ctx, tx, dialect, targetRef, pathHeadMutations); err != nil {
		return nil, err
	}
	if err := insertGitImportBatchOutboxTx(ctx, tx, batchOutbox); err != nil {
		return nil, err
	}
	if len(importRecords) > 0 {
		if err := recordGitImportCommitsTx(ctx, tx, dialect, in.ImportID, importRecords); err != nil {
			return nil, err
		}
	}
	res, err := tx.ExecContext(ctx, `
		update refs
		set commit_id = $1, version = version + 1, updated_at = now(), updated_by = $2
		where name = $3 and commit_id = $4
	`, currentCommitID, in.SubjectID, targetRef, originalCommitID)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if affected == 0 {
		storage.RecordRefCASFailure()
		return nil, ErrConflict
	}
	if accountExists {
		if err := recordAccountMutationTx(ctx, tx, guardAccount, targetRef, "git_import_published", in.ImportID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	slog.Info("git import batch published",
		"commits", len(in.Commits),
		"edits", len(allEdits),
		"apply_ms", tApply.Sub(t0).Milliseconds(),
		"path_heads_ms", tPathHeads.Sub(tApply).Milliseconds(),
		"tx_ms", time.Since(tTxStart).Milliseconds(),
		"total_ms", time.Since(t0).Milliseconds(),
	)
	return published, nil
}

// pathHeadMutationsForImportBatchRoot refreshes path_heads for every path
// (including both files and their parent directories) touched across a batch
// of imported commits against the batch's final root tree. Deleted files and
// emptied parent directories are batched into bulk upsertPathHeadsTx chunks
// instead of issuing one recursive LIKE scan per deleted path.
func (s *ChangesetStore) pathHeadMutationsForImportBatchRoot(ctx context.Context, originalRootTreeID, finalRootTreeID string, edits []*corev1.FileEdit) ([]publishPathHeadMutation, error) {
	seen := map[string]bool{}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "delete":
			addImportPathHeadTarget(seen, edit.Path, true)
		case "rename":
			addImportPathHeadTarget(seen, edit.OldPath, true)
			addImportPathHeadTarget(seen, edit.Path, true)
		case "copy":
			addImportPathHeadTarget(seen, edit.Path, true)
		default:
			addImportPathHeadTarget(seen, edit.Path, false)
		}
	}
	targets := make([]pathHeadRefreshTarget, 0, len(seen))
	for p, recursive := range seen {
		targets = append(targets, pathHeadRefreshTarget{Path: p, Recursive: recursive})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Path < targets[j].Path })

	var mutations []publishPathHeadMutation
	var pending []PathHead
	flushPending := func() {
		for start := 0; start < len(pending); start += gitImportPathHeadChunkSize {
			end := min(start+gitImportPathHeadChunkSize, len(pending))
			mutations = append(mutations, publishPathHeadMutation{
				Heads: append([]PathHead(nil), pending[start:end]...),
			})
		}
		pending = pending[:0]
	}
	for _, target := range targets {
		entry, err := s.repository.getEntryFromTree(ctx, finalRootTreeID, target.Path)
		if errors.Is(err, ErrNotFound) {
			if target.Recursive {
				origEntry, origErr := s.repository.getEntryFromTree(ctx, originalRootTreeID, target.Path)
				if origErr == nil && origEntry != nil && origEntry.Kind == "directory" {
					flushPending()
					mutations = append(mutations, publishPathHeadMutation{
						DeletePath: target.Path,
					})
					continue
				}
				if origErr != nil && !errors.Is(origErr, ErrNotFound) {
					return nil, origErr
				}
			}
			pending = append(pending, PathHead{
				Path:             target.Path,
				Exists:           false,
				EntryFingerprint: MissingEntryFingerprint(),
			})
			continue
		}
		if err != nil {
			return nil, err
		}
		if target.Recursive && entry.Kind == "directory" {
			if err := s.appendPathHeadSubtree(ctx, finalRootTreeID, *entry, &pending); err != nil {
				return nil, err
			}
			continue
		}
		pending = append(pending, pathHeadFromTreeEntry(*entry))
	}
	flushPending()
	return mutations, nil
}

func addImportPathHeadTarget(seen map[string]bool, p string, recursive bool) {
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" || p == "." {
		return
	}
	seen[p] = seen[p] || recursive
	for parent := path.Dir(p); parent != "" && parent != "/" && parent != "."; parent = path.Dir(parent) {
		if _, ok := seen[parent]; !ok {
			seen[parent] = false
		}
	}
}

func recordGitImportCommitsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, importID string, records []GitImportedCommitRecord) error {
	if len(records) == 0 {
		return nil
	}
	d = dialectOrDefault(d)
	upsertSQL := upsertDoUpdateValuesSQL(
		d,
		"git_import_commits",
		[]string{
			"import_id", "git_commit_id", "native_commit_id", "message", "position", "changed_path_count",
			"author_name", "author_email", "authored_at", "full_message",
		},
		[]string{"$1", "$2", "$3", "$4", "$5", "$6", "$7", "$8", "$9", "$10"},
		[]string{"import_id", "git_commit_id"},
		[]string{
			"native_commit_id", "message", "position", "changed_path_count",
			"author_name", "author_email", "authored_at", "full_message",
		},
		nil,
	)
	for _, record := range records {
		var authoredAt any
		if record.AuthoredAt != "" {
			parsed, err := time.Parse(time.RFC3339Nano, record.AuthoredAt)
			if err != nil {
				return fmt.Errorf("%w: authored_at %q: %v", ErrInvalid, record.AuthoredAt, err)
			}
			authoredAt = parsed
		}
		if _, err := tx.ExecContext(ctx, upsertSQL,
			importID, record.GitCommitID, record.NativeCommitID, record.Message, record.Position, record.ChangedPathCount,
			record.AuthorName, record.AuthorEmail, authoredAt, record.FullMessage,
		); err != nil {
			return err
		}
	}
	last := records[len(records)-1]
	_, err := tx.ExecContext(ctx, `
		update git_imports
		set imported_count = (select count(*) from git_import_commits where import_id = $3),
		    last_git_commit_id = $1,
		    final_native_commit_id = $2,
		    updated_at = now()
		where id = $3
	`, last.GitCommitID, last.NativeCommitID, importID)
	return err
}

type batchCommitChangedPathRow struct {
	CommitID    string
	Path        string
	CommittedAt time.Time
}

type gitImportBatchOutboxUpsert struct {
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	ContentHash string `json:"content_hash,omitempty"`
	Mode        uint32 `json:"mode,omitempty"`
}

type gitImportBatchOutboxPayload struct {
	TargetRef      string                       `json:"target_ref"`
	CommitID       string                       `json:"commit_id"`
	CommittedAt    time.Time                    `json:"committed_at"`
	Upserts        []gitImportBatchOutboxUpsert `json:"upserts,omitempty"`
	Deletes        []string                     `json:"deletes,omitempty"`
	DeletePrefixes []string                     `json:"delete_prefixes,omitempty"`
}

func buildGitImportBatchOutboxPayload(targetRef, finalCommitID string, committedAt time.Time, mutations []publishPathHeadMutation) gitImportBatchOutboxPayload {
	payload := gitImportBatchOutboxPayload{
		TargetRef:   targetRef,
		CommitID:    finalCommitID,
		CommittedAt: committedAt,
	}
	upsertByPath := map[string]gitImportBatchOutboxUpsert{}
	deleteSet := map[string]struct{}{}
	prefixSet := map[string]struct{}{}
	for _, mutation := range mutations {
		if mutation.DeletePath != "" {
			prefixSet[mutation.DeletePath] = struct{}{}
			continue
		}
		for _, head := range mutation.Heads {
			if !head.Exists {
				deleteSet[head.Path] = struct{}{}
				delete(upsertByPath, head.Path)
				continue
			}
			kind := "directory"
			if head.ContentHash != "" {
				kind = "file"
			}
			delete(deleteSet, head.Path)
			upsertByPath[head.Path] = gitImportBatchOutboxUpsert{
				Path:        head.Path,
				Kind:        kind,
				ContentHash: head.ContentHash,
				Mode:        head.Mode,
			}
		}
	}
	if len(upsertByPath) > 0 {
		payload.Upserts = make([]gitImportBatchOutboxUpsert, 0, len(upsertByPath))
		for _, u := range upsertByPath {
			payload.Upserts = append(payload.Upserts, u)
		}
		sort.Slice(payload.Upserts, func(i, j int) bool { return payload.Upserts[i].Path < payload.Upserts[j].Path })
	}
	if len(deleteSet) > 0 {
		payload.Deletes = make([]string, 0, len(deleteSet))
		for p := range deleteSet {
			payload.Deletes = append(payload.Deletes, p)
		}
		sort.Strings(payload.Deletes)
	}
	if len(prefixSet) > 0 {
		payload.DeletePrefixes = make([]string, 0, len(prefixSet))
		for p := range prefixSet {
			payload.DeletePrefixes = append(payload.DeletePrefixes, p)
		}
		sort.Strings(payload.DeletePrefixes)
	}
	return payload
}

func insertBatchCommitChangedPathsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, rows []batchCommitChangedPathRow) error {
	if len(rows) == 0 {
		return nil
	}
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(rows, 1000, func(chunk []batchCommitChangedPathRow) error {
		q := d.UpsertDoNothingSQL(
			"commit_changed_paths",
			[]string{"target_ref", "commit_id", "path", "committed_at"},
			nil,
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*4)
		for _, row := range chunk {
			args = append(args, targetRef, row.CommitID, row.Path, row.CommittedAt)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func insertGitImportBatchOutboxTx(ctx context.Context, tx *sql.Tx, payload gitImportBatchOutboxPayload) error {
	raw, err := encodeJSON(payload)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		insert into outbox(kind, target_ref, payload, created_at)
		values ($1, $2, $3, $4)
	`, outboxKindGitImportBatchPublished, payload.TargetRef, raw, payload.CommittedAt)
	return err
}
