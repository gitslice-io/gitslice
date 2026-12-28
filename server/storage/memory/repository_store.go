package memory

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func (s *RepositoryStore) GetRef(ctx context.Context, name string) (*corev1.Ref, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if name == "" {
		name = storage.DefaultTargetRef
	}
	ref := s.b.refs[name]
	if ref == nil {
		return nil, storage.ErrNotFound
	}
	return cloneRef(ref), nil
}

func (s *RepositoryStore) ListRefs(ctx context.Context) ([]*corev1.Ref, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	names := make([]string, 0, len(s.b.refs))
	for name := range s.b.refs {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]*corev1.Ref, 0, len(names))
	for _, name := range names {
		if ref := s.b.refs[name]; ref != nil {
			out = append(out, cloneRef(ref))
		}
	}
	return out, nil
}

func (s *RepositoryStore) ListUnprocessedOutboxRefs(ctx context.Context, limit int) ([]string, error) {
	return nil, nil
}

func (s *RepositoryStore) EnsureAccountRef(ctx context.Context, account string) (targetRef string, headCommitID string, err error) {
	slug, err := storage.NormalizeSlug(account, "account")
	if err != nil {
		return "", "", err
	}
	targetRef = storage.AccountMainRef(slug)

	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if !s.b.orgAccounts[slug] && !s.b.accountSlugTakenLocked(slug) {
		return "", "", storage.ErrNotFound
	}
	if existing := s.b.refs[targetRef]; existing != nil && existing.CommitId != "" {
		s.b.accountDefaultRefs[slug] = targetRef
		return targetRef, existing.CommitId, nil
	}

	accountRoot := "/" + slug
	accountPrefix := accountRoot + "/"
	forkFiles := map[string]storage.FileEntry{}
	forkDirs := map[string]struct{}{}
	hasAccountDir := false
	if globalRef := s.b.refs[storage.DefaultTargetRef]; globalRef != nil {
		for p, f := range s.b.commitFiles[globalRef.CommitId] {
			if p == accountRoot || strings.HasPrefix(p, accountPrefix) {
				forkFiles[p] = f
				hasAccountDir = true
			}
		}
		for d := range s.b.commitDirs[globalRef.CommitId] {
			if d == accountRoot || strings.HasPrefix(d, accountPrefix) {
				forkDirs[d] = struct{}{}
				hasAccountDir = true
			}
		}
	}
	changedPaths := []string{}
	if hasAccountDir {
		forkDirs[accountRoot] = struct{}{}
		changedPaths = []string{accountRoot}
	}
	commitID := s.b.nextIDLocked("commit")
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	commit := &corev1.Commit{
		Id:           commitID,
		RootTreeId:   "mem_tree_" + commitID,
		Author:       "system",
		Message:      "Initialize account ref " + targetRef,
		CreatedAt:    createdAt,
		ChangedPaths: changedPaths,
	}
	s.b.commits[commitID] = cloneCommit(commit)
	s.b.commitFiles[commitID] = forkFiles
	s.b.commitDirs[commitID] = forkDirs
	s.b.refs[targetRef] = &corev1.Ref{
		Name:      targetRef,
		CommitId:  commitID,
		UpdatedAt: createdAt,
		UpdatedBy: "system",
	}
	s.b.accountDefaultRefs[slug] = targetRef
	return targetRef, commitID, nil
}

func (s *RepositoryStore) RootTreeForCommit(ctx context.Context, commitID string) (string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	commit := s.b.commits[commitID]
	if commit == nil {
		return "", storage.ErrNotFound
	}
	return commit.RootTreeId, nil
}

func (s *RepositoryStore) HasCommitWithRootTree(ctx context.Context, rootTreeID string) (bool, error) {
	if rootTreeID == "" {
		return false, nil
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	for _, commit := range s.b.commits {
		if commit != nil && strings.TrimSpace(commit.GetRootTreeId()) == rootTreeID {
			return true, nil
		}
	}
	return false, nil
}

func (s *RepositoryStore) GetFileAtTree(ctx context.Context, rootTreeID, p string) (*storage.FileEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	files, _, ok := s.b.filesAndDirsForRootTreeLocked(rootTreeID)
	if !ok {
		return nil, storage.ErrNotFound
	}
	file, ok := files[p]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return cloneFile(file), nil
}

func (s *RepositoryStore) GetEntryAtTree(ctx context.Context, rootTreeID, p string) (*storage.TreeEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	files, dirs, ok := s.b.filesAndDirsForRootTreeLocked(rootTreeID)
	if !ok {
		return nil, storage.ErrNotFound
	}
	return treeEntryFromMemorySnapshot(files, dirs, p)
}

func (s *RepositoryStore) ListTreeAtTree(ctx context.Context, rootTreeID, p string) ([]storage.TreeEntry, error) {
	s.b.mu.Lock()
	files, dirs, ok := s.b.filesAndDirsForRootTreeLocked(rootTreeID)
	s.b.mu.Unlock()
	if !ok {
		return nil, storage.ErrNotFound
	}
	var out []storage.TreeEntry
	var walk func(dir string)
	walk = func(dir string) {
		for _, entry := range directoryEntries(dir, files, dirs) {
			out = append(out, entry)
			if entry.Kind == "directory" {
				walk(entry.Path)
			}
		}
	}
	walk(p)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (s *RepositoryStore) WalkTreeAtTree(ctx context.Context, rootTreeID, prefix, afterPath string, visit func(storage.TreeEntry) (bool, error)) error {
	if visit == nil {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	entries, err := s.ListTreeAtTree(ctx, rootTreeID, prefix)
	if err != nil {
		return err
	}
	start := 0
	if afterPath != "" {
		start = sort.Search(len(entries), func(i int) bool { return entries[i].Path > afterPath })
	}
	for _, entry := range entries[start:] {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		cont, err := visit(entry)
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
	}
	return nil
}

func (s *RepositoryStore) ReadSubtreeAtTree(ctx context.Context, rootTreeID, p string, opts storage.SubtreeOptions) (*storage.SubtreeResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	s.b.mu.Lock()
	files, dirs, ok := s.b.filesAndDirsForRootTreeLocked(rootTreeID)
	if !ok {
		s.b.mu.Unlock()
		return nil, storage.ErrNotFound
	}
	filesCopy := cloneFileMap(files)
	dirsCopy := cloneDirSet(dirs)
	s.b.mu.Unlock()

	startPath := strings.TrimRight(strings.TrimSpace(p), "/")
	if startPath == "" {
		startPath = "/"
	}
	startTreeID := rootTreeID
	if startPath != "/" {
		entry, err := treeEntryFromMemorySnapshot(filesCopy, dirsCopy, startPath)
		if err != nil {
			return nil, err
		}
		if entry.Kind != "directory" {
			return nil, fmt.Errorf("%w: %s is not a directory", storage.ErrInvalid, startPath)
		}
		startTreeID = entry.TreeID
	}

	maxDepth := opts.MaxDepth
	if maxDepth < 0 {
		maxDepth = 0
	}
	if maxDepth > treestore.MaxSubtreeDepth {
		maxDepth = treestore.MaxSubtreeDepth
	}
	maxNodes := opts.MaxNodes
	if maxNodes <= 0 {
		maxNodes = treestore.DefaultSubtreeMaxNodes
	}
	if maxNodes > treestore.MaxSubtreeNodes {
		maxNodes = treestore.MaxSubtreeNodes
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = treestore.DefaultSubtreeMaxEntries
	}
	if maxEntries > treestore.MaxSubtreeEntries {
		maxEntries = treestore.MaxSubtreeEntries
	}

	if opts.PathFilter != nil && startPath != "/" && !opts.PathFilter(startPath) {
		return &storage.SubtreeResult{}, nil
	}
	if startTreeID != "" {
		if _, excluded := opts.ExcludeTreeIDs[startTreeID]; excluded {
			return &storage.SubtreeResult{}, nil
		}
	}

	type dirItem struct {
		path   string
		treeID string
	}
	result := &storage.SubtreeResult{}
	level := []dirItem{{path: startPath, treeID: startTreeID}}
	totalEntries := 0

	for depth := 0; depth <= maxDepth && len(level) > 0; depth++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		remNodes := maxNodes - len(result.Nodes)
		if remNodes <= 0 {
			result.Truncated = true
			break
		}
		batch := level
		if len(batch) > remNodes {
			batch = level[:remNodes]
			result.Truncated = true
		}

		var nextLevel []dirItem
		budgetExhausted := false

		for i, d := range batch {
			rawEntries := directoryEntries(d.path, filesCopy, dirsCopy)
			entries := make([]storage.TreeEntry, 0, len(rawEntries))
			var childDirs []dirItem
			filtered := false
			nodeTruncated := false

			for _, entry := range rawEntries {
				if opts.PathFilter != nil && !opts.PathFilter(entry.Path) {
					filtered = true
					continue
				}
				if totalEntries >= maxEntries {
					nodeTruncated = true
					result.Truncated = true
					budgetExhausted = true
					break
				}
				entries = append(entries, entry)
				totalEntries++

				if entry.Kind == "directory" && depth < maxDepth {
					if _, excluded := opts.ExcludeTreeIDs[entry.TreeID]; !excluded || entry.TreeID == "" {
						childDirs = append(childDirs, dirItem{path: entry.Path, treeID: entry.TreeID})
					}
				}
			}

			nodeTreeID := d.treeID
			if nodeTruncated {
				nodeTreeID = ""
			} else if filtered {
				idEntries := make([]objectid.TreeEntry, len(entries))
				for idx, e := range entries {
					idEntries[idx] = objectid.TreeEntry{
						Name:        e.Name,
						Kind:        e.Kind,
						Mode:        e.Mode,
						TreeID:      e.TreeID,
						BlobID:      e.BlobID,
						Size:        e.Size,
						ContentHash: e.ContentHash,
					}
				}
				nodeTreeID = objectid.TreeID(idEntries)
				if _, excluded := opts.ExcludeTreeIDs[nodeTreeID]; excluded && nodeTreeID != "" {
					continue
				}
			}

			result.Nodes = append(result.Nodes, storage.SubtreeNode{
				Path:      d.path,
				TreeID:    nodeTreeID,
				Entries:   entries,
				Truncated: nodeTruncated,
			})
			if !nodeTruncated {
				nextLevel = append(nextLevel, childDirs...)
			}
			if totalEntries >= maxEntries {
				if i+1 < len(batch) || len(nextLevel) > 0 {
					result.Truncated = true
					budgetExhausted = true
				}
				if budgetExhausted {
					break
				}
			}
		}

		if budgetExhausted {
			break
		}
		level = nextLevel
	}

	return result, nil
}

func (s *RepositoryStore) DiffTreeAtTree(ctx context.Context, oldRootTreeID, newRootTreeID, p string) ([]storage.TreeEntry, []string, error) {
	prev, err := s.ListTreeAtTree(ctx, oldRootTreeID, p)
	if err != nil {
		return nil, nil, err
	}
	next, err := s.ListTreeAtTree(ctx, newRootTreeID, p)
	if err != nil {
		return nil, nil, err
	}
	changed, removed := storage.DiffTreeListings(prev, next)
	return changed, removed, nil
}

func (s *RepositoryStore) ListDirectoryAtTree(ctx context.Context, rootTreeID, p string) ([]storage.TreeEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	files, dirs, ok := s.b.filesAndDirsForRootTreeLocked(rootTreeID)
	if !ok {
		return nil, storage.ErrNotFound
	}
	entries := directoryEntries(p, files, dirs)
	if len(entries) == 0 && p != "/" && !hasDescendant(files, p) && !hasDescendantDir(dirs, p) {
		if _, ok := dirs[p]; ok {
			return nil, nil
		}
		return nil, storage.ErrNotFound
	}
	return entries, nil
}

func (s *RepositoryStore) GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	commit := s.b.commits[commitID]
	if commit == nil {
		return nil, storage.ErrNotFound
	}
	return cloneCommit(commit), nil
}

func (s *RepositoryStore) GetCommits(ctx context.Context, commitIDs []string) (map[string]*corev1.Commit, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	out := make(map[string]*corev1.Commit, len(commitIDs))
	for _, id := range commitIDs {
		if commit := s.b.commits[id]; commit != nil {
			out[id] = cloneCommit(commit)
		}
	}
	return out, nil
}

func (s *RepositoryStore) ResolveCommitCandidates(ctx context.Context, filter storage.CommitResolveFilter) ([]*corev1.Commit, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	idPrefix := strings.TrimSpace(filter.IDPrefix)
	if idPrefix == "" {
		return nil, storage.ErrInvalid
	}
	limit := filter.Limit
	if limit <= 0 || limit > 20 {
		limit = 2
	}
	prefixes := normalizePathPrefixes(filter.PathPrefixes)
	refSet := map[string]struct{}{}
	for _, ref := range filter.EntityRefs {
		ref.AccountID = strings.TrimSpace(ref.AccountID)
		ref.EntityID = strings.TrimSpace(ref.EntityID)
		if ref.AccountID == "" || ref.EntityID == "" {
			continue
		}
		refSet[ref.AccountID+"\x00"+ref.EntityID] = struct{}{}
	}
	commits := make([]*corev1.Commit, 0, limit)
	for _, commit := range s.b.commits {
		if commit.Id == "mem_root" || !strings.HasPrefix(commit.Id, idPrefix) {
			continue
		}
		if !commitMatchesResolveFilter(s.b, commit, prefixes, refSet, filter.IncludePrefixesWithEntities) {
			continue
		}
		commits = append(commits, cloneCommit(commit))
	}
	sortCommits(commits)
	if len(commits) > limit {
		commits = commits[:limit]
	}
	return commits, nil
}

func (s *RepositoryStore) ListCommitPage(ctx context.Context, refName string, limit int, pageToken string) (*storage.CommitListPage, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.listCommitPageLocked(refName, limit, pageToken, func(commit *corev1.Commit) bool { return commit.Id != "mem_root" })
}

func (s *RepositoryStore) ListCommitChain(ctx context.Context, refName, stopCommitID string, prefixes []string) (*storage.CommitChain, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if refName == "" {
		refName = storage.DefaultTargetRef
	}
	ref := s.b.refs[refName]
	if ref == nil || ref.CommitId == "" {
		return nil, storage.ErrNotFound
	}
	chain := &storage.CommitChain{HeadCommitID: ref.CommitId}
	var newestFirst []*corev1.Commit
	for id := ref.CommitId; id != ""; {
		if stopCommitID != "" && id == stopCommitID {
			chain.FoundStop = true
			break
		}
		commit := s.b.commits[id]
		if commit == nil {
			break
		}
		if commitTouchesPrefixes(commit.ChangedPaths, prefixes) {
			newestFirst = append(newestFirst, cloneCommit(commit))
		}
		if len(commit.ParentIds) == 0 {
			break
		}
		id = commit.ParentIds[0]
	}
	for i := len(newestFirst) - 1; i >= 0; i-- {
		chain.Commits = append(chain.Commits, newestFirst[i])
	}
	return chain, nil
}

// commitTouchesPrefixes reports whether any changed path lies inside a prefix
// or is an ancestor directory of one (for example an account root change).
func commitTouchesPrefixes(changed, prefixes []string) bool {
	for _, p := range changed {
		for _, prefix := range prefixes {
			prefix = strings.TrimRight(prefix, "/")
			if prefix == "" || p == prefix ||
				strings.HasPrefix(p, prefix+"/") || strings.HasPrefix(prefix, p+"/") {
				return true
			}
		}
	}
	return false
}

func (s *RepositoryStore) ListCommitPageByPathPrefixes(ctx context.Context, refName string, prefixes []string, limit int, pageToken string) (*storage.CommitListPage, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.b.listCommitPageLocked(refName, limit, pageToken, func(commit *corev1.Commit) bool {
		for _, changed := range commit.ChangedPaths {
			for _, prefix := range prefixes {
				if pathContains(prefix, changed) {
					return true
				}
			}
		}
		return false
	})
}

func memoryEntityRefMatches(commit *corev1.Commit, bounds map[string]*time.Time, ref storage.HistoryEntityRef) bool {
	bound, ok := bounds[ref.AccountID+"\x00"+ref.EntityID]
	if !ok {
		return false
	}
	if bound == nil {
		return true
	}
	ct, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(commit.GetCreatedAt()))
	if err != nil {
		return true
	}
	return ct.Before(*bound)
}

func memoryEntityRefBounds(refs []storage.HistoryEntityRef) map[string]*time.Time {
	bounds := make(map[string]*time.Time, len(refs))
	for _, ref := range refs {
		k := ref.AccountID + "\x00" + ref.EntityID
		prev, exists := bounds[k]
		if !exists || (prev != nil && (ref.BeforeCommittedAt == nil || ref.BeforeCommittedAt.After(*prev))) {
			if ref.BeforeCommittedAt == nil {
				bounds[k] = nil
			} else {
				t := ref.BeforeCommittedAt.UTC()
				bounds[k] = &t
			}
		}
	}
	return bounds
}

func (s *RepositoryStore) ListCommitPageByEntityRefs(ctx context.Context, refName string, refs []storage.HistoryEntityRef, limit int, pageToken string) (*storage.CommitListPage, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	bounds := memoryEntityRefBounds(refs)
	return s.b.listCommitPageLocked(refName, limit, pageToken, func(commit *corev1.Commit) bool {
		for _, changed := range commit.ChangedPaths {
			for _, ref := range s.b.entityChanges[changed] {
				if memoryEntityRefMatches(commit, bounds, ref) {
					return true
				}
			}
		}
		return false
	})
}

func (s *RepositoryStore) ListCommitPageByEntityRefsOrPathPrefixes(ctx context.Context, refName string, refs []storage.HistoryEntityRef, prefixes []string, limit int, pageToken string) (*storage.CommitListPage, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	bounds := memoryEntityRefBounds(refs)
	return s.b.listCommitPageLocked(refName, limit, pageToken, func(commit *corev1.Commit) bool {
		for _, changed := range commit.ChangedPaths {
			for _, prefix := range prefixes {
				if pathContains(prefix, changed) {
					return true
				}
			}
			for _, ref := range s.b.entityChanges[changed] {
				if memoryEntityRefMatches(commit, bounds, ref) {
					return true
				}
			}
		}
		return false
	})
}

func (s *RepositoryStore) CurrentPathEntitiesByPrefixes(ctx context.Context, refName string, prefixes []string) ([]storage.CurrentPathEntity, error) {
	return s.CurrentPathEntitiesByPrefixesLimited(ctx, refName, prefixes, 0)
}

func (s *RepositoryStore) CurrentPathEntitiesByPrefixesLimited(ctx context.Context, refName string, prefixes []string, limit int) ([]storage.CurrentPathEntity, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []storage.CurrentPathEntity
	for _, entity := range s.b.entitiesByPath {
		for _, prefix := range prefixes {
			if pathContains(prefix, entity.Path) {
				out = append(out, entity)
				break
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Path < out[j].Path
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *RepositoryStore) CurrentPathEntitiesByPaths(ctx context.Context, refName string, in []string) ([]storage.CurrentPathEntity, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []storage.CurrentPathEntity
	for _, p := range in {
		if entity, ok := s.b.entitiesByPath[p]; ok {
			out = append(out, entity)
		}
	}
	return out, nil
}

func (s *RepositoryStore) ExpandEntityLineage(ctx context.Context, refs []storage.HistoryEntityRef, maxDepth int) ([]storage.HistoryEntityRef, error) {
	out := make([]storage.HistoryEntityRef, len(refs))
	copy(out, refs)
	return out, nil
}

func (s *RepositoryStore) GetFile(ctx context.Context, commitID, p string) (*storage.FileEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	file, ok := s.b.commitFiles[commitID][p]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return cloneFile(file), nil
}

func (s *RepositoryStore) GetEntry(ctx context.Context, commitID, p string) (*storage.TreeEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	files := s.b.commitFiles[commitID]
	if files == nil {
		return nil, storage.ErrNotFound
	}
	return treeEntryFromMemorySnapshot(files, s.b.commitDirs[commitID], p)
}

func (s *RepositoryStore) ListDirectory(ctx context.Context, commitID, p string) ([]storage.TreeEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	files := s.b.commitFiles[commitID]
	if files == nil {
		return nil, storage.ErrNotFound
	}
	dirs := s.b.commitDirs[commitID]
	entries := directoryEntries(p, files, dirs)
	if len(entries) == 0 && p != "/" && !hasDescendant(files, p) && !hasDescendantDir(dirs, p) {
		if _, ok := dirs[p]; ok {
			return nil, nil
		}
		return nil, storage.ErrNotFound
	}
	return entries, nil
}

func (s *RepositoryStore) ListFiles(ctx context.Context, commitID, prefix string) ([]storage.FileEntry, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	files := s.b.commitFiles[commitID]
	if files == nil {
		return nil, storage.ErrNotFound
	}
	var out []storage.FileEntry
	for _, file := range files {
		if pathContains(prefix, file.Path) {
			out = append(out, file)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func (b *backend) listCommitPageLocked(refName string, limit int, pageToken string, include func(*corev1.Commit) bool) (*storage.CommitListPage, error) {
	if refName == "" {
		refName = storage.DefaultTargetRef
	}
	limit = storage.NormalizeCommitListLimit(limit)
	cursor, err := storage.DecodeCommitPageToken(pageToken)
	if err != nil {
		return nil, err
	}
	ref := b.refs[refName]
	if ref == nil {
		return nil, storage.ErrNotFound
	}
	var commits []*corev1.Commit
	for _, commit := range b.commits {
		if include(commit) {
			commits = append(commits, cloneCommit(commit))
		}
	}
	sortCommits(commits)
	if cursor != nil {
		cursorTime, err := cursor.CommittedAtTime()
		if err != nil {
			return nil, err
		}
		filtered := make([]*corev1.Commit, 0, len(commits))
		for _, commit := range commits {
			ct, parseErr := time.Parse(time.RFC3339Nano, commit.CreatedAt)
			if parseErr != nil {
				continue
			}
			if ct.Before(cursorTime) || (ct.Equal(cursorTime) && commit.Id < cursor.CommitID) {
				filtered = append(filtered, commit)
			}
		}
		commits = filtered
	}
	nextToken := ""
	if len(commits) > limit {
		commits = commits[:limit]
		if tok, err := storage.CommitPageTokenForCommit(commits[limit-1]); err == nil {
			nextToken = tok
		}
	}
	return &storage.CommitListPage{Commits: commits, NextPageToken: nextToken}, nil
}

func normalizePathPrefixes(prefixes []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
		if prefix == "" {
			prefix = "/"
		}
		if _, ok := seen[prefix]; ok {
			continue
		}
		seen[prefix] = struct{}{}
		out = append(out, prefix)
	}
	sort.Strings(out)
	return out
}

func commitMatchesResolveFilter(b *backend, commit *corev1.Commit, prefixes []string, entityRefs map[string]struct{}, includePrefixesWithEntities bool) bool {
	if len(prefixes) == 0 && len(entityRefs) == 0 {
		return true
	}
	if includePrefixesWithEntities || len(entityRefs) == 0 {
		for _, changed := range commit.ChangedPaths {
			for _, prefix := range prefixes {
				if pathContains(prefix, changed) {
					return true
				}
			}
		}
	}
	for _, changed := range commit.ChangedPaths {
		for _, ref := range b.entityChanges[changed] {
			if _, ok := entityRefs[ref.AccountID+"\x00"+ref.EntityID]; ok {
				return true
			}
		}
	}
	return false
}

func sortCommits(commits []*corev1.Commit) {
	sort.Slice(commits, func(i, j int) bool {
		if commits[i].CreatedAt == commits[j].CreatedAt {
			return commits[i].Id > commits[j].Id
		}
		return commits[i].CreatedAt > commits[j].CreatedAt
	})
}

func (s *RepositoryStore) CommitAncestry(ctx context.Context, startCommitID string, limit int) ([]string, error) {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	var out []string
	for id := startCommitID; id != "" && (limit <= 0 || len(out) < limit); {
		commit := s.b.commits[id]
		if commit == nil {
			if len(out) == 0 {
				return nil, storage.ErrNotFound
			}
			break
		}
		out = append(out, id)
		if len(commit.ParentIds) == 0 {
			break
		}
		id = commit.ParentIds[0]
	}
	return out, nil
}

// FileChanges: the memory store keeps no history index, so blame reads trees.
func (s *RepositoryStore) FileChanges(ctx context.Context, refName string, commitIDs []string) ([]storage.FileChange, error) {
	return nil, nil
}

func (s *RepositoryStore) EnsureDirectories(ctx context.Context, subjectID string, dirPaths []string, message string) ([]string, error) {
	return s.EnsureDirectoriesOnRef(ctx, storage.DefaultTargetRef, subjectID, dirPaths, message)
}

func (s *RepositoryStore) EnsureDirectoriesOnRef(ctx context.Context, targetRef, subjectID string, dirPaths []string, message string) ([]string, error) {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	candidates := storage.DirectoryHierarchy(dirPaths)
	if len(candidates) == 0 {
		return nil, nil
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if err := s.b.checkGlobalRefFreezeLocked("ensure_directories_on_ref", targetRef); err != nil {
		return nil, err
	}

	ref := s.b.refs[targetRef]
	if ref == nil {
		return nil, storage.ErrNotFound
	}
	files := s.b.commitFiles[ref.CommitId]
	dirs := s.b.commitDirs[ref.CommitId]

	missing := make([]string, 0, len(candidates))
	for _, p := range candidates {
		entry, err := treeEntryFromMemorySnapshot(files, dirs, p)
		if errors.Is(err, storage.ErrNotFound) {
			missing = append(missing, p)
			continue
		}
		if err != nil {
			return nil, err
		}
		if entry.Kind != "directory" {
			return nil, fmt.Errorf("%w: %s is not a directory", storage.ErrInvalid, p)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}

	nextFiles := cloneFileMap(files)
	nextDirs := cloneDirSet(dirs)
	for _, p := range missing {
		nextDirs[p] = struct{}{}
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Create directories"
	}
	commitID := s.b.nextIDLocked("commit")
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	commit := &corev1.Commit{
		Id:           commitID,
		ParentIds:    []string{ref.CommitId},
		RootTreeId:   "mem_tree_" + commitID,
		Author:       subjectID,
		Message:      message,
		CreatedAt:    createdAt,
		ChangedPaths: append([]string(nil), missing...),
	}
	s.b.commits[commitID] = cloneCommit(commit)
	s.b.commitFiles[commitID] = nextFiles
	s.b.commitDirs[commitID] = nextDirs
	s.b.refs[targetRef] = &corev1.Ref{
		Name:      targetRef,
		CommitId:  commitID,
		UpdatedAt: createdAt,
		UpdatedBy: subjectID,
	}
	for _, p := range missing {
		accountSlug := strings.Split(strings.TrimPrefix(p, "/"), "/")[0]
		s.b.entitiesByPath[p] = storage.CurrentPathEntity{
			Path:      p,
			AccountID: accountSlug,
			EntityID:  s.b.nextIDLocked("ent"),
			Kind:      "directory",
		}
	}
	return missing, nil
}

func (s *RepositoryStore) CommitEditsOnRef(ctx context.Context, targetRef, subjectID string, edits []storage.DirectFileEdit, message string) (string, error) {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		targetRef = storage.DefaultTargetRef
	}
	if len(edits) == 0 {
		return "", nil
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if err := s.b.checkGlobalRefFreezeLocked("commit_edits_on_ref", targetRef); err != nil {
		return "", err
	}

	ref := s.b.refs[targetRef]
	if ref == nil {
		return "", storage.ErrNotFound
	}
	nextFiles := cloneFileMap(s.b.commitFiles[ref.CommitId])
	nextDirs := cloneDirSet(s.b.commitDirs[ref.CommitId])

	var changed []string
	seenChanged := make(map[string]struct{}, len(edits))
	addChanged := func(p string) {
		if _, dup := seenChanged[p]; dup {
			return
		}
		seenChanged[p] = struct{}{}
		changed = append(changed, p)
	}
	for _, edit := range edits {
		p := strings.TrimSpace(edit.Path)
		if p == "" {
			continue
		}
		switch edit.Op {
		case "mkdir":
			for _, anc := range storage.DirectoryHierarchy([]string{p}) {
				nextDirs[anc] = struct{}{}
			}
			addChanged(p)
		case "upsert":
			if idx := strings.LastIndex(p, "/"); idx > 0 {
				for _, anc := range storage.DirectoryHierarchy([]string{p[:idx]}) {
					nextDirs[anc] = struct{}{}
				}
			}
			mode := edit.Mode
			if mode == 0 {
				mode = 0o100644
			}
			nextFiles[p] = storage.FileEntry{
				Path:        p,
				BlobID:      edit.BlobID,
				ContentHash: edit.ContentHash,
				Mode:        mode,
				Size:        edit.Size,
			}
			delete(nextDirs, p)
			addChanged(p)
		case "delete":
			if _, ok := nextFiles[p]; ok {
				delete(nextFiles, p)
				addChanged(p)
			} else if _, ok := nextDirs[p]; ok {
				delete(nextDirs, p)
				addChanged(p)
			}
		}
	}
	if len(changed) == 0 {
		return ref.CommitId, nil
	}
	sort.Strings(changed)
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Update files"
	}
	commitID := s.b.nextIDLocked("commit")
	createdAt := time.Now().UTC().Format(time.RFC3339Nano)
	commit := &corev1.Commit{
		Id:           commitID,
		ParentIds:    []string{ref.CommitId},
		RootTreeId:   "mem_tree_" + commitID,
		Author:       subjectID,
		Message:      message,
		CreatedAt:    createdAt,
		ChangedPaths: changed,
	}
	s.b.commits[commitID] = cloneCommit(commit)
	s.b.commitFiles[commitID] = nextFiles
	s.b.commitDirs[commitID] = nextDirs
	s.b.refs[targetRef] = &corev1.Ref{
		Name:      targetRef,
		CommitId:  commitID,
		UpdatedAt: createdAt,
		UpdatedBy: subjectID,
	}
	return commitID, nil
}
