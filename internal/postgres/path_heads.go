package postgres

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func applyPublishPathHeadMutationsTx(ctx context.Context, tx *sql.Tx, mutations []publishPathHeadMutation) error {
	for _, mutation := range mutations {
		if mutation.DeletePath != "" {
			if err := markPathHeadDeletedRecursiveTx(ctx, tx, mutation.DeletePath, mutation.ChangesetID, mutation.PatchsetID); err != nil {
				return err
			}
			continue
		}
		if len(mutation.Rows) > 0 {
			if err := upsertPathHeadsBatchTx(ctx, tx, mutation.Rows); err != nil {
				return err
			}
			continue
		}
		if err := upsertPathHeadsTx(ctx, tx, mutation.Heads, mutation.ChangesetID, mutation.PatchsetID); err != nil {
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

func applyPathHeadEditsTx(ctx context.Context, tx *sql.Tx, changesetID, patchsetID string, edits []*corev1.FileEdit) error {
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
	// Existing ancestor directories are only checked for existence by
	// ensureAncestorDirs and skipped when already present; locking them
	// FOR SHARE avoids serializing disjoint file submits on a shared parent.
	heads, err := getPathHeadsSharedTx(ctx, tx, uniqueSortedStrings(ancestorPaths))
	if err != nil {
		return err
	}
	writeHeads, err := getPathHeadsTx(ctx, tx, uniqueSortedStrings(writePaths))
	if err != nil {
		return err
	}
	for p, head := range writeHeads {
		heads[p] = head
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
		if err := upsertPathHeadsTx(ctx, tx, pathHeadsFromMap(dirty), changesetID, patchsetID); err != nil {
			return err
		}
		clear(dirty)
		return nil
	}
	deleteRecursive := func(target string) error {
		if err := flushDirty(); err != nil {
			return err
		}
		if err := markPathHeadDeletedRecursiveTx(ctx, tx, target, changesetID, patchsetID); err != nil {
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

func upsertPathHeadsBatchTx(ctx context.Context, tx *sql.Tx, rows []publishPathHeadRow) error {
	if len(rows) == 0 {
		return nil
	}
	byPath := make(map[string]publishPathHeadRow, len(rows))
	for _, row := range rows {
		byPath[row.Head.Path] = row
	}
	normalized := make([]publishPathHeadRow, 0, len(byPath))
	for _, row := range byPath {
		normalized = append(normalized, row)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].Head.Path < normalized[j].Head.Path })

	paths := make([]string, 0, len(normalized))
	exists := make([]bool, 0, len(normalized))
	entryFingerprints := make([]string, 0, len(normalized))
	blobIDs := make([]string, 0, len(normalized))
	contentHashes := make([]string, 0, len(normalized))
	modes := make([]int64, 0, len(normalized))
	sizes := make([]int64, 0, len(normalized))
	changesetIDs := make([]string, 0, len(normalized))
	patchsetIDs := make([]string, 0, len(normalized))
	for _, row := range normalized {
		paths = append(paths, row.Head.Path)
		exists = append(exists, row.Head.Exists)
		entryFingerprints = append(entryFingerprints, row.Head.EntryFingerprint)
		blobIDs = append(blobIDs, row.Head.BlobID)
		contentHashes = append(contentHashes, row.Head.ContentHash)
		modes = append(modes, int64(row.Head.Mode))
		sizes = append(sizes, row.Head.Size)
		changesetIDs = append(changesetIDs, row.ChangesetID)
		patchsetIDs = append(patchsetIDs, row.PatchsetID)
	}
	_, err := tx.ExecContext(ctx, `
		insert into path_heads(path, exists, entry_fingerprint, blob_id, content_hash, mode, size, accepted_changeset_id, accepted_patchset_id, updated_at)
		select input.path,
		       input.path_exists,
		       input.entry_fingerprint,
		       case when input.path_exists then input.blob_id end,
		       case when input.path_exists then input.content_hash end,
		       case when input.path_exists then input.mode::integer end,
		       case when input.path_exists then input.size end,
		       nullif(input.accepted_changeset_id, ''),
		       nullif(input.accepted_patchset_id, ''),
		       now()
		from unnest(
			$1::text[], $2::boolean[], $3::text[], $4::text[],
			$5::text[], $6::bigint[], $7::bigint[], $8::text[], $9::text[]
		) as input(path, path_exists, entry_fingerprint, blob_id, content_hash, mode, size, accepted_changeset_id, accepted_patchset_id)
		on conflict (path) do update
		set exists = excluded.exists,
		    entry_fingerprint = excluded.entry_fingerprint,
		    blob_id = excluded.blob_id,
		    content_hash = excluded.content_hash,
		    mode = excluded.mode,
		    size = excluded.size,
		    accepted_changeset_id = excluded.accepted_changeset_id,
		    accepted_patchset_id = excluded.accepted_patchset_id,
		    updated_at = now()
	`, paths, exists, entryFingerprints, blobIDs, contentHashes, modes, sizes, changesetIDs, patchsetIDs)
	return err
}

func upsertPathHeadTx(ctx context.Context, tx *sql.Tx, head PathHead, changesetID, patchsetID string) error {
	return upsertPathHeadsTx(ctx, tx, []PathHead{head}, changesetID, patchsetID)
}

func upsertPathHeadsTx(ctx context.Context, tx *sql.Tx, heads []PathHead, changesetID, patchsetID string) error {
	heads = normalizedPathHeads(heads)
	if len(heads) == 0 {
		return nil
	}
	batch := newPathHeadBatch(heads)
	_, err := tx.ExecContext(ctx, `
		insert into path_heads(path, exists, entry_fingerprint, blob_id, content_hash, mode, size, accepted_changeset_id, accepted_patchset_id, updated_at)
		select input.path,
		       input.path_exists,
		       input.entry_fingerprint,
		       case when input.path_exists then input.blob_id end,
		       case when input.path_exists then input.content_hash end,
		       case when input.path_exists then input.mode::integer end,
		       case when input.path_exists then input.size end,
		       $8::text,
		       $9::text,
		       now()
		from unnest(
			$1::text[], $2::boolean[], $3::text[], $4::text[],
			$5::text[], $6::bigint[], $7::bigint[]
		) as input(path, path_exists, entry_fingerprint, blob_id, content_hash, mode, size)
		on conflict (path) do update
		set exists = excluded.exists,
		    entry_fingerprint = excluded.entry_fingerprint,
		    blob_id = excluded.blob_id,
		    content_hash = excluded.content_hash,
		    mode = excluded.mode,
		    size = excluded.size,
		    accepted_changeset_id = excluded.accepted_changeset_id,
		    accepted_patchset_id = excluded.accepted_patchset_id,
		    updated_at = now()
	`, batch.paths, batch.exists, batch.entryFingerprints, batch.blobIDs, batch.contentHashes, batch.modes, batch.sizes,
		nullString(changesetID), nullString(patchsetID))
	return err
}

func hasConflictingProvisionalPathHeadsTx(ctx context.Context, tx *sql.Tx, exactPaths, deletePrefixes []string) (bool, error) {
	if len(exactPaths) > 0 {
		var conflict bool
		err := tx.QueryRowContext(ctx, `
			select exists(
				select 1
				from path_heads ph
				join pending_publish pp on pp.changeset_id = ph.accepted_changeset_id
				where ph.path = any($1)
				  and pp.status in ('pending', 'publishing')
			)
		`, uniqueSortedStrings(exactPaths)).Scan(&conflict)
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
				from path_heads ph
				join pending_publish pp on pp.changeset_id = ph.accepted_changeset_id
				where (ph.path = $1 or ph.path like $2 escape '\')
				  and pp.status in ('pending', 'publishing')
			)
		`, prefix, likePrefixPattern(prefix)).Scan(&conflict)
		if err != nil {
			return false, err
		}
		if conflict {
			return true, nil
		}
	}
	return false, nil
}

func markPathHeadDeletedRecursiveTx(ctx context.Context, tx *sql.Tx, p, changesetID, patchsetID string) error {
	var acceptedChangesetID, acceptedPatchsetID any
	if changesetID != "" {
		acceptedChangesetID = changesetID
	}
	if patchsetID != "" {
		acceptedPatchsetID = patchsetID
	}
	_, err := tx.ExecContext(ctx, `
		update path_heads
		set exists = false,
		    entry_fingerprint = $1,
		    blob_id = null,
		    content_hash = null,
		    mode = null,
		    size = null,
		    accepted_changeset_id = $2,
		    accepted_patchset_id = $3,
		    updated_at = now()
		where path = $4 or path like $5
		escape '\'
	`, MissingEntryFingerprint(), acceptedChangesetID, acceptedPatchsetID, p, likePrefixPattern(p))
	if err != nil {
		return err
	}
	return upsertPathHeadTx(ctx, tx, PathHead{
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

func insertInitialPathHeadsTx(ctx context.Context, tx *sql.Tx, heads []PathHead) error {
	heads = normalizedPathHeads(heads)
	if len(heads) == 0 {
		return nil
	}
	batch := newPathHeadBatch(heads)
	_, err := tx.ExecContext(ctx, `
		insert into path_heads(path, exists, entry_fingerprint, blob_id, content_hash, mode, size, accepted_changeset_id, accepted_patchset_id, updated_at)
		select input.path,
		       input.path_exists,
		       input.entry_fingerprint,
		       case when input.path_exists then input.blob_id end,
		       case when input.path_exists then input.content_hash end,
		       case when input.path_exists then input.mode::integer end,
		       case when input.path_exists then input.size end,
		       null,
		       null,
		       now()
		from unnest(
			$1::text[], $2::boolean[], $3::text[], $4::text[],
			$5::text[], $6::bigint[], $7::bigint[]
		) as input(path, path_exists, entry_fingerprint, blob_id, content_hash, mode, size)
		on conflict (path) do nothing
	`, batch.paths, batch.exists, batch.entryFingerprints, batch.blobIDs, batch.contentHashes, batch.modes, batch.sizes)
	return err
}

type pathHeadBatch struct {
	paths             []string
	exists            []bool
	entryFingerprints []string
	blobIDs           []string
	contentHashes     []string
	modes             []int64
	sizes             []int64
}

func newPathHeadBatch(heads []PathHead) pathHeadBatch {
	batch := pathHeadBatch{
		paths:             make([]string, 0, len(heads)),
		exists:            make([]bool, 0, len(heads)),
		entryFingerprints: make([]string, 0, len(heads)),
		blobIDs:           make([]string, 0, len(heads)),
		contentHashes:     make([]string, 0, len(heads)),
		modes:             make([]int64, 0, len(heads)),
		sizes:             make([]int64, 0, len(heads)),
	}
	for _, head := range heads {
		batch.paths = append(batch.paths, head.Path)
		batch.exists = append(batch.exists, head.Exists)
		batch.entryFingerprints = append(batch.entryFingerprints, head.EntryFingerprint)
		batch.blobIDs = append(batch.blobIDs, head.BlobID)
		batch.contentHashes = append(batch.contentHashes, head.ContentHash)
		batch.modes = append(batch.modes, int64(head.Mode))
		batch.sizes = append(batch.sizes, head.Size)
	}
	return batch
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
