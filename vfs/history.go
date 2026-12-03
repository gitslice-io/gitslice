package vfs

import (
	"context"
	"errors"
	"strings"

	"gitslice.io/gitslice/core/paths"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/vfs/blame"
)

const defaultLogLimit = 50

// GetCommit loads a single commit by ID.
func (fs *FS) GetCommit(ctx context.Context, id string) (Commit, error) {
	return fs.meta.GetCommit(ctx, id)
}

// FileChanges returns the recorded path-level changes for commitID.
func (fs *FS) FileChanges(ctx context.Context, commitID string) ([]FileChange, error) {
	return fs.meta.FileChanges(ctx, commitID)
}

// Log walks commit history in reverse chronological order starting at
// q.StartCommitID (or q.Ref / DefaultRef), optionally filtered by q.Path,
// q.Prefixes, and move-following (q.FollowMoves).
func (fs *FS) Log(ctx context.Context, q LogQuery) (CommitPage, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = defaultLogLimit
	}
	var filterPath string
	if strings.TrimSpace(q.Path) != "" {
		p, err := canonicalPathOrRoot(q.Path)
		if err != nil {
			return CommitPage{}, err
		}
		if p != "/" {
			filterPath = p
		}
	}
	prefixes, err := normalizePrefixes(q.Prefixes)
	if err != nil {
		return CommitPage{}, err
	}

	curID := strings.TrimSpace(q.Cursor)
	if curID == "" {
		rev := strings.TrimSpace(q.StartCommitID)
		if rev == "" {
			rev = strings.TrimSpace(q.Ref)
		}
		if rev == "" {
			rev = DefaultRef
		}
		start, err := fs.ResolveRevision(ctx, rev)
		if err != nil {
			if errors.Is(err, ErrNotFound) && strings.TrimSpace(q.StartCommitID) == "" {
				return CommitPage{}, nil
			}
			return CommitPage{}, err
		}
		curID = start.ID
	}

	activePath := filterPath
	commits := make([]Commit, 0, limit)
	visited := make(map[string]bool)

	for curID != "" && !visited[curID] {
		visited[curID] = true
		c, err := fs.meta.GetCommit(ctx, curID)
		if err != nil {
			return CommitPage{}, err
		}
		nextParent := ""
		if len(c.ParentIDs) > 0 {
			nextParent = c.ParentIDs[0]
		}

		matched, nextPath, err := fs.commitMatchesLog(ctx, c, activePath, prefixes, q.FollowMoves)
		if err != nil {
			return CommitPage{}, err
		}
		if matched {
			if len(commits) == limit {
				return CommitPage{Commits: commits, NextCursor: curID}, nil
			}
			commits = append(commits, c)
		}
		activePath = nextPath
		curID = nextParent
	}

	return CommitPage{Commits: commits}, nil
}

func (fs *FS) commitMatchesLog(ctx context.Context, c Commit, activePath string, prefixes []string, followMoves bool) (bool, string, error) {
	if activePath == "" && len(prefixes) == 0 {
		return true, activePath, nil
	}
	changes, err := fs.meta.FileChanges(ctx, c.ID)
	if err != nil {
		return false, activePath, err
	}

	matchedPrefix := len(prefixes) == 0
	matchedPath := activePath == ""
	nextPath := activePath

	for _, ch := range changes {
		if len(prefixes) > 0 && (paths.InAnyPrefix(prefixes, ch.Path) || (ch.PreviousPath != "" && paths.InAnyPrefix(prefixes, ch.PreviousPath))) {
			matchedPrefix = true
		}
		if activePath != "" {
			if ch.Path == activePath || paths.Contains(activePath, ch.Path) {
				matchedPath = true
				if followMoves && ch.Path == activePath && ch.PreviousPath != "" {
					nextPath = ch.PreviousPath
				}
			}
		}
	}

	// Fallback to ChangedPaths if a MetaStore did not populate detailed FileChanges.
	if len(changes) == 0 && len(c.ChangedPaths) > 0 {
		for _, cp := range c.ChangedPaths {
			if len(prefixes) > 0 && paths.InAnyPrefix(prefixes, cp) {
				matchedPrefix = true
			}
			if activePath != "" && (cp == activePath || paths.Contains(activePath, cp)) {
				matchedPath = true
			}
		}
	}

	return matchedPrefix && matchedPath, nextPath, nil
}

// vfsBlameReader adapts *FS to blame.HistoryReader.
type vfsBlameReader struct {
	fs *FS
}

func (r *vfsBlameReader) ResolveFile(ctx context.Context, commitID, p string) (blame.FileVersion, error) {
	c, err := r.fs.meta.GetCommit(ctx, commitID)
	if err != nil {
		return blame.FileVersion{}, err
	}
	rootID := c.RootTreeID
	if rootID == "" {
		rootID = treestore.EmptyRootID()
	}
	entry, err := r.fs.trees.GetFile(ctx, rootID, p)
	if err != nil {
		if errors.Is(err, treestore.ErrNotFound) {
			return blame.FileVersion{}, blame.ErrNotFound
		}
		return blame.FileVersion{}, err
	}
	return blame.FileVersion{
		Path:        entry.Path,
		ContentHash: entry.ContentHash,
		Size:        entry.Size,
	}, nil
}

func (r *vfsBlameReader) WalkFileHistory(ctx context.Context, startCommitID, p string, limit int) ([]blame.HistoryStep, bool, error) {
	var steps []blame.HistoryStep
	curID := startCommitID
	curPath := p
	visited := make(map[string]bool)

	for curID != "" && !visited[curID] {
		visited[curID] = true
		c, err := r.fs.meta.GetCommit(ctx, curID)
		if err != nil {
			return nil, false, err
		}
		changes, err := r.fs.meta.FileChanges(ctx, c.ID)
		if err != nil {
			return nil, false, err
		}
		matched := false
		movedAway := false
		for _, ch := range changes {
			if ch.Path != curPath {
				if ch.Kind == ChangeMoved && ch.PreviousPath == curPath {
					movedAway = true
				}
				continue
			}
			matched = true
			if ch.Kind == ChangeDeleted {
				return steps, false, nil
			}
			if len(steps) >= limit {
				return steps, true, nil
			}
			rootID := c.RootTreeID
			if rootID == "" {
				rootID = treestore.EmptyRootID()
			}
			entry, err := r.fs.trees.GetFile(ctx, rootID, curPath)
			if err != nil {
				return nil, false, err
			}
			steps = append(steps, blame.HistoryStep{
				Commit: blame.CommitInfo{
					ID:        c.ID,
					Author:    c.Author,
					Message:   c.Message,
					CreatedAt: c.CreatedAt.Unix(),
				},
				Path:         curPath,
				PreviousPath: ch.PreviousPath,
				ContentHash:  entry.ContentHash,
				Size:         entry.Size,
			})
			if ch.Kind == ChangeAdded {
				return steps, false, nil
			}
			if ch.PreviousPath != "" {
				curPath = ch.PreviousPath
			}
			break
		}
		if !matched && movedAway {
			return steps, false, nil
		}
		if len(c.ParentIDs) == 0 {
			break
		}
		curID = c.ParentIDs[0]
	}

	return steps, false, nil
}

func (r *vfsBlameReader) GetCommits(ctx context.Context, ids []string) (map[string]blame.CommitInfo, error) {
	loaded, err := r.fs.meta.GetCommits(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]blame.CommitInfo, len(loaded))
	for id, c := range loaded {
		out[id] = blame.CommitInfo{
			ID:        c.ID,
			Author:    c.Author,
			Message:   c.Message,
			CreatedAt: c.CreatedAt.Unix(),
		}
	}
	return out, nil
}
