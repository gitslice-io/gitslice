package vfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/core/treestore"
)

// errRefHeadMoved signals a retryable CAS miss inside TxStore.WithTx.
var errRefHeadMoved = errors.New("vfs: ref head moved concurrently")

type preparedEdit struct {
	path        string
	moveFrom    string
	blobID      string
	contentHash string
	size        int64
	mode        uint32
	delete      bool
	mkdir       bool
	rawContent  []byte
	hasRaw      bool
}

// Commit applies req.Edits onto req.Ref and advances the ref atomically.
//
// If req.Ref advanced concurrently since req.BaseCommitID:
//   - Disjoint edits (touching paths untouched by concurrent commits) are
//     automatically rebased onto the new head and retried.
//   - Overlapping edits to the same file are 3-way merged with diffutil.Merge3
//     when req.AutoMerge is true; clean merges land automatically and true line
//     conflicts return a *ConflictError wrapping ErrConflict.
func (fs *FS) Commit(ctx context.Context, req CommitRequest) (CommitResult, error) {
	refName := strings.TrimSpace(req.Ref)
	if refName == "" {
		refName = DefaultRef
	}
	if len(req.Edits) == 0 {
		return CommitResult{}, ErrEmptyCommit
	}
	prefixes, err := normalizePrefixes(req.AllowedPrefixes)
	if err != nil {
		return CommitResult{}, err
	}

	prepared, err := fs.prepareEdits(ctx, req.Edits, prefixes)
	if err != nil {
		return CommitResult{}, err
	}
	if err := fs.trees.EnsureEmptyRoot(ctx); err != nil {
		return CommitResult{}, err
	}

	var baseRootTreeID string
	baseCommitID := strings.TrimSpace(req.BaseCommitID)
	if baseCommitID != "" {
		baseCommit, err := fs.meta.GetCommit(ctx, baseCommitID)
		if err != nil {
			return CommitResult{}, err
		}
		baseRootTreeID = baseCommit.RootTreeID
		if baseRootTreeID == "" {
			baseRootTreeID = treestore.EmptyRootID()
		}
	}

	rebased := false
	for attempt := 0; attempt < fs.maxRetries; attempt++ {
		headRef, err := fs.meta.GetRef(ctx, refName)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return CommitResult{}, err
		}
		headCommitID := headRef.CommitID
		headRootTreeID := treestore.EmptyRootID()
		if headCommitID != "" {
			headCommit, err := fs.meta.GetCommit(ctx, headCommitID)
			if err != nil {
				return CommitResult{}, err
			}
			if headCommit.RootTreeID != "" {
				headRootTreeID = headCommit.RootTreeID
			}
		}

		// When the caller omitted BaseCommitID, treat the first observed head as base.
		if baseCommitID == "" {
			baseCommitID = headCommitID
			baseRootTreeID = headRootTreeID
		}

		mergeOpts := fs.mergeOpts
		if req.MergeOptions != nil {
			mergeOpts = *req.MergeOptions
		}
		// Resolve effective edits against headRootTreeID (rebasing / 3-way merging
		// whenever headCommitID != baseCommitID).
		treeEdits, fileChanges, mergedPaths, err := fs.reconcileEdits(
			ctx,
			refName,
			baseCommitID,
			baseRootTreeID,
			headCommitID,
			headRootTreeID,
			prepared,
			req.AutoMerge,
			mergeOpts,
		)
		if err != nil {
			return CommitResult{}, err
		}
		if headCommitID != baseCommitID {
			rebased = true
		}

		newRootTreeID, err := fs.trees.ApplyEdits(ctx, headRootTreeID, treeEdits)
		if err != nil {
			if strings.Contains(err.Error(), "is not a directory") {
				return CommitResult{}, fmt.Errorf("%w: %v", ErrNotDirectory, err)
			}
			return CommitResult{}, err
		}
		if newRootTreeID == headRootTreeID && headCommitID != "" {
			return CommitResult{}, ErrEmptyCommit
		}

		now := fs.now().UTC()
		var parentIDs []string
		if headCommitID != "" {
			parentIDs = []string{headCommitID}
		}
		changedPaths := make([]string, 0, len(fileChanges))
		seenPaths := make(map[string]bool, len(fileChanges))
		for _, fc := range fileChanges {
			if !seenPaths[fc.Path] {
				seenPaths[fc.Path] = true
				changedPaths = append(changedPaths, fc.Path)
			}
			if fc.PreviousPath != "" && !seenPaths[fc.PreviousPath] {
				seenPaths[fc.PreviousPath] = true
				changedPaths = append(changedPaths, fc.PreviousPath)
			}
		}
		sort.Strings(changedPaths)

		commitID := objectid.CommitID(objectid.CommitObject{
			ParentIDs:    parentIDs,
			RootTreeID:   newRootTreeID,
			Author:       req.Author,
			Message:      req.Message,
			CreatedAt:    now,
			ChangedPaths: changedPaths,
		})

		commit := Commit{
			ID:           commitID,
			ParentIDs:    parentIDs,
			RootTreeID:   newRootTreeID,
			Author:       req.Author,
			Message:      req.Message,
			CreatedAt:    now,
			ChangedPaths: changedPaths,
		}
		nextRef := Ref{
			Name:      refName,
			CommitID:  commit.ID,
			Version:   headRef.Version + 1,
			UpdatedAt: now,
			UpdatedBy: req.Author,
		}

		if txStore, ok := fs.meta.(TxStore); ok {
			err = txStore.WithTx(ctx, func(txCtx context.Context, tx MetaTx) error {
				lockedRef, refErr := tx.GetRef(txCtx, refName)
				if refErr != nil && !errors.Is(refErr, ErrNotFound) {
					return refErr
				}
				if lockedRef.CommitID != headCommitID {
					return errRefHeadMoved
				}
				if req.BeforeCommitTx != nil {
					if hookErr := req.BeforeCommitTx(txCtx, tx, headCommitID, newRootTreeID, fileChanges); hookErr != nil {
						return hookErr
					}
				}
				if putErr := tx.PutCommit(txCtx, commit, fileChanges); putErr != nil {
					return putErr
				}
				if casErr := tx.CompareAndSwapRef(txCtx, refName, headCommitID, nextRef); casErr != nil {
					if errors.Is(casErr, ErrConflict) {
						return errRefHeadMoved
					}
					return casErr
				}
				if req.OnCommitTx != nil {
					return req.OnCommitTx(txCtx, tx, commit, fileChanges)
				}
				return nil
			})
			if err == nil {
				sort.Strings(mergedPaths)
				return CommitResult{
					Commit:      commit,
					Rebased:     rebased,
					AutoMerged:  len(mergedPaths) > 0,
					MergedPaths: mergedPaths,
				}, nil
			}
			if !errors.Is(err, errRefHeadMoved) {
				return CommitResult{}, err
			}
			rebased = true
			continue
		}

		if err := fs.meta.PutCommit(ctx, commit, fileChanges); err != nil {
			return CommitResult{}, err
		}
		err = fs.meta.CompareAndSwapRef(ctx, refName, headCommitID, nextRef)
		if err == nil {
			sort.Strings(mergedPaths)
			return CommitResult{
				Commit:      commit,
				Rebased:     rebased,
				AutoMerged:  len(mergedPaths) > 0,
				MergedPaths: mergedPaths,
			}, nil
		}
		if !errors.Is(err, ErrConflict) {
			return CommitResult{}, err
		}
		rebased = true
	}

	return CommitResult{}, fmt.Errorf("%w: exceeded %d concurrent landing retries on %s", ErrConflict, fs.maxRetries, refName)
}

func (fs *FS) prepareEdits(ctx context.Context, edits []Edit, prefixes []string) ([]preparedEdit, error) {
	seen := make(map[string]int, len(edits))
	out := make([]preparedEdit, 0, len(edits))
	for _, e := range edits {
		p, err := canonicalPath(e.Path)
		if err != nil {
			return nil, err
		}
		if len(prefixes) > 0 && !paths.InAnyPrefix(prefixes, p) {
			return nil, fmt.Errorf("%w: %s", ErrScopeViolation, p)
		}
		var moveFrom string
		if strings.TrimSpace(e.MoveFrom) != "" {
			moveFrom, err = canonicalPath(e.MoveFrom)
			if err != nil {
				return nil, err
			}
			if len(prefixes) > 0 && !paths.InAnyPrefix(prefixes, moveFrom) {
				return nil, fmt.Errorf("%w: %s", ErrScopeViolation, moveFrom)
			}
		}
		pe := preparedEdit{
			path:     p,
			moveFrom: moveFrom,
			blobID:   e.BlobID,
			mode:     e.Mode,
			delete:   e.Delete,
			mkdir:    e.Mkdir,
		}
		if !e.Delete && !e.Mkdir {
			if e.Content != nil || (e.ContentHash == "" && moveFrom == "") {
				hash := objectid.RawContentHash(e.Content)
				if err := fs.objects.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(e.Content)); err != nil {
					return nil, err
				}
				pe.contentHash = hash
				if pe.blobID == "" {
					pe.blobID = hash
				}
				pe.size = int64(len(e.Content))
				pe.rawContent = e.Content
				pe.hasRaw = true
			} else if e.ContentHash != "" {
				pe.contentHash = e.ContentHash
				if pe.blobID == "" {
					pe.blobID = e.ContentHash
				}
				pe.size = e.Size
			}
		}
		if idx, exists := seen[p]; exists {
			out[idx] = pe
		} else {
			seen[p] = len(out)
			out = append(out, pe)
		}
	}
	return out, nil
}

func (fs *FS) reconcileEdits(
	ctx context.Context,
	refName, baseCommitID, baseRootTreeID, headCommitID, headRootTreeID string,
	edits []preparedEdit,
	autoMerge bool,
	mergeOpts MergeOptions,
) ([]treestore.FileEdit, []FileChange, []string, error) {
	concurrentChanged := map[string]bool{}
	if headCommitID != baseCommitID && baseRootTreeID != headRootTreeID {
		changed, removed, ok, err := fs.trees.DiffTree(ctx, baseRootTreeID, headRootTreeID, "/")
		if err != nil {
			return nil, nil, nil, err
		}
		if ok {
			for _, e := range changed {
				if e.Kind != "directory" {
					concurrentChanged[e.Path] = true
				}
			}
			for _, r := range removed {
				concurrentChanged[r] = true
				if files, err := fs.trees.ListFiles(ctx, baseRootTreeID, r); err == nil {
					for _, f := range files {
						concurrentChanged[f.Path] = true
					}
				}
			}
		}
	}

	var (
		treeEdits   []treestore.FileEdit
		fileChanges []FileChange
		mergedPaths []string
		conflicts   []Conflict
	)

	for _, e := range edits {
		// Directory creation (mkdir).
		if e.mkdir && !e.delete {
			existing, getErr := fs.trees.GetEntry(ctx, headRootTreeID, e.path)
			if getErr == nil {
				if existing.Kind != "directory" {
					return nil, nil, nil, fmt.Errorf("%w: %s is not a directory", ErrNotDirectory, e.path)
				}
				continue
			}
			if !errors.Is(getErr, treestore.ErrNotFound) {
				return nil, nil, nil, getErr
			}
			treeEdits = append(treeEdits, treestore.FileEdit{Op: "mkdir", Path: e.path})
			fileChanges = append(fileChanges, FileChange{
				Path: e.path,
				Kind: ChangeMkdir,
			})
			continue
		}

		// Handle file moves (rename from e.moveFrom -> e.path).
		if e.moveFrom != "" && !e.delete {
			if concurrentChanged[e.moveFrom] || concurrentChanged[e.path] {
				conflicts = append(conflicts, Conflict{
					Path:   e.path,
					Reason: fmt.Sprintf("concurrent modification during move from %s", e.moveFrom),
				})
				continue
			}
			srcEntry, err := fs.trees.GetFile(ctx, headRootTreeID, e.moveFrom)
			if err != nil {
				if errors.Is(err, treestore.ErrNotFound) {
					return nil, nil, nil, fmt.Errorf("%w: move source %s", ErrNotFound, e.moveFrom)
				}
				return nil, nil, nil, err
			}
			hash := e.contentHash
			size := e.size
			if hash == "" {
				hash = srcEntry.ContentHash
				size = srcEntry.Size
			}
			mode := e.mode
			if mode == 0 {
				mode = srcEntry.Mode
			}
			if mode == 0 {
				mode = DefaultFileMode
			}
			treeEdits = append(treeEdits,
				treestore.FileEdit{Op: "delete", Path: e.moveFrom},
				treestore.FileEdit{
					Op:   "upsert",
					Path: e.path,
					File: &treestore.FileEntry{
						Path:        e.path,
						BlobID:      hash,
						ContentHash: hash,
						Mode:        mode,
						Size:        size,
					},
				},
			)
			fileChanges = append(fileChanges, FileChange{
				Path:           e.path,
				PreviousPath:   e.moveFrom,
				Kind:           ChangeMoved,
				OldContentHash: srcEntry.ContentHash,
				NewContentHash: hash,
				OldMode:        srcEntry.Mode,
				NewMode:        mode,
			})
			continue
		}

		// Delete edit.
		if e.delete {
			if concurrentChanged[e.path] {
				conflicts = append(conflicts, Conflict{
					Path:   e.path,
					Reason: "file was modified concurrently while being deleted",
				})
				continue
			}
			prev, err := fs.trees.GetEntry(ctx, headRootTreeID, e.path)
			if err != nil {
				if errors.Is(err, treestore.ErrNotFound) {
					continue
				}
				return nil, nil, nil, err
			}
			treeEdits = append(treeEdits, treestore.FileEdit{Op: "delete", Path: e.path})
			fileChanges = append(fileChanges, FileChange{
				Path:           e.path,
				Kind:           ChangeDeleted,
				OldContentHash: prev.ContentHash,
				OldMode:        prev.Mode,
			})
			continue
		}

		// Add / Modify edit.
		headPrev, headErr := fs.trees.GetFile(ctx, headRootTreeID, e.path)
		if headErr != nil && !errors.Is(headErr, treestore.ErrNotFound) {
			return nil, nil, nil, headErr
		}
		headExists := headErr == nil

		finalHash := e.contentHash
		finalSize := e.size
		finalMode := e.mode
		if finalMode == 0 {
			if headExists && headPrev.Mode != 0 {
				finalMode = headPrev.Mode
			} else {
				finalMode = DefaultFileMode
			}
		}

		if concurrentChanged[e.path] {
			if headExists && headPrev.ContentHash == finalHash && headPrev.Mode == finalMode {
				// Identical content and mode already landed concurrently.
				continue
			}
			if !autoMerge {
				conflicts = append(conflicts, Conflict{
					Path:   e.path,
					Reason: "modified concurrently and auto-merge is disabled",
				})
				continue
			}
			if !headExists {
				conflicts = append(conflicts, Conflict{
					Path:   e.path,
					Reason: "file was deleted concurrently",
				})
				continue
			}
			var baseBytes []byte
			if basePrev, err := fs.trees.GetFile(ctx, baseRootTreeID, e.path); err == nil {
				baseBytes, err = fs.readBlob(ctx, basePrev.ContentHash)
				if err != nil {
					return nil, nil, nil, err
				}
			}
			theirsBytes, err := fs.readBlob(ctx, headPrev.ContentHash)
			if err != nil {
				return nil, nil, nil, err
			}
			oursBytes := e.rawContent
			if !e.hasRaw {
				oursBytes, err = fs.readBlob(ctx, finalHash)
				if err != nil {
					return nil, nil, nil, err
				}
			}
			outcome, err := MergeFile(ctx, FileMergeInput{
				Path:   e.path,
				Base:   baseBytes,
				Ours:   oursBytes,
				Theirs: theirsBytes,
			}, mergeOpts)
			if err != nil {
				return nil, nil, nil, err
			}
			if !outcome.Clean {
				conflicts = append(conflicts, Conflict{
					Path:   e.path,
					Class:  outcome.ConflictClass,
					Reason: outcome.ConflictReason,
					Base:   baseBytes,
					Ours:   oursBytes,
					Theirs: theirsBytes,
					Merged: outcome.Merged,
					Hunks:  outcome.Hunks,
				})
				continue
			}
			if !outcome.KeepOurs {
				mergedHash := objectid.RawContentHash(outcome.Merged)
				if err := fs.objects.Put(ctx, objectstore.BlobKey(mergedHash), bytes.NewReader(outcome.Merged)); err != nil {
					return nil, nil, nil, err
				}
				finalHash = mergedHash
				finalSize = int64(len(outcome.Merged))
			}
			mergedPaths = append(mergedPaths, e.path)
		}

		kind := ChangeAdded
		var oldHash string
		var oldMode uint32
		if headExists {
			if headPrev.ContentHash == finalHash && headPrev.Mode == finalMode {
				continue
			}
			kind = ChangeModified
			oldHash = headPrev.ContentHash
			oldMode = headPrev.Mode
		}

		blobID := e.blobID
		if blobID == "" || finalHash != e.contentHash {
			blobID = finalHash
		}
		treeEdits = append(treeEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: e.path,
			File: &treestore.FileEntry{
				Path:        e.path,
				BlobID:      blobID,
				ContentHash: finalHash,
				Mode:        finalMode,
				Size:        finalSize,
			},
		})
		fileChanges = append(fileChanges, FileChange{
			Path:           e.path,
			Kind:           kind,
			OldContentHash: oldHash,
			NewContentHash: finalHash,
			OldMode:        oldMode,
			NewMode:        finalMode,
		})
	}

	if len(conflicts) > 0 {
		return nil, nil, nil, &ConflictError{
			Ref:          refName,
			BaseCommitID: baseCommitID,
			HeadCommitID: headCommitID,
			Conflicts:    conflicts,
		}
	}

	return treeEdits, fileChanges, mergedPaths, nil
}

func normalizePrefixes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm, err := canonicalPath(p)
		if err != nil {
			return nil, err
		}
		out = append(out, norm)
	}
	return out, nil
}
