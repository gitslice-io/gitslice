package searchshard

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"strings"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/treestore"
	"golang.org/x/sync/errgroup"
)

// SearchCodeAtCommit runs a commit-exact stateless SearchCode query against
// commitID using the nearest immutable sharded Manifest (scoped to the
// requested top-level account prefix) plus a live treestore DeltaOverlay.
// When no base manifest exists yet for the account scope, it triggers a
// non-blocking singleflight background warm-up and returns usedIndex=false so
// the caller falls back cleanly for the first request.
func (s *Service) SearchCodeAtCommit(ctx context.Context, commitID string, req SearchCodeRequest) (*SearchCodeResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		if len(req.PathPrefixes) > 0 && ScopeForPrefixes(req.PathPrefixes) == "" {
			return s.searchCodeMultiScope(ctx, commitID, req)
		}
		return nil, false, nil
	}
	req.Delta = delta
	res, err := s.reader.SearchCode(ctx, manifest, req)
	if err != nil {
		if errors.Is(err, ErrQueryTooBroad) {
			recordQueryMetrics("search_code", "too_broad", QueryStats{})
			return nil, false, nil
		}
		recordQueryMetrics("search_code", "error", QueryStats{})
		return nil, true, err
	}
	recordQueryMetrics("search_code", "ok", res.Stats)
	return res, true, nil
}

const (
	maxMultiScopeFanout = 32
	multiScopeConc      = 4
)

func groupPrefixesByScope(rawPrefixes []string) map[string][]string {
	norm := NormalizePathPrefixes(rawPrefixes)
	if len(norm) == 0 {
		return nil
	}
	groups := make(map[string][]string)
	for _, p := range norm {
		seg := p
		if slash := strings.IndexByte(seg, '/'); slash >= 0 {
			seg = seg[:slash]
		}
		scope := cleanScope(seg)
		if scope == "" {
			return nil
		}
		groups[scope] = append(groups[scope], "/"+p)
	}
	return groups
}

// searchCodeMultiScope handles multi-account queries while the unified global
// manifest is still cold by pruning empty account roots via a single root
// directory read and fanning out across warm per-account scoped manifests.
// Returns used=false if any non-empty account is still unindexed (while
// triggering background warm-up for it).
func (s *Service) searchCodeMultiScope(ctx context.Context, commitID string, req SearchCodeRequest) (*SearchCodeResult, bool, error) {
	groups := groupPrefixesByScope(req.PathPrefixes)
	if len(groups) < 2 {
		return nil, false, nil
	}
	commit, err := s.commits.GetCommit(ctx, strings.TrimSpace(commitID))
	if err != nil || commit.GetRootTreeId() == "" {
		return nil, false, nil
	}

	rootEntries, err := s.trees.ListDirectory(ctx, commit.GetRootTreeId(), "/")
	if err != nil {
		return nil, false, err
	}
	existingDirs := make(map[string]struct{}, len(rootEntries))
	for _, entry := range rootEntries {
		if entry.Kind == "directory" && entry.Name != "" {
			existingDirs[entry.Name] = struct{}{}
		}
	}

	scopes := make([]string, 0, len(groups))
	for sc := range groups {
		if _, ok := existingDirs[sc]; ok {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		return &SearchCodeResult{}, true, nil
	}
	if len(scopes) > maxMultiScopeFanout {
		return nil, false, nil
	}
	sort.Strings(scopes)

	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}

	type scopeResult struct {
		res  *SearchCodeResult
		used bool
	}
	results := make([]scopeResult, len(scopes))
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(multiScopeConc)
	for i, sc := range scopes {
		eg.Go(func() error {
			subReq := req
			subReq.PathPrefixes = groups[sc]
			subReq.Delta = nil
			subRes, used, err := s.SearchCodeAtCommit(gctx, commitID, subReq)
			if err != nil {
				return err
			}
			results[i] = scopeResult{res: subRes, used: used}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, true, err
	}

	merged := &SearchCodeResult{}
	anyUsed := false
	anyCold := false
	for _, sr := range results {
		if !sr.used || sr.res == nil {
			// This non-empty account had no scoped manifest yet; background
			// warm-up was triggered by the recursive call above.
			anyCold = true
			continue
		}
		anyUsed = true
		merged.Stats.ShardsTotal += sr.res.Stats.ShardsTotal
		merged.Stats.ShardsRouted += sr.res.Stats.ShardsRouted
		merged.Stats.ShardsMatchedTOC += sr.res.Stats.ShardsMatchedTOC
		merged.Stats.TOCCacheHits += sr.res.Stats.TOCCacheHits
		merged.Stats.TOCCacheMisses += sr.res.Stats.TOCCacheMisses
		merged.Stats.TOCBytesRead += sr.res.Stats.TOCBytesRead
		merged.Stats.RangeReads += sr.res.Stats.RangeReads
		merged.Stats.BytesRead += sr.res.Stats.BytesRead
		merged.Stats.FileBlocksRead += sr.res.Stats.FileBlocksRead
		merged.Stats.CandidatesChecked += sr.res.Stats.CandidatesChecked
		merged.Stats.BlobsFetched += sr.res.Stats.BlobsFetched
		merged.Stats.DeltaFilesScanned += sr.res.Stats.DeltaFilesScanned
		if sr.res.Truncated {
			merged.Truncated = true
		}
		for _, m := range sr.res.Matches {
			if len(merged.Matches) >= maxResults {
				merged.Truncated = true
				break
			}
			merged.Matches = append(merged.Matches, m)
		}
	}
	if !anyUsed {
		return nil, false, nil
	}
	if anyCold {
		merged.Truncated = true
	}
	return merged, true, nil
}

// FindSymbolsAtCommit runs a commit-exact stateless exact-name FindSymbols
// query against commitID.
func (s *Service) FindSymbolsAtCommit(ctx context.Context, commitID string, req FindSymbolsRequest) (*FindSymbolsResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	req.Delta = delta
	res, err := s.reader.FindSymbols(ctx, manifest, req)
	if err != nil {
		recordQueryMetrics("find_symbols", "error", QueryStats{})
		return nil, true, err
	}
	recordQueryMetrics("find_symbols", "ok", res.Stats)
	return res, true, nil
}

// FindReferencesAtCommit runs a commit-exact stateless FindReferences query
// against commitID.
func (s *Service) FindReferencesAtCommit(ctx context.Context, commitID string, req FindReferencesRequest) (*FindReferencesResult, bool, error) {
	manifest, delta, ok, err := s.resolveManifestAndDelta(ctx, commitID, req.PathPrefixes, req.PathFilter)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	req.Delta = delta
	res, err := s.reader.FindReferences(ctx, manifest, req)
	if err != nil {
		recordQueryMetrics("find_references", "error", QueryStats{})
		return nil, true, err
	}
	recordQueryMetrics("find_references", "ok", res.Stats)
	return res, true, nil
}

func (s *Service) triggerWarmup(scope, commitID string) {
	s.triggerWarmupWithOpts(scope, commitID, IndexOptions{})
}

func (s *Service) triggerWarmupForced(scope, commitID string) {
	s.triggerWarmupWithOpts(scope, commitID, IndexOptions{Force: true})
}

func (s *Service) triggerWarmupWithOpts(scope, commitID string, opts IndexOptions) {
	scope = cleanScope(scope)
	if commitID == "" {
		return
	}
	s.warmupMu.Lock()
	if _, active := s.warmupActive[scope]; active {
		s.warmupMu.Unlock()
		return
	}
	select {
	case <-s.warmupCtx.Done():
		s.warmupMu.Unlock()
		return
	case s.warmupSem <- struct{}{}:
	default:
		s.warmupMu.Unlock()
		return
	}
	s.warmupActive[scope] = struct{}{}
	s.warmupWG.Add(1)
	s.warmupMu.Unlock()

	go func() {
		defer func() {
			<-s.warmupSem
			s.warmupMu.Lock()
			delete(s.warmupActive, scope)
			s.warmupMu.Unlock()
			s.warmupWG.Done()
		}()
		ctx, cancel := context.WithTimeout(s.warmupCtx, warmupTimeout)
		defer cancel()
		if _, err := s.IndexScopeCommitWithOptions(ctx, scope, commitID, opts); err != nil && ctx.Err() == nil && !errors.Is(err, ErrIndexLeaseHeld) {
			slog.Warn("on-demand searchshard warmup failed", "scope", scope, "commit_id", commitID, "error", err)
		}
	}()
}

func (s *Service) resolveScopeTreeID(ctx context.Context, rootTreeID, scope string) (string, bool, error) {
	if scope == "" {
		return rootTreeID, true, nil
	}
	entry, err := s.trees.GetEntry(ctx, rootTreeID, scopeTreePrefix(scope))
	if err != nil {
		if errors.Is(err, treestore.ErrNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if entry == nil || entry.Kind != "directory" {
		return "", false, nil
	}
	return entry.TreeID, true, nil
}

func (s *Service) resolveManifestAndDelta(
	ctx context.Context,
	commitID string,
	rawPrefixes []string,
	pathFilter func(string) bool,
) (*Manifest, *DeltaOverlay, bool, error) {
	commitID = strings.TrimSpace(commitID)
	if commitID == "" {
		return nil, nil, false, nil
	}
	commit, err := s.commits.GetCommit(ctx, commitID)
	if err != nil {
		return nil, nil, false, nil
	}
	targetTreeID := commit.GetRootTreeId()
	if targetTreeID == "" {
		return nil, nil, false, nil
	}

	reqScope := ScopeForPrefixes(rawPrefixes)
	activeScope := ""
	var (
		basePtr      *CommitManifestPointer
		baseManifest *Manifest
	)
	// For single-account queries, prefer a warm per-account scoped manifest
	// first so commits on isolated per-account refs (whose root tree contains
	// only /<account>) never diff against a multi-account global manifest.
	if reqScope != "" {
		sPtr, sManifest, sErr := s.findBaseManifest(ctx, reqScope, commit)
		if sErr == nil && sPtr != nil && sManifest != nil {
			basePtr, baseManifest = sPtr, sManifest
			activeScope = reqScope
		}
	}
	if basePtr == nil || baseManifest == nil {
		// Fall back to the unified global path-sorted manifest: it packs 100K+
		// top-level folders into O(total bytes) shards so single-account,
		// multi-account, and global cross-tenant queries share 1 manifest.
		basePtr, baseManifest, err = s.findBaseManifest(ctx, "", commit)
		if err != nil {
			return nil, nil, false, err
		}
	}
	if basePtr == nil || baseManifest == nil {
		// Trigger non-blocking background warm-up. For commits from an isolated
		// per-account ref (1-entry root tree matching reqScope), only warm the
		// account scope so we never overwrite the unified global manifest.
		if reqScope != "" {
			s.triggerWarmup(reqScope, commitID)
			if entries, listErr := s.trees.ListDirectory(ctx, targetTreeID, "/"); listErr == nil && len(entries) == 1 && cleanScope(entries[0].Name) == reqScope {
				return nil, nil, false, nil
			}
		}
		s.triggerWarmup("", commitID)
		return nil, nil, false, nil
	}

	targetScopeTreeID, exists, err := s.resolveScopeTreeID(ctx, targetTreeID, activeScope)
	if err != nil {
		return nil, nil, false, err
	}
	if !exists {
		return nil, nil, false, nil
	}

	baseScopeTreeID := basePtr.ScopeTreeID
	if baseScopeTreeID == "" {
		baseScopeTreeID = basePtr.RootTreeID
	}
	if baseScopeTreeID == targetScopeTreeID {
		return baseManifest, nil, true, nil
	}

	// Even when using the unified global manifest, if the query is constrained
	// to a single top-level account (reqScope != ""), check its subtree first
	// so commits in unrelated accounts incur zero diff and zero delta work.
	diffPrefix := scopeTreePrefix(activeScope)
	if activeScope == "" && reqScope != "" {
		baseReqTree, baseHasReq, _ := s.resolveScopeTreeID(ctx, basePtr.RootTreeID, reqScope)
		targetReqTree, targetHasReq, _ := s.resolveScopeTreeID(ctx, targetTreeID, reqScope)
		if baseHasReq && targetHasReq {
			if baseReqTree == targetReqTree {
				return baseManifest, nil, true, nil
			}
			diffPrefix = scopeTreePrefix(reqScope)
		}
	}

	changed, removed, ok, err := s.trees.DiffTree(ctx, basePtr.RootTreeID, targetTreeID, diffPrefix)
	if err != nil {
		return nil, nil, false, err
	}
	if !ok && diffPrefix != "" {
		changed, removed, ok, err = s.trees.DiffTree(ctx, basePtr.RootTreeID, targetTreeID, "")
		if err != nil {
			return nil, nil, false, err
		}
	}
	if !ok {
		return nil, nil, false, nil
	}

	prefixes := NormalizePathPrefixes(rawPrefixes)
	var upsertedEntries []treestore.TreeEntry
	var deletedPaths []string
	var deletedPrefixes []string

	for _, r := range removed {
		np := NormalizePath(r)
		if np == "" {
			continue
		}
		deletedPaths = append(deletedPaths, np)
		deletedPrefixes = append(deletedPrefixes, np)
	}

	for _, ch := range changed {
		if ch.Kind != "file" {
			continue
		}
		np := NormalizePath(ch.Path)
		if np == "" {
			continue
		}
		deletedPaths = append(deletedPaths, np)
		if !PathMatchesPrefixes(np, prefixes) {
			continue
		}
		if pathFilter != nil && !pathFilter(np) {
			continue
		}
		if ch.Size > int64(s.buildOpts.MaxIndexableFileBytes) || codesearch.IsLikelyBinaryPath(np) {
			continue
		}
		upsertedEntries = append(upsertedEntries, ch)
	}

	autoCompactDeltaFiles := 16
	if s.compactMinInterval > 0 && s.compactMaxDeltaFiles > autoCompactDeltaFiles {
		autoCompactDeltaFiles = s.compactMaxDeltaFiles
	}
	if len(upsertedEntries) > s.maxDeltaFiles {
		// Trigger forced background catch-up compaction for this scope and fall back cleanly.
		if activeScope != "" {
			s.triggerWarmupForced(activeScope, commitID)
		} else if reqScope != "" {
			s.triggerWarmupForced(reqScope, commitID)
		}
		return nil, nil, false, nil
	}
	if len(upsertedEntries) >= autoCompactDeltaFiles {
		if activeScope != "" {
			s.triggerWarmup(activeScope, commitID)
		} else {
			s.triggerWarmup("", commitID)
		}
	}

	upserted, err := s.fetchTreeEntries(ctx, upsertedEntries)
	if err != nil {
		return nil, nil, false, err
	}
	return baseManifest, &DeltaOverlay{
		Deleted:         deletedPaths,
		DeletedPrefixes: deletedPrefixes,
		Upserted:        upserted,
	}, true, nil
}
