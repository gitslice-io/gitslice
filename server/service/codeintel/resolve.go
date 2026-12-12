package codeintel

import (
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func (s *Service) GetFileCodeIntel(ctx context.Context, req *corev1.GetFileCodeIntelRequest) (*corev1.GetFileCodeIntelResponse, error) {
	tgt, err := s.resolveTarget(
		ctx,
		req.GetSlice(),
		req.GetCommitId(),
		req.GetPath(),
		req.GetChangesetId(),
		req.GetPatchsetId(),
		req.GetRootTreeId(),
	)
	if err != nil {
		return nil, err
	}

	resp := &corev1.GetFileCodeIntelResponse{
		CommitId:  tgt.commitID,
		Path:      tgt.canonicalPath,
		Precision: precisionHeuristic,
	}

	// Tier 2: exact SCIP match.
	if tgt.scipRecord != nil && tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			resp.Precision = precisionPrecise
			resp.IndexedCommitId = tgt.scipRecord.Index.GetCommitId()
			resp.IndexerName = tgt.scipRecord.Index.GetIndexerName()
			resp.IndexerVersion = tgt.scipRecord.Index.GetIndexerVersion()
			resp.Occurrences = toProtoOccurrences(shard.Occurrences, precisionPrecise)
			return resp, nil
		}
	}

	// Tier 3: ancestor SCIP diff-mapping (with unchanged-blob fast path).
	if tgt.scipRecord != nil && !tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			indexedCommit := tgt.scipRecord.Index.GetCommitId()
			unchanged, ancBytes, ancOK, currBytes, currOK := s.loadAncestorAndCurrent(ctx, indexedCommit, tgt)
			if unchanged {
				resp.Precision = precisionPreciseMapped
				resp.IndexedCommitId = indexedCommit
				resp.IndexerName = tgt.scipRecord.Index.GetIndexerName()
				resp.IndexerVersion = tgt.scipRecord.Index.GetIndexerVersion()
				resp.Occurrences = toProtoOccurrences(shard.Occurrences, precisionPreciseMapped)
				return resp, nil
			}
			if ancOK && currOK {
				lm := internalcodeintel.ComputeLineMap(ancBytes, currBytes)
				mapped := internalcodeintel.MapOccurrencesForward(shard.Occurrences, lm)
				if len(mapped) > 0 {
					resp.Precision = precisionPreciseMapped
					resp.IndexedCommitId = indexedCommit
					resp.IndexerName = tgt.scipRecord.Index.GetIndexerName()
					resp.IndexerVersion = tgt.scipRecord.Index.GetIndexerVersion()
					resp.Occurrences = toProtoOccurrences(mapped, precisionPreciseMapped)
					return resp, nil
				}
			}
		}
	}

	// Tier 1: zero-config heuristic occurrences.
	if currBytes, ok := s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath); ok {
		occs := internalcodeintel.ExtractHeuristicOccurrences(tgt.canonicalPath, currBytes)
		resp.Occurrences = toProtoOccurrences(occs, precisionHeuristic)
	}
	return resp, nil
}

func (s *Service) ResolveSymbol(ctx context.Context, req *corev1.ResolveSymbolRequest) (*corev1.ResolveSymbolResponse, error) {
	if req.GetLine() < 1 || req.GetCol() < 1 {
		return nil, status.Error(codes.InvalidArgument, "line and col must be >= 1")
	}
	tgt, err := s.resolveTarget(
		ctx,
		req.GetSlice(),
		req.GetCommitId(),
		req.GetPath(),
		req.GetChangesetId(),
		req.GetPatchsetId(),
		req.GetRootTreeId(),
	)
	if err != nil {
		return nil, err
	}

	refLimit := int(req.GetReferenceLimit())
	if refLimit <= 0 {
		refLimit = defaultRefLimit
	}
	if refLimit > maxRefLimit {
		refLimit = maxRefLimit
	}

	// Tier 2: exact SCIP resolution.
	if tgt.scipRecord != nil && tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			if occ, ok := internalcodeintel.FindOccurrenceAt(shard, req.GetLine(), req.GetCol()); ok {
				symRec, _ := s.shards().GetSymbol(ctx, tgt.scipRecord.RootObjectKey, occ.Symbol)
				return s.buildSCIPResolveResponse(
					ctx,
					tgt,
					tgt.scipRecord,
					occ,
					symRec,
					precisionPrecise,
					nil,
					nil,
					nil,
					refLimit,
				), nil
			}
		}
	}

	// Tier 3: ancestor SCIP diff-mapped resolution (with unchanged-blob fast path).
	var preloadedCurr []byte
	var preloadedCurrOK bool
	if tgt.scipRecord != nil && !tgt.exactSCIP {
		shard, serr := s.shards().GetFileShard(ctx, tgt.scipRecord.RootObjectKey, tgt.canonicalPath)
		if serr == nil && shard != nil {
			indexedCommit := tgt.scipRecord.Index.GetCommitId()
			unchanged, ancBytes, ancOK, currBytes, currOK := s.loadAncestorAndCurrent(ctx, indexedCommit, tgt)
			if currOK {
				preloadedCurr = currBytes
				preloadedCurrOK = true
			}
			if unchanged {
				if occ, ok := internalcodeintel.FindOccurrenceAt(shard, req.GetLine(), req.GetCol()); ok {
					symRec, _ := s.shards().GetSymbol(ctx, tgt.scipRecord.RootObjectKey, occ.Symbol)
					return s.buildSCIPResolveResponse(
						ctx,
						tgt,
						tgt.scipRecord,
						occ,
						symRec,
						precisionPreciseMapped,
						nil,
						nil,
						nil,
						refLimit,
					), nil
				}
			} else if ancOK && currOK {
				lm := internalcodeintel.ComputeLineMap(ancBytes, currBytes)
				if ancLine, mapped := lm.MapCurrentToAncestor(req.GetLine()); mapped {
					if occ, ok := internalcodeintel.FindOccurrenceAt(shard, ancLine, req.GetCol()); ok {
						symRec, _ := s.shards().GetSymbol(ctx, tgt.scipRecord.RootObjectKey, occ.Symbol)
						return s.buildSCIPResolveResponse(
							ctx,
							tgt,
							tgt.scipRecord,
							occ,
							symRec,
							precisionPreciseMapped,
							lm,
							ancBytes,
							currBytes,
							refLimit,
						), nil
					}
				}
			}
		}
	}

	// Tier 1: zero-config import- & scope-aware fallback.
	currBytes := preloadedCurr
	ok := preloadedCurrOK
	if !ok {
		currBytes, ok = s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath)
	}
	if !ok {
		return &corev1.ResolveSymbolResponse{
			Precision: precisionHeuristic,
		}, nil
	}

	env := s.buildFallbackEnv(tgt)
	res := internalcodeintel.ResolveHeuristic(
		ctx,
		tgt.canonicalPath,
		currBytes,
		req.GetLine(),
		req.GetCol(),
		req.GetSymbolHint(),
		refLimit,
		env,
	)
	if res == nil {
		return &corev1.ResolveSymbolResponse{
			Precision: precisionHeuristic,
		}, nil
	}

	previewCache := make(map[string][]string)
	seedPreviewCache(previewCache, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath, currBytes)
	s.prefetchPreviews(ctx, tgt, tgt.commitID, tgt.rootTreeID, nil, previewCache, res.Definitions, res.Implementations, res.References)
	return &corev1.ResolveSymbolResponse{
		Precision:       precisionHeuristic,
		Symbol:          res.Symbol,
		DisplayName:     res.DisplayName,
		Kind:            res.Kind,
		HoverMarkdown:   res.HoverMarkdown,
		Definitions:     s.hydrateLocations(ctx, tgt, res.Definitions, tgt.commitID, tgt.rootTreeID, nil, previewCache),
		Implementations: s.hydrateLocations(ctx, tgt, res.Implementations, tgt.commitID, tgt.rootTreeID, nil, previewCache),
		References:      s.hydrateLocations(ctx, tgt, res.References, tgt.commitID, tgt.rootTreeID, nil, previewCache),
		TotalReferences: res.TotalReferences,
	}, nil
}

func (s *Service) buildSCIPResolveResponse(
	ctx context.Context,
	tgt *resolvedTarget,
	idxRec *storage.CodeIntelIndexRecord,
	occ internalcodeintel.FileOccurrence,
	symRec *internalcodeintel.SymbolRecord,
	precision string,
	currentFileLineMap *internalcodeintel.LineMap,
	ancBytes []byte,
	currBytes []byte,
	refLimit int,
) *corev1.ResolveSymbolResponse {
	indexedCommit := idxRec.Index.GetCommitId()
	resp := &corev1.ResolveSymbolResponse{
		Precision:       precision,
		IndexedCommitId: indexedCommit,
		Symbol:          occ.Symbol,
		DisplayName:     internalcodeintel.SCIPDisplayName("", occ.Symbol),
		Kind:            internalcodeintel.SCIPKindName(0, occ.Symbol),
		IndexerName:     idxRec.Index.GetIndexerName(),
		IndexerVersion:  idxRec.Index.GetIndexerVersion(),
	}
	if symRec != nil {
		if symRec.DisplayName != "" {
			resp.DisplayName = symRec.DisplayName
		}
		if symRec.Kind != "" {
			resp.Kind = symRec.Kind
		}
		resp.HoverMarkdown = symRec.HoverMarkdown
		resp.TotalReferences = symRec.TotalReferences

		refs := symRec.References
		if len(refs) > refLimit {
			refs = refs[:refLimit]
		}
		previewCache := make(map[string][]string)
		locCommit := indexedCommit
		locTree := ""
		if precision == precisionPrecise {
			locCommit = tgt.commitID
			locTree = tgt.rootTreeID
		}
		if len(currBytes) > 0 {
			seedPreviewCache(previewCache, tgt.rootTreeID, tgt.commitID, tgt.canonicalPath, currBytes)
		}
		if len(ancBytes) > 0 {
			seedPreviewCache(previewCache, "", indexedCommit, tgt.canonicalPath, ancBytes)
		}
		s.prefetchPreviews(ctx, tgt, locCommit, locTree, currentFileLineMap, previewCache, symRec.Definitions, symRec.Implementations, refs)
		resp.Definitions = s.hydrateLocations(ctx, tgt, symRec.Definitions, locCommit, locTree, currentFileLineMap, previewCache)
		resp.Implementations = s.hydrateLocations(ctx, tgt, symRec.Implementations, locCommit, locTree, currentFileLineMap, previewCache)
		resp.References = s.hydrateLocations(ctx, tgt, refs, locCommit, locTree, currentFileLineMap, previewCache)
	}
	if occ.OverrideDoc != "" {
		if resp.HoverMarkdown == "" {
			resp.HoverMarkdown = occ.OverrideDoc
		} else if !strings.Contains(resp.HoverMarkdown, occ.OverrideDoc) {
			resp.HoverMarkdown = resp.HoverMarkdown + "\n\n" + occ.OverrideDoc
		}
	}
	return resp
}

func seedPreviewCache(cache map[string][]string, rootTreeID, commitID, canonicalPath string, data []byte) {
	if len(data) == 0 || canonicalPath == "" {
		return
	}
	cache[previewCacheKey(rootTreeID, commitID, canonicalPath)] = strings.Split(string(data), "\n")
}

func previewCacheKey(rootTreeID, commitID, canonicalPath string) string {
	return rootTreeID + "|" + commitID + "|" + canonicalPath
}

type previewFetchTarget struct {
	cacheKey      string
	rootTreeID    string
	commitID      string
	canonicalPath string
}

// prefetchPreviews concurrently populates previewCache for all distinct file
// targets referenced by locationGroups (up to maxPreviewFiles), eliminating
// sequential per-file DB + ObjectStore roundtrips in hydrateLocations.
func (s *Service) prefetchPreviews(
	ctx context.Context,
	tgt *resolvedTarget,
	defaultCommitID string,
	defaultRootTreeID string,
	currentFileLineMap *internalcodeintel.LineMap,
	previewCache map[string][]string,
	locationGroups ...[]internalcodeintel.SymbolLocation,
) {
	seen := make(map[string]struct{}, len(previewCache))
	for k := range previewCache {
		seen[k] = struct{}{}
	}
	var pending []previewFetchTarget
	for _, group := range locationGroups {
		for _, loc := range group {
			if len(seen) >= maxPreviewFiles {
				break
			}
			if loc.StartLine < 1 || svckit.EnsureRepositoryPathInSlice(tgt.slice, loc.Path) != nil {
				continue
			}
			commitID := defaultCommitID
			treeID := defaultRootTreeID
			if currentFileLineMap != nil && loc.Path == tgt.canonicalPath {
				if _, ok := currentFileLineMap.MapAncestorToCurrent(loc.StartLine); ok {
					commitID = tgt.commitID
					treeID = tgt.rootTreeID
				}
			}
			key := previewCacheKey(treeID, commitID, loc.Path)
			if _, exists := seen[key]; exists {
				continue
			}
			seen[key] = struct{}{}
			pending = append(pending, previewFetchTarget{
				cacheKey:      key,
				rootTreeID:    treeID,
				commitID:      commitID,
				canonicalPath: loc.Path,
			})
		}
	}
	if len(pending) <= 1 {
		return
	}

	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(previewConcurrency)
	for _, item := range pending {
		item := item
		g.Go(func() error {
			var data []byte
			var found bool
			if item.rootTreeID != "" {
				data, found = s.readFileAtTree(ctx, item.rootTreeID, item.canonicalPath)
			} else if item.commitID != "" {
				data, found = s.readFileAtCommit(ctx, item.commitID, item.canonicalPath)
			}
			var lines []string
			if found {
				lines = strings.Split(string(data), "\n")
			}
			mu.Lock()
			previewCache[item.cacheKey] = lines
			mu.Unlock()
			return nil
		})
	}
	_ = g.Wait()
}

func (s *Service) hydrateLocations(
	ctx context.Context,
	tgt *resolvedTarget,
	locs []internalcodeintel.SymbolLocation,
	defaultCommitID string,
	defaultRootTreeID string,
	currentFileLineMap *internalcodeintel.LineMap,
	previewCache map[string][]string,
) []*corev1.CodeIntelLocation {
	if len(locs) == 0 {
		return nil
	}
	out := make([]*corev1.CodeIntelLocation, 0, len(locs))
	for _, loc := range locs {
		if svckit.EnsureRepositoryPathInSlice(tgt.slice, loc.Path) != nil {
			continue
		}
		startLine := loc.StartLine
		endLine := loc.EndLine
		commitID := defaultCommitID
		treeID := defaultRootTreeID

		// When diff-mapping current file against an ancestor index, shift
		// locations inside the current file to current-file coordinates.
		if currentFileLineMap != nil && loc.Path == tgt.canonicalPath {
			if mappedStart, ok := currentFileLineMap.MapAncestorToCurrent(startLine); ok {
				startLine = mappedStart
				if endLine == loc.StartLine {
					endLine = mappedStart
				} else if mappedEnd, endOK := currentFileLineMap.MapAncestorToCurrent(endLine); endOK && mappedEnd >= mappedStart {
					endLine = mappedEnd
				}
				commitID = tgt.commitID
				treeID = tgt.rootTreeID
			}
		}

		preview := s.linePreview(ctx, treeID, commitID, loc.Path, startLine, previewCache)
		out = append(out, &corev1.CodeIntelLocation{
			Path:            loc.Path,
			StartLine:       startLine,
			StartCol:        loc.StartCol,
			EndLine:         endLine,
			EndCol:          loc.EndCol,
			LinePreview:     preview,
			EnclosingSymbol: loc.EnclosingSymbol,
			CommitId:        commitID,
		})
	}
	return out
}

func (s *Service) linePreview(
	ctx context.Context,
	rootTreeID, commitID, canonicalPath string,
	line int32,
	cache map[string][]string,
) string {
	if line < 1 {
		return ""
	}
	cacheKey := previewCacheKey(rootTreeID, commitID, canonicalPath)
	lines, ok := cache[cacheKey]
	if !ok {
		if len(cache) >= maxPreviewFiles {
			return ""
		}
		var data []byte
		var found bool
		if rootTreeID != "" {
			data, found = s.readFileAtTree(ctx, rootTreeID, canonicalPath)
		} else if commitID != "" {
			data, found = s.readFileAtCommit(ctx, commitID, canonicalPath)
		}
		if found {
			lines = strings.Split(string(data), "\n")
		}
		cache[cacheKey] = lines
	}
	if int(line) > len(lines) {
		return ""
	}
	snippet := strings.TrimSpace(strings.TrimRight(lines[line-1], "\r"))
	if len(snippet) > maxPreviewLen {
		snippet = snippet[:maxPreviewLen] + "…"
	}
	return snippet
}

func (s *Service) buildFallbackEnv(tgt *resolvedTarget) internalcodeintel.FallbackEnv {
	var included []string
	if tgt.slice != nil && tgt.slice.GetDefinition() != nil {
		included = tgt.slice.GetDefinition().GetIncludedPaths()
	}
	return internalcodeintel.FallbackEnv{
		ReadFile: func(ctx context.Context, canonicalPath string) ([]byte, bool) {
			if svckit.EnsureRepositoryPathInSlice(tgt.slice, canonicalPath) != nil {
				return nil, false
			}
			return s.readFileAtTarget(ctx, tgt.rootTreeID, tgt.commitID, canonicalPath)
		},
		ListDirFiles: func(ctx context.Context, dirPath string) ([]string, error) {
			if s.Repository == nil || tgt.rootTreeID == "" {
				return nil, nil
			}
			entries, err := s.Repository.ListDirectoryAtTree(ctx, tgt.rootTreeID, dirPath)
			if err != nil {
				return nil, err
			}
			var files []string
			for _, e := range entries {
				if e.Kind != "file" {
					continue
				}
				fp := e.Path
				if fp == "" {
					fp = path.Join(dirPath, e.Name)
				}
				if svckit.EnsureRepositoryPathInSlice(tgt.slice, fp) == nil {
					files = append(files, fp)
				}
			}
			return files, nil
		},
		QueryDeclarations: func(ctx context.Context, symbolName string, limit int) ([]codesearch.Symbol, error) {
			if s.Derived == nil || tgt.commitID == "" || len(included) == 0 {
				return nil, nil
			}
			res, err := s.Derived.QuerySymbols(ctx, derived.SymbolQueryOptions{
				CommitID:          tgt.commitID,
				PathPrefixes:      included,
				Query:             symbolName,
				MaxResults:        limit,
				MaxColdDeriveDirs: 64,
			})
			if err != nil || res == nil {
				return nil, err
			}
			return res.Symbols, nil
		},
		QueryReferences: func(ctx context.Context, symbolName string, limit int) ([]codesearch.Reference, error) {
			if s.Derived == nil || tgt.commitID == "" || len(included) == 0 {
				return nil, nil
			}
			res, err := s.Derived.FindReferences(ctx, derived.ReferenceQueryOptions{
				CommitID:          tgt.commitID,
				PathPrefixes:      included,
				Symbol:            symbolName,
				CaseSensitive:     true,
				MaxResults:        limit,
				MaxColdDeriveDirs: 64,
			})
			if err != nil || res == nil {
				return nil, err
			}
			return res.References, nil
		},
	}
}

func (s *Service) rootTreeForCommit(ctx context.Context, commitID string) string {
	if s.Repository == nil || strings.TrimSpace(commitID) == "" {
		return ""
	}
	cid := strings.TrimSpace(commitID)
	rt, err := s.caches().rootTrees.GetOrLoad(ctx, cid, cid, func(loadCtx context.Context) (string, time.Time, bool, error) {
		treeID, rerr := s.Repository.RootTreeForCommit(loadCtx, cid)
		if rerr != nil {
			return "", time.Time{}, false, rerr
		}
		treeID = strings.TrimSpace(treeID)
		return treeID, time.Time{}, treeID != "", nil
	})
	if err != nil {
		return ""
	}
	return rt
}

func (s *Service) lookupTreeFileAtTree(ctx context.Context, rootTreeID, canonicalPath string) cachedTreeFile {
	if s.Repository == nil || rootTreeID == "" || canonicalPath == "" {
		return cachedTreeFile{}
	}
	key := rootTreeID + "|" + canonicalPath
	res, err := s.caches().treeFiles.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (cachedTreeFile, time.Time, bool, error) {
		entry, gerr := s.Repository.GetFileAtTree(loadCtx, rootTreeID, canonicalPath)
		if gerr != nil {
			if errors.Is(gerr, storage.ErrNotFound) {
				return cachedTreeFile{}, time.Time{}, true, nil
			}
			return cachedTreeFile{}, time.Time{}, false, gerr
		}
		if entry == nil || entry.ContentHash == "" {
			return cachedTreeFile{}, time.Time{}, true, nil
		}
		return cachedTreeFile{
			contentHash: entry.ContentHash,
			size:        entry.Size,
			found:       true,
		}, time.Time{}, true, nil
	})
	if err != nil {
		return cachedTreeFile{}
	}
	return res
}

func (s *Service) readBlobByHash(ctx context.Context, contentHash string, size int64) ([]byte, bool) {
	if s.ObjectStore == nil || contentHash == "" || size > maxFileBytes {
		return nil, false
	}
	data, err := s.caches().blobs.GetOrLoad(ctx, contentHash, contentHash, func(loadCtx context.Context) ([]byte, time.Time, bool, error) {
		rc, gerr := s.ObjectStore.Get(loadCtx, objectstore.BlobKey(contentHash), 0, maxFileBytes+1)
		if gerr != nil {
			return nil, time.Time{}, false, gerr
		}
		defer rc.Close()
		raw, rerr := io.ReadAll(io.LimitReader(rc, maxFileBytes+1))
		if rerr != nil || len(raw) > maxFileBytes {
			return nil, time.Time{}, false, io.ErrUnexpectedEOF
		}
		cacheable := len(raw) <= maxCachedBlobBytes
		return raw, time.Time{}, cacheable, nil
	})
	if err != nil {
		return nil, false
	}
	return data, true
}

// loadAncestorAndCurrent checks whether canonicalPath has the identical content
// hash at indexedCommit and tgt (avoiding both blob reads and diff-mapping when
// untouched). When the file changed, it fetches ancestor and current bytes in
// parallel via the immutable blob cache.
func (s *Service) loadAncestorAndCurrent(
	ctx context.Context,
	indexedCommit string,
	tgt *resolvedTarget,
) (unchanged bool, ancBytes []byte, ancOK bool, currBytes []byte, currOK bool) {
	var (
		ancMeta  cachedTreeFile
		currMeta cachedTreeFile
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if ancTree := s.rootTreeForCommit(ctx, indexedCommit); ancTree != "" {
			ancMeta = s.lookupTreeFileAtTree(ctx, ancTree, tgt.canonicalPath)
		}
	}()
	go func() {
		defer wg.Done()
		currTree := tgt.rootTreeID
		if currTree == "" && tgt.commitID != "" {
			currTree = s.rootTreeForCommit(ctx, tgt.commitID)
		}
		if currTree != "" {
			currMeta = s.lookupTreeFileAtTree(ctx, currTree, tgt.canonicalPath)
		}
	}()
	wg.Wait()

	if !ancMeta.found || !currMeta.found {
		return false, nil, false, nil, false
	}
	if ancMeta.contentHash != "" && ancMeta.contentHash == currMeta.contentHash {
		return true, nil, false, nil, false
	}

	wg.Add(2)
	go func() {
		defer wg.Done()
		ancBytes, ancOK = s.readBlobByHash(ctx, ancMeta.contentHash, ancMeta.size)
	}()
	go func() {
		defer wg.Done()
		currBytes, currOK = s.readBlobByHash(ctx, currMeta.contentHash, currMeta.size)
	}()
	wg.Wait()
	return false, ancBytes, ancOK, currBytes, currOK
}

func (s *Service) readFileAtTarget(ctx context.Context, rootTreeID, commitID, canonicalPath string) ([]byte, bool) {
	if rootTreeID != "" {
		if data, ok := s.readFileAtTree(ctx, rootTreeID, canonicalPath); ok {
			return data, true
		}
	}
	if commitID != "" {
		return s.readFileAtCommit(ctx, commitID, canonicalPath)
	}
	return nil, false
}

func (s *Service) readFileAtCommit(ctx context.Context, commitID, canonicalPath string) ([]byte, bool) {
	if s.Repository == nil || commitID == "" {
		return nil, false
	}
	rt := s.rootTreeForCommit(ctx, commitID)
	if rt == "" {
		return nil, false
	}
	return s.readFileAtTree(ctx, rt, canonicalPath)
}

func (s *Service) readFileAtTree(ctx context.Context, rootTreeID, canonicalPath string) ([]byte, bool) {
	if s.Repository == nil || s.ObjectStore == nil || rootTreeID == "" {
		return nil, false
	}
	meta := s.lookupTreeFileAtTree(ctx, rootTreeID, canonicalPath)
	if !meta.found || meta.contentHash == "" {
		return nil, false
	}
	return s.readBlobByHash(ctx, meta.contentHash, meta.size)
}

func (s *Service) resolveIndexUsernames(ctx context.Context, indexes ...*corev1.CodeIntelIndex) {
	if s.Auth == nil || len(indexes) == 0 {
		return
	}
	ids := make([]string, 0, len(indexes))
	for _, idx := range indexes {
		if idx != nil && idx.UploadedBySubjectId != "" {
			ids = append(ids, idx.UploadedBySubjectId)
		}
	}
	if len(ids) == 0 {
		return
	}
	usernames, err := svckit.NewSubjectDirectory(s.Auth).Usernames(ctx, svckit.UniqueNonEmptyStrings(ids...)...)
	if err != nil {
		return
	}
	for _, idx := range indexes {
		if idx == nil {
			continue
		}
		if u := usernames[strings.TrimSpace(idx.UploadedBySubjectId)]; u != "" {
			idx.UploadedByUsername = u
		}
	}
}

func toProtoOccurrences(occs []internalcodeintel.FileOccurrence, precision string) []*corev1.CodeIntelOccurrence {
	out := make([]*corev1.CodeIntelOccurrence, 0, len(occs))
	for _, o := range occs {
		out = append(out, &corev1.CodeIntelOccurrence{
			StartLine:    o.StartLine,
			StartCol:     o.StartCol,
			EndLine:      o.EndLine,
			EndCol:       o.EndCol,
			Symbol:       o.Symbol,
			IsDefinition: o.IsDefinition(),
			Precision:    precision,
			SymbolRoles:  o.SymbolRoles,
		})
	}
	return out
}
