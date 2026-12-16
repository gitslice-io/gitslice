package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

var (
	_ storage.ObjectGCBackend           = (*DB)(nil)
	_ storage.ObjectGCBackend           = (*backendAdapter)(nil)
	_ storage.PagedObjectGCSource       = (*postgresObjectGCSource)(nil)
	_ storage.PagedPackedTreeGCSource   = (*postgresObjectGCSource)(nil)
	_ storage.PackedPackGCSource        = (*postgresObjectGCSource)(nil)
	_ storage.TreeObjectReaderSource    = (*postgresObjectGCSource)(nil)
	_ storage.BatchCommitObjectGCSource = (*postgresObjectGCSource)(nil)
)

const (
	objectGCDeleteChunkSize      = 500
	objectGCPatchsetReadWorkers  = 16
	objectGCCommitQueryChunkSize = 1000
)

// RunObjectGC executes online reachable-graph mark-and-sweep garbage collection
// over the SQL metadata tables and the configured objectstore.Store.
//
// If objects is nil, RunObjectGC falls back to the database's configured
// logObjects store when set. If objects does not implement storage.ObjectLister,
// storage.RunObjectGC safely falls back to sweeping metadata-tracked blob
// candidates only.
func (d *DB) RunObjectGC(ctx context.Context, objects objectstore.Store, opts storage.ObjectGCOptions) (storage.ObjectGCStats, error) {
	if d == nil {
		return storage.ObjectGCStats{}, storage.ErrInvalid
	}
	if objects == nil {
		objects = d.logObjects
	}
	return storage.RunObjectGC(ctx, &postgresObjectGCSource{d: d}, objects, opts)
}

type postgresObjectGCSource struct {
	d *DB
}

func (p *postgresObjectGCSource) CollectGCRoots(ctx context.Context, objects objectstore.Store, cutoff time.Time) (storage.ObjectGCRoots, error) {
	var roots storage.ObjectGCRoots
	rdb := p.d.readDB()

	// 1. All refs (refs/global/main, per-account refs, etc.).
	refCommits, err := querySlice(ctx, rdb, scanString, `select commit_id from refs order by name`)
	if err != nil {
		return roots, fmt.Errorf("load ref gc roots: %w", err)
	}
	for _, commitID := range refCommits {
		roots.RootCount++
		if id := strings.TrimSpace(commitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}

	// 2. All slice tags.
	tagCommits, err := querySlice(ctx, rdb, scanString, `
		select commit_id
		from slice_tags
		where commit_id <> ''
		order by slice_id, name
	`)
	if err != nil {
		return roots, fmt.Errorf("load slice tag gc roots: %w", err)
	}
	for _, commitID := range tagCommits {
		roots.RootCount++
		if id := strings.TrimSpace(commitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}

	// 3. All slice releases and their downloadable release assets.
	releaseCommits, err := querySlice(ctx, rdb, scanString, `
		select commit_id
		from releases
		where commit_id <> ''
		order by id
	`)
	if err != nil {
		return roots, fmt.Errorf("load release gc roots: %w", err)
	}
	for _, commitID := range releaseCommits {
		roots.RootCount++
		if id := strings.TrimSpace(commitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}
	releaseAssetKeys, err := querySlice(ctx, rdb, scanString, `
		select object_key
		from release_assets
		where object_key <> ''
		order by id
	`)
	if err != nil {
		return roots, fmt.Errorf("load release asset gc roots: %w", err)
	}
	for _, key := range releaseAssetKeys {
		if k := strings.TrimSpace(key); k != "" {
			roots.ObjectKeys = append(roots.ObjectKeys, k)
		}
	}

	// 4. Open, draft, unlanded submitted, and recently abandoned/discarded changesets.
	if err := p.collectChangesetRoots(ctx, objects, cutoff, &roots); err != nil {
		return roots, err
	}

	// 5. Pending publish queue entries (non-failed).
	if err := p.collectPendingPublishRoots(ctx, objects, &roots); err != nil {
		return roots, err
	}

	return roots, nil
}

func (p *postgresObjectGCSource) collectChangesetRoots(ctx context.Context, objects objectstore.Store, cutoff time.Time, roots *storage.ObjectGCRoots) error {
	rdb := p.d.readDB()
	rows, err := rdb.QueryContext(ctx, `
		select id, base_commit_id, coalesce(commit_id, '')
		from changesets
		where (
			lower(status) not in ('submitted', 'abandoned', 'discarded', 'terminal_discarded', 'terminal-discarded', 'rejected', 'closed', 'cancelled', 'canceled')
			or (lower(status) = 'submitted' and coalesce(commit_id, '') = '')
			or (lower(status) <> 'submitted' and updated_at >= $1)
		)
		order by created_at, id
	`, cutoff.UTC())
	if err != nil {
		return fmt.Errorf("load changeset gc roots: %w", err)
	}
	for rows.Next() {
		var csID, baseCommitID, commitID string
		if err := rows.Scan(&csID, &baseCommitID, &commitID); err != nil {
			_ = rows.Close()
			return err
		}
		roots.RootCount++
		if id := strings.TrimSpace(baseCommitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
		if id := strings.TrimSpace(commitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	return p.collectPatchsetRoots(ctx, objects, roots, `
		select p.id, p.changeset_id, p.base_commit_id, p.file_edits, p.path_bases,
		       p.conflicts, p.base_tree_id, p.result_tree_id, p.payload_object_key
		from patchsets p
		join changesets c on c.id = p.changeset_id
		where (
			lower(c.status) not in ('submitted', 'abandoned', 'discarded', 'terminal_discarded', 'terminal-discarded', 'rejected', 'closed', 'cancelled', 'canceled')
			or (lower(c.status) = 'submitted' and coalesce(c.commit_id, '') = '')
			or (lower(c.status) <> 'submitted' and c.updated_at >= $1)
		)
		order by c.created_at, c.id, p.number, p.id
	`, cutoff.UTC())
}

func (p *postgresObjectGCSource) collectPendingPublishRoots(ctx context.Context, objects objectstore.Store, roots *storage.ObjectGCRoots) error {
	rows, err := p.d.readDB().QueryContext(ctx, `
		select base_ref_commit_id, coalesce(commit_id, '')
		from pending_publish
		where status <> 'failed'
		order by sequence, id
	`)
	if err != nil {
		return fmt.Errorf("load pending_publish gc roots: %w", err)
	}
	for rows.Next() {
		var baseRefCommitID, commitID string
		if err := rows.Scan(&baseRefCommitID, &commitID); err != nil {
			_ = rows.Close()
			return err
		}
		roots.RootCount++
		if id := strings.TrimSpace(baseRefCommitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
		if id := strings.TrimSpace(commitID); id != "" {
			roots.CommitIDs = append(roots.CommitIDs, id)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	return p.collectPatchsetRoots(ctx, objects, roots, `
		select distinct p.id, p.changeset_id, p.base_commit_id, p.file_edits, p.path_bases,
		       p.conflicts, p.base_tree_id, p.result_tree_id, p.payload_object_key
		from patchsets p
		join pending_publish pending on pending.changeset_id = p.changeset_id
		where pending.status <> 'failed'
		order by p.changeset_id, p.id
	`)
}

func (p *postgresObjectGCSource) collectPatchsetRoots(ctx context.Context, objects objectstore.Store, roots *storage.ObjectGCRoots, query string, args ...any) error {
	rows, err := p.d.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("load patchset gc roots: %w", err)
	}
	type scannedPatchset struct {
		patchset   gcPatchsetRoot
		payloadKey string
	}
	var scanned []scannedPatchset
	for rows.Next() {
		ps, payloadKey, err := scanGCPatchsetRoot(rows)
		if err != nil {
			_ = rows.Close()
			return err
		}
		scanned = append(scanned, scannedPatchset{patchset: ps, payloadKey: payloadKey})
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	reader := storage.ObjectReader(objects)
	if reader == nil && p.d.logObjects != nil {
		reader = p.d.logObjects
	}

	if reader != nil {
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(objectGCPatchsetReadWorkers)
		for i := range scanned {
			i := i
			key := scanned[i].payloadKey
			if key == "" || key == storage.EmptyObjectKeySentinel {
				continue
			}
			psID := scanned[i].patchset.ID
			group.Go(func() error {
				payload, err := storage.ReadArchivedPatchsetPayload(groupCtx, reader, key)
				if err != nil {
					return fmt.Errorf("patchset %s archived payload %s: %w", psID, key, err)
				}
				if payload != nil {
					scanned[i].patchset.FileEdits = payload.FileEdits
					scanned[i].patchset.PathBases = payload.PathBases
					scanned[i].patchset.Conflicts = payload.Conflicts
				}
				return nil
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
	}

	for _, item := range scanned {
		if item.payloadKey != "" && item.payloadKey != storage.EmptyObjectKeySentinel {
			roots.ObjectKeys = append(roots.ObjectKeys, item.payloadKey)
		}
		appendPatchsetToGCRoots(roots, item.patchset)
	}
	return nil
}

func appendPatchsetToGCRoots(roots *storage.ObjectGCRoots, ps gcPatchsetRoot) {
	if id := strings.TrimSpace(ps.BaseCommitID); id != "" {
		roots.CommitIDs = append(roots.CommitIDs, id)
	}
	if id := strings.TrimSpace(ps.BaseTreeID); id != "" {
		roots.TreeIDs = append(roots.TreeIDs, id)
	}
	if id := strings.TrimSpace(ps.ResultTreeID); id != "" {
		roots.TreeIDs = append(roots.TreeIDs, id)
	}
	for _, edit := range ps.FileEdits {
		if edit == nil {
			continue
		}
		if id := strings.TrimSpace(edit.BlobId); id != "" {
			roots.BlobIDs = append(roots.BlobIDs, id)
		}
		if h := strings.TrimSpace(edit.ContentHash); h != "" {
			roots.ContentHashes = append(roots.ContentHashes, h)
		}
	}
	for _, base := range ps.PathBases {
		if base == nil {
			continue
		}
		if id := strings.TrimSpace(base.BlobId); id != "" {
			roots.BlobIDs = append(roots.BlobIDs, id)
		}
		if h := strings.TrimSpace(base.ContentHash); h != "" {
			roots.ContentHashes = append(roots.ContentHashes, h)
		}
		if id := strings.TrimSpace(base.TreeId); id != "" {
			roots.TreeIDs = append(roots.TreeIDs, id)
		}
	}
	for _, conflict := range ps.Conflicts {
		if conflict == nil {
			continue
		}
		for _, h := range []string{conflict.BaseContentHash, conflict.LocalContentHash, conflict.RemoteContentHash} {
			if h = strings.TrimSpace(h); h != "" {
				roots.ContentHashes = append(roots.ContentHashes, h)
			}
		}
	}
}

func (p *postgresObjectGCSource) GetGCCommit(ctx context.Context, commitID string) (storage.ObjectGCCommitInfo, error) {
	var parentJSON []byte
	var rootTreeID string
	err := p.d.readDB().QueryRowContext(ctx, `
		select parent_ids, root_tree_id
		from commits
		where id = $1
	`, commitID).Scan(&parentJSON, &rootTreeID)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ObjectGCCommitInfo{}, storage.ErrNotFound
	}
	if err != nil {
		return storage.ObjectGCCommitInfo{}, err
	}
	var parentIDs []string
	if err := decodeJSON(parentJSON, &parentIDs); err != nil {
		return storage.ObjectGCCommitInfo{}, fmt.Errorf("decode parent_ids for commit %s: %w", commitID, err)
	}
	return storage.ObjectGCCommitInfo{
		CommitID:   commitID,
		ParentIDs:  parentIDs,
		RootTreeID: rootTreeID,
	}, nil
}

func (p *postgresObjectGCSource) GetGCCommits(ctx context.Context, commitIDs []string) (map[string]storage.ObjectGCCommitInfo, error) {
	unique := uniqueSortedStrings(commitIDs)
	out := make(map[string]storage.ObjectGCCommitInfo, len(unique))
	if len(unique) == 0 {
		return out, nil
	}
	err := sqldb.ChunkSlice(unique, objectGCCommitQueryChunkSize, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := p.d.readDB().QueryContext(ctx, `
			select id, parent_ids, root_tree_id
			from commits
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, rootTreeID string
			var parentJSON []byte
			if err := rows.Scan(&id, &parentJSON, &rootTreeID); err != nil {
				return err
			}
			var parentIDs []string
			if err := decodeJSON(parentJSON, &parentIDs); err != nil {
				return fmt.Errorf("decode parent_ids for commit %s: %w", id, err)
			}
			out[id] = storage.ObjectGCCommitInfo{
				CommitID:   id,
				ParentIDs:  parentIDs,
				RootTreeID: rootTreeID,
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (p *postgresObjectGCSource) ListGCTreeNode(ctx context.Context, rootTreeID, dirPath, dirTreeID string) ([]storage.ObjectGCTreeEntry, error) {
	if p.d.repository == nil || p.d.repository.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	targetTreeID := strings.TrimSpace(dirTreeID)
	targetPath := "/"
	if targetTreeID == "" {
		targetTreeID = strings.TrimSpace(rootTreeID)
		if strings.TrimSpace(dirPath) != "" {
			targetPath = dirPath
		}
	}
	entries, err := p.d.repository.ListDirectoryAtTree(ctx, targetTreeID, targetPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, storage.ErrNotFound) {
			return nil, storage.ErrNotFound
		}
		return nil, err
	}
	out := make([]storage.ObjectGCTreeEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, storage.ObjectGCTreeEntry{
			Path:        entry.Path,
			Kind:        entry.Kind,
			TreeID:      entry.TreeID,
			BlobID:      entry.BlobID,
			ContentHash: entry.ContentHash,
		})
	}
	return out, nil
}

func (p *postgresObjectGCSource) ListGCBlobCandidates(ctx context.Context) ([]storage.ObjectGCCandidate, error) {
	rows, err := p.d.readDB().QueryContext(ctx, `
		select id, content_hash, size, storage_location, created_at
		from blobs
		order by created_at, id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []storage.ObjectGCCandidate
	for rows.Next() {
		var c storage.ObjectGCCandidate
		if err := rows.Scan(&c.BlobID, &c.ContentHash, &c.Size, &c.StorageLocation, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.CreatedAt = c.CreatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

func (p *postgresObjectGCSource) ListGCBlobCandidatesPage(ctx context.Context, afterBlobID string, limit int) ([]storage.ObjectGCCandidate, error) {
	if limit <= 0 {
		limit = storage.DefaultObjectGCCandidatePageSize
	}
	rows, err := p.d.readDB().QueryContext(ctx, `
		select id, content_hash, size, storage_location, created_at
		from blobs
		where id > $1
		order by id asc
		limit $2
	`, afterBlobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]storage.ObjectGCCandidate, 0, min(limit, 1024))
	for rows.Next() {
		var c storage.ObjectGCCandidate
		if err := rows.Scan(&c.BlobID, &c.ContentHash, &c.Size, &c.StorageLocation, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.CreatedAt = c.CreatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

func (p *postgresObjectGCSource) DeleteGCBlobs(ctx context.Context, blobIDs []string) error {
	unique := uniqueSortedStrings(blobIDs)
	if len(unique) == 0 {
		return nil
	}
	return sqldb.ChunkSlice(unique, objectGCDeleteChunkSize, func(chunk []string) error {
		return execInTx(ctx, p.d.db, func(tx *sql.Tx) error {
			inSQL, args := inClauseStrings(1, chunk)
			contentHashes, err := querySlice(ctx, tx, scanString, `
				select content_hash
				from blobs
				where id in (`+inSQL+`)
			`, args...)
			if err != nil {
				return err
			}
			if len(contentHashes) > 0 {
				hashInSQL, hashArgs := inClauseStrings(1, contentHashes)
				if _, err := tx.ExecContext(ctx, `
					delete from blob_slices
					where content_hash in (`+hashInSQL+`)
				`, hashArgs...); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx, `
				delete from blobs
				where id in (`+inSQL+`)
			`, args...)
			return err
		})
	})
}

func (p *postgresObjectGCSource) ListGCPackedTreeCandidatesPage(ctx context.Context, afterObjectKey string, limit int) ([]storage.PackedTreeGCCandidate, error) {
	if p.d == nil || p.d.packedObjects == nil {
		return nil, nil
	}
	return p.d.packedObjects.ListTreeCandidatesPage(ctx, afterObjectKey, limit)
}

func (p *postgresObjectGCSource) DeleteGCPackedTreeKeys(ctx context.Context, objectKeys []string) error {
	if p.d == nil || p.d.packedObjects == nil {
		return nil
	}
	return p.d.packedObjects.DeleteKeys(ctx, objectKeys)
}

func (p *postgresObjectGCSource) FilterUnreferencedPackKeys(ctx context.Context, packKeys []string) ([]string, error) {
	if p.d == nil || p.d.packedObjects == nil {
		return nil, nil
	}
	return p.d.packedObjects.FilterUnreferencedPackKeys(ctx, packKeys)
}

func (p *postgresObjectGCSource) GCTreeObjectReader() storage.ObjectReader {
	if p.d == nil || p.d.changesets == nil || p.d.changesets.trees == nil {
		return nil
	}
	return p.d.changesets.trees.Objects()
}
