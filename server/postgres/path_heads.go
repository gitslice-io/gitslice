package postgres

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func applyPublishPathHeadMutationsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, mutations []publishPathHeadMutation) error {
	targetRef = normalizeTargetRef(targetRef)
	for _, mutation := range mutations {
		if mutation.DeletePath != "" {
			if err := markPathHeadDeletedRecursiveTx(ctx, tx, d, targetRef, mutation.DeletePath, mutation.ChangesetID, mutation.PatchsetID); err != nil {
				return err
			}
			continue
		}
		if len(mutation.Rows) > 0 {
			if err := upsertPathHeadsBatchTx(ctx, tx, d, targetRef, mutation.Rows); err != nil {
				return err
			}
			continue
		}
		if err := upsertPathHeadsTx(ctx, tx, d, targetRef, mutation.Heads, mutation.ChangesetID, mutation.PatchsetID); err != nil {
			return err
		}
	}
	return nil
}

type pathHeadRefreshTarget struct {
	Path      string
	Recursive bool
}

func (s *ChangesetStore) pathHeadMutationsForPatchsetRoot(ctx context.Context, rootTreeID, changesetID, patchsetID string, edits []*corev1.FileEdit) ([]publishPathHeadMutation, error) {
	var mutations []publishPathHeadMutation
	var pending []PathHead
	flushPending := func() {
		if len(pending) == 0 {
			return
		}
		mutations = append(mutations, publishPathHeadMutation{
			Heads:       append([]PathHead(nil), pending...),
			ChangesetID: changesetID,
			PatchsetID:  patchsetID,
		})
		pending = pending[:0]
	}
	for _, target := range pathHeadRefreshTargetsForEdits(edits) {
		entry, err := s.repository.getEntryFromTree(ctx, rootTreeID, target.Path)
		if errors.Is(err, ErrNotFound) {
			flushPending()
			mutations = append(mutations, publishPathHeadMutation{
				DeletePath:  target.Path,
				ChangesetID: changesetID,
				PatchsetID:  patchsetID,
			})
			continue
		}
		if err != nil {
			return nil, err
		}
		if target.Recursive && entry.Kind == "directory" {
			if err := s.appendPathHeadSubtree(ctx, rootTreeID, *entry, &pending); err != nil {
				return nil, err
			}
			continue
		}
		pending = append(pending, pathHeadFromTreeEntry(*entry))
	}
	flushPending()
	return mutations, nil
}

func (s *ChangesetStore) appendPathHeadSubtree(ctx context.Context, rootTreeID string, entry TreeEntry, heads *[]PathHead) error {
	*heads = append(*heads, pathHeadFromTreeEntry(entry))
	if entry.Kind != "directory" {
		return nil
	}
	children, err := s.repository.listDirectoryFromTree(ctx, rootTreeID, entry.Path)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := s.appendPathHeadSubtree(ctx, rootTreeID, child, heads); err != nil {
			return err
		}
	}
	return nil
}

func pathHeadRefreshTargetsForEdits(edits []*corev1.FileEdit) []pathHeadRefreshTarget {
	seen := map[string]bool{}
	for _, edit := range edits {
		if edit == nil {
			continue
		}
		switch edit.Op {
		case "mkdir":
			addPathHeadRefreshPath(seen, edit.Path, false, true)
		case "delete":
			addPathHeadRefreshPath(seen, edit.Path, true, true)
		case "rename":
			addPathHeadRefreshPath(seen, edit.OldPath, true, true)
			addPathHeadRefreshPath(seen, edit.Path, true, true)
		case "copy":
			addPathHeadRefreshPath(seen, edit.Path, true, true)
		default:
			addPathHeadRefreshPath(seen, edit.Path, false, false)
		}
	}
	out := make([]pathHeadRefreshTarget, 0, len(seen))
	for p, recursive := range seen {
		out = append(out, pathHeadRefreshTarget{Path: p, Recursive: recursive})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func addPathHeadRefreshPath(seen map[string]bool, p string, recursiveSelf, includeSelf bool) {
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" || p == "." {
		return
	}
	if includeSelf {
		seen[p] = seen[p] || recursiveSelf
	}
	for parent := path.Dir(p); parent != "" && parent != "/" && parent != "."; parent = path.Dir(parent) {
		if _, ok := seen[parent]; !ok {
			seen[parent] = false
		}
	}
}

func applyPathHeadEditsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, changesetID, patchsetID string, edits []*corev1.FileEdit) error {
	return applyPathHeadEditsWithLockedHeadsTx(ctx, tx, d, targetRef, changesetID, patchsetID, edits, lockedPathHeads{})
}

func applyPathHeadEditsWithLockedHeadsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, changesetID, patchsetID string, edits []*corev1.FileEdit, prelocked lockedPathHeads) error {
	targetRef = normalizeTargetRef(targetRef)
	writeSet := make(map[string]struct{}, len(edits)*2)
	writePaths := make([]string, 0, len(edits)*2)
	for _, edit := range edits {
		writeSet[edit.Path] = struct{}{}
		writePaths = append(writePaths, edit.Path)
		if edit.Op == "rename" || edit.Op == "copy" {
			writeSet[edit.OldPath] = struct{}{}
			writePaths = append(writePaths, edit.OldPath)
		}
	}
	ancestorPaths := make([]string, 0, len(edits)*2)
	for _, edit := range edits {
		if edit.Op == "delete" {
			continue
		}
		for anc := path.Dir(edit.Path); anc != "" && anc != "/" && anc != "." && strings.Count(anc, "/") >= 2; anc = path.Dir(anc) {
			if _, isWrite := writeSet[anc]; !isWrite {
				ancestorPaths = append(ancestorPaths, anc)
			}
		}
	}
	heads := make(map[string]PathHead, len(prelocked.heads)+len(writePaths)+len(ancestorPaths))
	for p, head := range prelocked.heads {
		heads[p] = head
	}
	missingAncestorPaths := make([]string, 0, len(ancestorPaths))
	for _, p := range uniqueSortedStrings(ancestorPaths) {
		if _, alreadyLocked := heads[p]; !alreadyLocked {
			missingAncestorPaths = append(missingAncestorPaths, p)
		}
	}
	missingWritePaths := make([]string, 0, len(writePaths))
	for _, p := range uniqueSortedStrings(writePaths) {
		if _, alreadyExclusive := prelocked.exclusive[p]; !alreadyExclusive {
			missingWritePaths = append(missingWritePaths, p)
		}
	}
	// Existing ancestor directories are only checked for existence by
	// ensureAncestorDirs and skipped when already present; locking them
	// FOR SHARE avoids serializing disjoint file submits on a shared parent.
	if len(missingAncestorPaths) > 0 {
		ancestorHeads, err := getPathHeadsSharedTx(ctx, tx, d, targetRef, missingAncestorPaths)
		if err != nil {
			return err
		}
		for p, head := range ancestorHeads {
			heads[p] = head
		}
	}
	if len(missingWritePaths) > 0 {
		writeHeads, err := getPathHeadsTx(ctx, tx, targetRef, missingWritePaths)
		if err != nil {
			return err
		}
		for p, head := range writeHeads {
			heads[p] = head
		}
	}
	blobs, err := getBlobsTx(ctx, tx, blobIDsForEdits(edits))
	if err != nil {
		return err
	}
	dirty := map[string]PathHead{}
	setHead := func(head PathHead) {
		heads[head.Path] = head
		dirty[head.Path] = head
	}
	ensureAncestorDirs := func(target string) {
		for anc := path.Dir(target); anc != "" && anc != "/" && anc != "." && strings.Count(anc, "/") >= 2; anc = path.Dir(anc) {
			if existing, ok := heads[anc]; ok && existing.Exists {
				continue
			}
			setHead(PathHead{
				Path:             anc,
				Exists:           true,
				EntryFingerprint: DirectoryEntryFingerprint(treestore.EmptyRootID()),
			})
		}
	}
	flushDirty := func() error {
		if len(dirty) == 0 {
			return nil
		}
		if err := upsertPathHeadsTx(ctx, tx, d, targetRef, pathHeadsFromMap(dirty), changesetID, patchsetID); err != nil {
			return err
		}
		clear(dirty)
		return nil
	}
	deleteRecursive := func(target string) error {
		if err := flushDirty(); err != nil {
			return err
		}
		if err := markPathHeadDeletedRecursiveTx(ctx, tx, d, targetRef, target, changesetID, patchsetID); err != nil {
			return err
		}
		prefix := strings.TrimRight(target, "/") + "/"
		for p := range heads {
			if p == target || strings.HasPrefix(p, prefix) {
				heads[p] = PathHead{
					Path:             p,
					Exists:           false,
					EntryFingerprint: MissingEntryFingerprint(),
				}
			}
		}
		return nil
	}
	for _, edit := range edits {
		switch edit.Op {
		case "mkdir":
			ensureAncestorDirs(edit.Path)
			setHead(PathHead{
				Path:             edit.Path,
				Exists:           true,
				EntryFingerprint: DirectoryEntryFingerprint(treestore.EmptyRootID()),
			})
		case "delete":
			if err := deleteRecursive(edit.Path); err != nil {
				return err
			}
		case "rename":
			head, ok := heads[edit.OldPath]
			if !ok || !head.Exists {
				return ErrConflict
			}
			if err := deleteRecursive(edit.OldPath); err != nil {
				return err
			}
			ensureAncestorDirs(edit.Path)
			head.Path = edit.Path
			setHead(head)
		case "copy":
			head, ok := heads[edit.OldPath]
			if !ok || !head.Exists {
				return ErrConflict
			}
			ensureAncestorDirs(edit.Path)
			head.Path = edit.Path
			setHead(head)
		default:
			blob, ok := blobs[edit.BlobId]
			if !ok {
				return ErrNotFound
			}
			ensureAncestorDirs(edit.Path)
			entry := FileEntry{
				Path:        edit.Path,
				BlobID:      blob.Id,
				ContentHash: blob.ContentHash,
				Mode:        edit.Mode,
				Size:        blob.Size,
			}
			setHead(pathHeadFromFile(entry))
		}
	}
	return flushDirty()
}

type publishPathHeadRow struct {
	Head        PathHead
	ChangesetID string
	PatchsetID  string
}

func upsertPathHeadsBatchTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, rows []publishPathHeadRow) error {
	if len(rows) == 0 {
		return nil
	}
	targetRef = normalizeTargetRef(targetRef)
	byPath := make(map[string]publishPathHeadRow, len(rows))
	for _, row := range rows {
		byPath[row.Head.Path] = row
	}
	normalized := make([]publishPathHeadRow, 0, len(byPath))
	for _, row := range byPath {
		normalized = append(normalized, row)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].Head.Path < normalized[j].Head.Path })

	now := time.Now().UTC()
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(normalized, 500, func(chunk []publishPathHeadRow) error {
		q := d.UpsertDoUpdateSQL(
			"path_heads",
			[]string{"target_ref", "path", `"exists"`, "entry_fingerprint", "blob_id", "content_hash", "mode", "size", "accepted_changeset_id", "accepted_patchset_id", "updated_at"},
			[]string{"target_ref", "path"},
			[]string{`"exists"`, "entry_fingerprint", "blob_id", "content_hash", "mode", "size", "accepted_changeset_id", "accepted_patchset_id", "updated_at"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*11)
		for _, row := range chunk {
			var blobID, contentHash, mode, size any
			if row.Head.Exists {
				blobID = row.Head.BlobID
				contentHash = row.Head.ContentHash
				mode = int32(row.Head.Mode)
				size = row.Head.Size
			}
			args = append(args,
				targetRef,
				row.Head.Path,
				row.Head.Exists,
				row.Head.EntryFingerprint,
				blobID,
				contentHash,
				mode,
				size,
				nullString(row.ChangesetID),
				nullString(row.PatchsetID),
				now,
			)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func upsertPathHeadTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, head PathHead, changesetID, patchsetID string) error {
	return upsertPathHeadsTx(ctx, tx, d, targetRef, []PathHead{head}, changesetID, patchsetID)
}

func upsertPathHeadsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, heads []PathHead, changesetID, patchsetID string) error {
	heads = normalizedPathHeads(heads)
	if len(heads) == 0 {
		return nil
	}
	targetRef = normalizeTargetRef(targetRef)
	now := time.Now().UTC()
	csID := nullString(changesetID)
	psID := nullString(patchsetID)
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(heads, 500, func(chunk []PathHead) error {
		q := d.UpsertDoUpdateSQL(
			"path_heads",
			[]string{"target_ref", "path", `"exists"`, "entry_fingerprint", "blob_id", "content_hash", "mode", "size", "accepted_changeset_id", "accepted_patchset_id", "updated_at"},
			[]string{"target_ref", "path"},
			[]string{`"exists"`, "entry_fingerprint", "blob_id", "content_hash", "mode", "size", "accepted_changeset_id", "accepted_patchset_id", "updated_at"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*11)
		for _, head := range chunk {
			var blobID, contentHash, mode, size any
			if head.Exists {
				blobID = head.BlobID
				contentHash = head.ContentHash
				mode = int32(head.Mode)
				size = head.Size
			}
			args = append(args,
				targetRef,
				head.Path,
				head.Exists,
				head.EntryFingerprint,
				blobID,
				contentHash,
				mode,
				size,
				csID,
				psID,
				now,
			)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func hasConflictingProvisionalPathHeadsTx(ctx context.Context, tx *sql.Tx, targetRef string, exactPaths, deletePrefixes []string) (bool, error) {
	if len(exactPaths) == 0 && len(deletePrefixes) == 0 {
		return false, nil
	}
	targetRef = normalizeTargetRef(targetRef)
	var hasPending bool
	if err := tx.QueryRowContext(ctx, `
		select exists(
			select 1
			from pending_publish
			where target_ref = $1
			  and status in ('pending', 'publishing')
		)
	`, targetRef).Scan(&hasPending); err != nil {
		return false, err
	}
	if !hasPending {
		return false, nil
	}
	if len(exactPaths) > 0 {
		var conflict bool
		err := sqldb.ChunkSlice(uniqueSortedStrings(exactPaths), 1000, func(chunk []string) error {
			if conflict {
				return nil
			}
			inSQL, inArgs := inClauseStrings(2, chunk)
			args := append([]any{targetRef}, inArgs...)
			return tx.QueryRowContext(ctx, `
				select exists(
					select 1
					from pending_publish pp
					join path_heads ph on ph.accepted_changeset_id = pp.changeset_id
					where pp.target_ref = $1
					  and pp.status in ('pending', 'publishing')
					  and ph.target_ref = $1
					  and ph.accepted_changeset_id is not null
					  and ph.accepted_changeset_id <> ''
					  and ph.path in (`+inSQL+`)
				)
			`, args...).Scan(&conflict)
		})
		if err != nil {
			return false, err
		}
		if conflict {
			return true, nil
		}
	}
	for _, prefix := range uniqueSortedStrings(deletePrefixes) {
		var conflict bool
		err := tx.QueryRowContext(ctx, `
			select exists(
				select 1
				from pending_publish pp
				join path_heads ph on ph.accepted_changeset_id = pp.changeset_id
				where pp.target_ref = $1
				  and pp.status in ('pending', 'publishing')
				  and ph.target_ref = $1
				  and ph.accepted_changeset_id is not null
				  and ph.accepted_changeset_id <> ''
				  and (ph.path = $2 or ph.path like $3 escape '\')
			)
		`, targetRef, prefix, likePrefixPattern(prefix)).Scan(&conflict)
		if err != nil {
			return false, err
		}
		if conflict {
			return true, nil
		}
	}
	return false, nil
}

func markPathHeadDeletedRecursiveTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef, p, changesetID, patchsetID string) error {
	targetRef = normalizeTargetRef(targetRef)
	var acceptedChangesetID, acceptedPatchsetID any
	if changesetID != "" {
		acceptedChangesetID = changesetID
	}
	if patchsetID != "" {
		acceptedPatchsetID = patchsetID
	}
	_, err := tx.ExecContext(ctx, `
		update path_heads
		set "exists" = false,
		    entry_fingerprint = $1,
		    blob_id = null,
		    content_hash = null,
		    mode = null,
		    size = null,
		    accepted_changeset_id = $2,
		    accepted_patchset_id = $3,
		    updated_at = now()
		where target_ref = $4 and (path = $5 or path like $6 escape '\')
	`, MissingEntryFingerprint(), acceptedChangesetID, acceptedPatchsetID, targetRef, p, likePrefixPattern(p))
	if err != nil {
		return err
	}
	return upsertPathHeadTx(ctx, tx, d, targetRef, PathHead{
		Path:             p,
		Exists:           false,
		EntryFingerprint: MissingEntryFingerprint(),
	}, changesetID, patchsetID)
}

func likePrefixPattern(p string) string {
	prefix := strings.TrimRight(p, "/") + "/"
	prefix = strings.ReplaceAll(prefix, `\`, `\\`)
	prefix = strings.ReplaceAll(prefix, `%`, `\%`)
	prefix = strings.ReplaceAll(prefix, `_`, `\_`)
	return prefix + "%"
}

func insertInitialPathHeadsTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, heads []PathHead) error {
	heads = normalizedPathHeads(heads)
	if len(heads) == 0 {
		return nil
	}
	targetRef = normalizeTargetRef(targetRef)
	now := time.Now().UTC()
	d = dialectOrDefault(d)
	return sqldb.ChunkSlice(heads, 500, func(chunk []PathHead) error {
		q := d.UpsertDoNothingSQL(
			"path_heads",
			[]string{"target_ref", "path", `"exists"`, "entry_fingerprint", "blob_id", "content_hash", "mode", "size", "accepted_changeset_id", "accepted_patchset_id", "updated_at"},
			[]string{"target_ref", "path"},
			len(chunk),
		)
		args := make([]any, 0, len(chunk)*11)
		for _, head := range chunk {
			var blobID, contentHash, mode, size any
			if head.Exists {
				blobID = head.BlobID
				contentHash = head.ContentHash
				mode = int32(head.Mode)
				size = head.Size
			}
			args = append(args,
				targetRef,
				head.Path,
				head.Exists,
				head.EntryFingerprint,
				blobID,
				contentHash,
				mode,
				size,
				nil,
				nil,
				now,
			)
		}
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

func normalizedPathHeads(heads []PathHead) []PathHead {
	byPath := make(map[string]PathHead, len(heads))
	for _, head := range heads {
		byPath[head.Path] = head
	}
	return pathHeadsFromMap(byPath)
}

func pathHeadsFromMap(heads map[string]PathHead) []PathHead {
	out := make([]PathHead, 0, len(heads))
	for _, head := range heads {
		out = append(out, head)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

func uniqueSortedStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func pathHeadFromFile(entry FileEntry) PathHead {
	return storage.PathHeadFromFile(entry)
}

func pathHeadFromTreeEntry(entry TreeEntry) PathHead {
	return storage.PathHeadFromTreeEntry(entry)
}
