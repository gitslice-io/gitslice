package postgres

import (
	"context"
	"database/sql"
	"errors"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func isSharedAncestorPathBaseCheck(check string) bool {
	return check == "ancestor_not_file" || check == "ancestor_dir_exists"
}

type lockedPathHeads struct {
	heads     map[string]PathHead
	exclusive map[string]struct{}
}

func (s *ChangesetStore) validateAcceptedPathBasesTx(ctx context.Context, tx *sql.Tx, targetRef, currentCommitID string, bases []*corev1.PathBase) (lockedPathHeads, error) {
	targetRef = normalizeTargetRef(targetRef)
	exclusiveSet := make(map[string]struct{}, len(bases))
	for _, base := range bases {
		if !isSharedAncestorPathBaseCheck(base.Check) {
			exclusiveSet[base.Path] = struct{}{}
		}
	}
	sharedPaths := make([]string, 0, len(bases))
	exclusivePaths := make([]string, 0, len(bases))
	for _, base := range bases {
		if _, excl := exclusiveSet[base.Path]; excl {
			exclusivePaths = append(exclusivePaths, base.Path)
		} else {
			sharedPaths = append(sharedPaths, base.Path)
		}
	}
	sharedPaths = uniqueSortedStrings(sharedPaths)
	exclusivePaths = uniqueSortedStrings(exclusivePaths)

	// Lock shared ancestor checks with FOR SHARE / FOR KEY SHARE first (parent-before-child)
	// so concurrent submits to disjoint files under the same parent directory
	// do not serialize on the parent row, while still blocking any concurrent
	// delete/replace (which locks the parent FOR UPDATE).
	d := dialectForDB(s.db)
	heads, err := getPathHeadsSharedTx(ctx, tx, d, targetRef, sharedPaths)
	if err != nil {
		return lockedPathHeads{}, err
	}
	exclusiveHeads, err := getPathHeadsTx(ctx, tx, targetRef, exclusivePaths)
	if err != nil {
		return lockedPathHeads{}, err
	}
	lockedExclusive := make(map[string]struct{}, len(exclusivePaths))
	for p, head := range exclusiveHeads {
		heads[p] = head
		lockedExclusive[p] = struct{}{}
	}

	missingShared := make([]string, 0)
	for _, p := range sharedPaths {
		if _, ok := heads[p]; !ok {
			missingShared = append(missingShared, p)
		}
	}
	missingExclusive := make([]string, 0)
	for _, p := range exclusivePaths {
		if _, ok := heads[p]; !ok {
			missingExclusive = append(missingExclusive, p)
		}
	}
	if len(missingShared)+len(missingExclusive) > 0 {
		missingPaths := make([]string, 0, len(missingShared)+len(missingExclusive))
		missingPaths = append(missingPaths, missingShared...)
		missingPaths = append(missingPaths, missingExclusive...)
		missingPaths = uniqueSortedStrings(missingPaths)

		initialHeads, err := s.initialAcceptedPathHeadsTx(ctx, tx, targetRef, currentCommitID, missingPaths)
		if err != nil {
			return lockedPathHeads{}, err
		}
		if err := insertInitialPathHeadsTx(ctx, tx, d, targetRef, initialHeads); err != nil {
			return lockedPathHeads{}, err
		}
		initShared, err := getPathHeadsSharedTx(ctx, tx, d, targetRef, missingShared)
		if err != nil {
			return lockedPathHeads{}, err
		}
		for p, head := range initShared {
			heads[p] = head
		}
		initExclusive, err := getPathHeadsTx(ctx, tx, targetRef, missingExclusive)
		if err != nil {
			return lockedPathHeads{}, err
		}
		for p, head := range initExclusive {
			heads[p] = head
			lockedExclusive[p] = struct{}{}
		}
	}
	for _, base := range bases {
		head, ok := heads[base.Path]
		if !ok {
			return lockedPathHeads{}, ErrNotFound
		}
		if err := validateAcceptedPathBase(head, base); err != nil {
			return lockedPathHeads{}, err
		}
	}
	return lockedPathHeads{heads: heads, exclusive: lockedExclusive}, nil
}

func (s *ChangesetStore) initialAcceptedPathHeadsTx(ctx context.Context, tx *sql.Tx, targetRef, currentCommitID string, paths []string) ([]PathHead, error) {
	if targetRef == "" {
		targetRef = DefaultTargetRef
	}
	heads, handled, err := s.initialAcceptedPathHeadsFromCurrentEntitiesTx(ctx, tx, targetRef, currentCommitID, paths)
	if err != nil || handled {
		return heads, err
	}
	return s.initialAcceptedPathHeadsFromTreeTx(ctx, tx, currentCommitID, paths)
}

// initialAcceptedPathHeadsFromCurrentEntitiesTx reads the paths' heads from
// the flat index when it reflects currentCommitID; handled is false when it
// does not. The marker and the entries are read in one statement, so one
// snapshot (the transaction is read committed): read separately, entries of a
// commit published between the two reads could be taken as currentCommitID's.
func (s *ChangesetStore) initialAcceptedPathHeadsFromCurrentEntitiesTx(ctx context.Context, tx *sql.Tx, targetRef, currentCommitID string, paths []string) ([]PathHead, bool, error) {
	type currentHeadRow struct {
		path        string
		kind        string
		contentHash string
		mode        int64
		blobID      string
		size        int64
	}
	if len(paths) == 0 {
		return nil, true, nil
	}
	inSQL, inArgs := inClauseStrings(2, paths)
	args := append([]any{targetRef}, inArgs...)
	rows, err := tx.QueryContext(ctx, `
		select h.commit_id,
		       cpe.path,
		       coalesce(cpe.kind, ''),
		       coalesce(cpe.content_hash, ''),
		       coalesce(cpe.mode, 0),
		       coalesce(b.id, ''),
		       coalesce(b.size, 0)
		from ref_materialized_heads h
		left join current_path_entities cpe on cpe.target_ref = h.target_ref and cpe.path in (`+inSQL+`)
		left join blobs b on b.content_hash = cpe.content_hash
		where h.target_ref = $1
	`, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	marked := false
	found := make(map[string]struct{}, len(paths))
	fallbackPaths := make([]string, 0)
	heads := make([]PathHead, 0, len(paths))
	for rows.Next() {
		var row currentHeadRow
		var markerCommitID string
		var entryPath sql.NullString
		if err := rows.Scan(&markerCommitID, &entryPath, &row.kind, &row.contentHash, &row.mode, &row.blobID, &row.size); err != nil {
			return nil, false, err
		}
		if markerCommitID != currentCommitID {
			return nil, false, nil
		}
		marked = true
		if !entryPath.Valid {
			continue
		}
		row.path = entryPath.String
		found[row.path] = struct{}{}
		if row.kind != "file" || row.contentHash == "" || row.blobID == "" || row.mode <= 0 {
			fallbackPaths = append(fallbackPaths, row.path)
			continue
		}
		heads = append(heads, pathHeadFromFile(FileEntry{
			Path:        row.path,
			BlobID:      row.blobID,
			ContentHash: row.contentHash,
			Mode:        uint32(row.mode),
			Size:        row.size,
		}))
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if !marked {
		return nil, false, nil
	}
	for _, p := range paths {
		if _, ok := found[p]; ok {
			continue
		}
		heads = append(heads, PathHead{
			Path:             p,
			Exists:           false,
			EntryFingerprint: MissingEntryFingerprint(),
		})
	}
	if len(fallbackPaths) > 0 {
		fallbackHeads, err := s.initialAcceptedPathHeadsFromTreeTx(ctx, tx, currentCommitID, fallbackPaths)
		if err != nil {
			return nil, false, err
		}
		heads = append(heads, fallbackHeads...)
	}
	return heads, true, nil
}

func (s *ChangesetStore) initialAcceptedPathHeadsFromTreeTx(ctx context.Context, tx *sql.Tx, currentCommitID string, paths []string) ([]PathHead, error) {
	rootTreeID, err := rootTreeIDForCommitTx(ctx, tx, currentCommitID)
	if err != nil {
		return nil, err
	}
	initialHeads := make([]PathHead, 0, len(paths))
	for _, p := range paths {
		entry, err := s.repository.getEntryFromTree(ctx, rootTreeID, p)
		if errors.Is(err, ErrNotFound) {
			initialHeads = append(initialHeads, PathHead{
				Path:             p,
				Exists:           false,
				EntryFingerprint: MissingEntryFingerprint(),
			})
			continue
		}
		if err != nil {
			return nil, err
		}
		initialHeads = append(initialHeads, pathHeadFromTreeEntry(*entry))
	}
	return initialHeads, nil
}

func validateAcceptedPathBase(head PathHead, base *corev1.PathBase) error {
	return storage.ValidateAcceptedPathBase(head, base)
}

func getPathHeadsTx(ctx context.Context, tx *sql.Tx, targetRef string, paths []string) (map[string]PathHead, error) {
	return getPathHeadsLockedTx(ctx, tx, targetRef, paths, "for update")
}

// getPathHeadsSharedTx locks shared ancestor-directory rows with FOR KEY SHARE
// rather than FOR SHARE. Every operation that deletes, replaces, or rolls back
// a path's existence/kind acquires FOR UPDATE (which conflicts with FOR KEY
// SHARE), whereas PublishPending's directory entry_fingerprint refresh only
// updates non-key columns (FOR NO KEY UPDATE), which is compatible with FOR
// KEY SHARE and therefore never starves behind concurrent SubmitChangeset waves.
func getPathHeadsSharedTx(ctx context.Context, tx *sql.Tx, d sqldb.Dialect, targetRef string, paths []string) (map[string]PathHead, error) {
	return getPathHeadsLockedTx(ctx, tx, targetRef, paths, dialectOrDefault(d).RowLock(sqldb.RowLockKeyShare))
}

func getPathHeadsLockedTx(ctx context.Context, tx *sql.Tx, targetRef string, paths []string, lockClause string) (map[string]PathHead, error) {
	targetRef = normalizeTargetRef(targetRef)
	heads := make(map[string]PathHead, len(paths))
	if len(paths) == 0 {
		return heads, nil
	}
	err := sqldb.ChunkSlice(paths, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{targetRef}, inArgs...)
		rows, err := tx.QueryContext(ctx, `
			select path, "exists", entry_fingerprint, blob_id, content_hash, mode, size
			from path_heads
			where target_ref = $1 and path in (`+inSQL+`)
			order by path
			`+lockClause, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			head, err := scanPathHead(rows)
			if err != nil {
				return err
			}
			heads[head.Path] = head
		}
		return rows.Err()
	})
	return heads, err
}
