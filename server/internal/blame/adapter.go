package blame

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	vfsblame "gitslice.io/gitslice/vfs/blame"
)

type repoHistoryAdapter struct {
	engine   *Engine
	refName  string
	filters  CommitFilters
	headHash string

	mu      sync.Mutex
	commits map[string]*corev1.Commit
}

func (a *repoHistoryAdapter) recordCommit(c *corev1.Commit) {
	if c == nil || c.Id == "" {
		return
	}
	a.mu.Lock()
	a.commits[c.Id] = c
	a.mu.Unlock()
}

func (a *repoHistoryAdapter) copyCommitsInto(dst map[string]*corev1.Commit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, c := range a.commits {
		dst[id] = c
	}
}

func (a *repoHistoryAdapter) ResolveFile(ctx context.Context, commitID, p string) (vfsblame.FileVersion, error) {
	entry, err := a.engine.Repository.GetFile(ctx, commitID, p)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return vfsblame.FileVersion{}, vfsblame.ErrNotFound
		}
		return vfsblame.FileVersion{}, err
	}
	return vfsblame.FileVersion{
		Path:        entry.Path,
		ContentHash: entry.ContentHash,
		Size:        entry.Size,
	}, nil
}

func (a *repoHistoryAdapter) GetCommits(ctx context.Context, commitIDs []string) (map[string]vfsblame.CommitInfo, error) {
	loaded, err := a.engine.Repository.GetCommits(ctx, commitIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]vfsblame.CommitInfo, len(loaded))
	for id, c := range loaded {
		if c != nil {
			a.recordCommit(c)
			out[id] = toVFSCommit(c)
		}
	}
	return out, nil
}

func (a *repoHistoryAdapter) WalkFileHistory(ctx context.Context, startCommitID, p string, limit int) ([]vfsblame.HistoryStep, bool, error) {
	page, err := a.NextHistoryPage(ctx, startCommitID, p, "", limit)
	if err != nil {
		return nil, false, err
	}
	return page.Steps, page.More || page.NextCursor != "", nil
}

func (a *repoHistoryAdapter) NextHistoryPage(ctx context.Context, commitID, curPath, cursor string, pageSize int) (vfsblame.HistoryPage, error) {
	if pageSize <= 0 {
		pageSize = PageSize
	}
	page, err := a.engine.ListCommitPage(ctx, a.refName, a.filters, pageSize, cursor)
	if err != nil {
		return vfsblame.HistoryPage{}, err
	}
	listed := make([]*corev1.Commit, 0, len(page.Commits))
	for _, c := range page.Commits {
		if c != nil {
			a.recordCommit(c)
			listed = append(listed, c)
		}
	}

	var (
		unlisted []*corev1.Commit
		more     bool
	)
	if cursor == "" {
		unlisted, more, err = a.unlistedPrefixCommits(ctx, commitID, curPath, listed)
		if err != nil {
			return vfsblame.HistoryPage{}, err
		}
	}

	allCommits := listed
	if len(unlisted) > 0 {
		allCommits = make([]*corev1.Commit, 0, len(unlisted)+len(listed))
		allCommits = append(allCommits, unlisted...)
		allCommits = append(allCommits, listed...)
	}
	expectedHash := ""
	if cursor == "" {
		expectedHash = a.headHash
	}
	steps, err := a.planPageSteps(ctx, allCommits, curPath, expectedHash)
	if err != nil {
		return vfsblame.HistoryPage{}, err
	}
	return vfsblame.HistoryPage{
		Steps:      steps,
		NextCursor: page.NextPageToken,
		More:       more,
	}, nil
}

// unlistedPrefixCommits walks the first-parent chain from headCommitID when
// history indexing has not yet caught up with the head's version of curPath.
func (a *repoHistoryAdapter) unlistedPrefixCommits(ctx context.Context, headCommitID, curPath string, listed []*corev1.Commit) ([]*corev1.Commit, bool, error) {
	if headCommitID == "" {
		return nil, false, nil
	}
	var stopCommitID, stopHash string
	if len(listed) > 0 {
		stopCommitID = listed[0].Id
		if stopCommitID == headCommitID {
			return nil, false, nil
		}
		newestFV, err := a.ResolveFile(ctx, stopCommitID, curPath)
		if err != nil && !errors.Is(err, vfsblame.ErrNotFound) {
			return nil, false, err
		}
		if err == nil {
			stopHash = newestFV.ContentHash
			headHash := a.headHash
			if headHash == "" {
				if headFV, hErr := a.ResolveFile(ctx, headCommitID, curPath); hErr == nil {
					headHash = headFV.ContentHash
				}
			}
			if headHash != "" && headHash == stopHash {
				return nil, false, nil
			}
		}
	}

	var out []*corev1.Commit
	curID := headCommitID
	visited := map[string]struct{}{}
	for curID != "" && curID != stopCommitID {
		if _, dup := visited[curID]; dup {
			break
		}
		visited[curID] = struct{}{}
		if len(out) >= unlistedCommitLimit {
			return out, true, nil
		}
		c, err := a.engine.Repository.GetCommit(ctx, curID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				break
			}
			return nil, false, err
		}
		a.recordCommit(c)
		fv, fErr := a.ResolveFile(ctx, curID, curPath)
		if errors.Is(fErr, vfsblame.ErrNotFound) {
			break
		}
		if fErr != nil {
			return nil, false, fErr
		}
		if stopHash != "" && fv.ContentHash == stopHash {
			break
		}
		out = append(out, c)
		if len(c.ParentIds) == 0 {
			break
		}
		curID = c.ParentIds[0]
	}
	return out, false, nil
}

func (a *repoHistoryAdapter) planPageSteps(ctx context.Context, commits []*corev1.Commit, curPath, expectedHash string) ([]vfsblame.HistoryStep, error) {
	if len(commits) == 0 {
		return nil, nil
	}
	if !FromIndex() {
		steps := make([]vfsblame.HistoryStep, len(commits))
		for i, c := range commits {
			steps[i] = vfsblame.HistoryStep{
				Commit:            toVFSCommit(c),
				Path:              curPath,
				NeedsParentLookup: true,
			}
		}
		return steps, nil
	}

	commitIDs := make([]string, len(commits))
	for i, c := range commits {
		commitIDs[i] = c.Id
	}
	changes, err := a.fileChanges(ctx, commitIDs)
	if err != nil {
		return nil, err
	}
	byCommit := make(map[string][]storage.FileChange, len(commits))
	for _, ch := range changes {
		byCommit[ch.CommitID] = append(byCommit[ch.CommitID], ch)
	}

	steps := make([]vfsblame.HistoryStep, len(commits))
	trackPath := curPath
	for i, c := range commits {
		info := toVFSCommit(c)
		matched := matchChangesAtPath(byCommit[c.Id], trackPath)
		if len(matched) != 1 || matched[0].ContentHash == "" || (expectedHash != "" && matched[0].ContentHash != expectedHash) {
			steps[i] = vfsblame.HistoryStep{
				Commit:            info,
				Path:              trackPath,
				NeedsParentLookup: true,
			}
			expectedHash = ""
			continue
		}
		ch := matched[0]
		switch {
		case ch.ChangeKind == "added" && ch.OldPath == "":
			steps[i] = vfsblame.HistoryStep{
				Commit:      info,
				Path:        trackPath,
				ContentHash: ch.ContentHash,
				Created:     true,
			}
			expectedHash = ""
		case (ch.ChangeKind == "modified" && ch.OldPath == "") || (ch.ChangeKind == "moved" && ch.OldPath != ""):
			prevPath := trackPath
			var prevPathField string
			if ch.ChangeKind == "moved" {
				prevPath = ch.OldPath
				prevPathField = ch.OldPath
			}
			parentHash, ok := findPreviousIndexedHash(commits[i+1:], byCommit, prevPath)
			if ok {
				steps[i] = vfsblame.HistoryStep{
					Commit:       info,
					Path:         trackPath,
					PreviousPath: prevPathField,
					ContentHash:  ch.ContentHash,
					ParentHash:   parentHash,
				}
				expectedHash = parentHash
			} else {
				steps[i] = vfsblame.HistoryStep{
					Commit:            info,
					Path:              trackPath,
					PreviousPath:      prevPathField,
					ContentHash:       ch.ContentHash,
					NeedsParentLookup: true,
				}
				expectedHash = ""
			}
			trackPath = prevPath
		default:
			steps[i] = vfsblame.HistoryStep{
				Commit:            info,
				Path:              trackPath,
				NeedsParentLookup: true,
			}
			expectedHash = ""
		}
	}
	return steps, nil
}

func matchChangesAtPath(changes []storage.FileChange, p string) []storage.FileChange {
	var out []storage.FileChange
	for _, ch := range changes {
		if ch.Path == p {
			out = append(out, ch)
		}
	}
	return out
}

func findPreviousIndexedHash(older []*corev1.Commit, byCommit map[string][]storage.FileChange, targetPath string) (string, bool) {
	for _, c := range older {
		rows := byCommit[c.Id]
		if len(rows) == 0 {
			// Unindexed commit in between; cannot be certain without a tree lookup.
			return "", false
		}
		var atPath []storage.FileChange
		touchedOtherWay := false
		for _, ch := range rows {
			if ch.Path == targetPath {
				atPath = append(atPath, ch)
			} else if ch.OldPath == targetPath {
				touchedOtherWay = true
			}
		}
		if len(atPath) == 0 && !touchedOtherWay {
			continue
		}
		if len(atPath) != 1 || touchedOtherWay {
			return "", false
		}
		ch := atPath[0]
		if ch.ContentHash == "" {
			return "", false
		}
		switch ch.ChangeKind {
		case "added":
			if ch.OldPath != "" {
				return "", false
			}
			return ch.ContentHash, true
		case "modified":
			if ch.OldPath != "" {
				return "", false
			}
			return ch.ContentHash, true
		case "moved":
			if ch.OldPath == "" {
				return "", false
			}
			return ch.ContentHash, true
		default:
			return "", false
		}
	}
	return "", false
}

func (a *repoHistoryAdapter) fileChanges(ctx context.Context, commitIDs []string) ([]storage.FileChange, error) {
	if len(a.filters.EntityRefs) > 0 && !a.filters.IncludePrefixesWithEntities {
		if reader, ok := a.engine.Repository.(storage.EntityFileChangeReader); ok {
			return reader.FileChangesForEntities(ctx, a.refName, commitIDs, a.filters.EntityRefs)
		}
	}
	return a.engine.Repository.FileChanges(ctx, a.refName, commitIDs)
}

type blameStoreAdapter struct {
	store    storage.BlameStore
	paths    []string
	asyncPut bool
}

func (b blameStoreAdapter) GetBlameSnapshot(ctx context.Context, commitID, p string) (*vfsblame.Snapshot, error) {
	if pathStore, ok := b.store.(storage.PathBlameStore); ok {
		snap, err := pathStore.BlameSnapshot(ctx, commitID, p)
		if err != nil || snap == nil {
			return nil, err
		}
		return toVFSSnapshot(snap), nil
	}
	raw, err := b.store.BlameSnapshots(ctx, []string{commitID})
	if err != nil {
		return nil, err
	}
	if byPath := raw[commitID]; byPath != nil {
		return toVFSSnapshot(byPath[p]), nil
	}
	return nil, nil
}

func (b blameStoreAdapter) GetBlameSnapshots(ctx context.Context, commitIDs []string, p string) (map[string]map[string]*vfsblame.Snapshot, error) {
	var (
		raw map[string]map[string]*storage.BlameSnapshot
		err error
	)
	paths := b.paths
	if len(paths) == 0 && p != "" {
		paths = []string{p}
	}
	if len(paths) > 0 {
		if pathStore, ok := b.store.(storage.PathBlameStore); ok {
			raw, err = pathStore.BlameSnapshotsForPaths(ctx, commitIDs, paths)
		} else {
			raw, err = b.store.BlameSnapshots(ctx, commitIDs)
		}
	} else {
		raw, err = b.store.BlameSnapshots(ctx, commitIDs)
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]map[string]*vfsblame.Snapshot, len(raw))
	for cid, byPath := range raw {
		inner := make(map[string]*vfsblame.Snapshot, len(byPath))
		for sp, snap := range byPath {
			if snap != nil {
				inner[sp] = toVFSSnapshot(snap)
			}
		}
		out[cid] = inner
	}
	return out, nil
}

func (b blameStoreAdapter) PutBlameSnapshot(ctx context.Context, snapshot vfsblame.Snapshot) error {
	record := storage.BlameSnapshot{
		CommitID:    snapshot.CommitID,
		Path:        snapshot.Path,
		ContentHash: snapshot.ContentHash,
		Truncated:   snapshot.Truncated,
		Owners:      vfsblame.ExpandRanges(snapshot.Ranges, snapshot.LineCount),
	}
	if !b.asyncPut {
		return b.store.PutBlameSnapshot(ctx, record)
	}
	select {
	case asyncSnapshotPutSem <- struct{}{}:
		go func() {
			defer func() { <-asyncSnapshotPutSem }()
			bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := b.store.PutBlameSnapshot(bgCtx, record); err != nil {
				slog.Warn("async blame snapshot store failed", "commit_id", record.CommitID, "path", record.Path, "error", err)
			}
		}()
	default:
		// Background write queue saturated; skip storing this derived cache entry.
	}
	return nil
}

func toVFSCommit(c *corev1.Commit) vfsblame.CommitInfo {
	if c == nil {
		return vfsblame.CommitInfo{}
	}
	return vfsblame.CommitInfo{
		ID:           c.Id,
		Author:       c.Author,
		Message:      c.Message,
		ParentIDs:    c.ParentIds,
		ChangedPaths: c.ChangedPaths,
	}
}

func toVFSSnapshot(s *storage.BlameSnapshot) *vfsblame.Snapshot {
	if s == nil {
		return nil
	}
	return &vfsblame.Snapshot{
		CommitID:    s.CommitID,
		Path:        s.Path,
		ContentHash: s.ContentHash,
		LineCount:   len(s.Owners),
		Truncated:   s.Truncated,
		Ranges:      vfsblame.CompressRanges(s.Owners),
	}
}

var (
	_ vfsblame.HistorySource       = (*repoHistoryAdapter)(nil)
	_ vfsblame.PagedHistorySource  = (*repoHistoryAdapter)(nil)
	_ vfsblame.SnapshotStore       = blameStoreAdapter{}
	_ vfsblame.BatchSnapshotReader = blameStoreAdapter{}
)
