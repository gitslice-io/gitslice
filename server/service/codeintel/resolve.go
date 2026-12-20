package codeintel

import (
	"context"
	"path"
	"strings"
	"sync"

	"gitslice.io/gitslice/contracts/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/internal/derived"
	"gitslice.io/gitslice/server/internal/searchshard"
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

	// Overlay-first check for draft changesets and unindexed trees.
	overlays := s.findTreeOverlays(ctx, tgt)
	matchedOv, ovInFiles, ovInDeleted := pickOverlayForPath(overlays, tgt.canonicalPath)
	if ovInFiles && matchedOv != nil {
		shard := matchedOv.Files[tgt.canonicalPath]
		resp.Precision = precisionPrecise
		resp.IndexedCommitId = matchedOv.BaseCommitID
		if resp.IndexedCommitId == "" {
			resp.IndexedCommitId = tgt.commitID
		}
		resp.IndexerName = matchedOv.IndexerName
		resp.IndexerVersion = matchedOv.IndexerVersion
		resp.Occurrences = toProtoOccurrences(shard.Occurrences, precisionPrecise)
		return resp, nil
	}

	// Tier 2: exact SCIP match.
	if !ovInDeleted && tgt.scipRecord != nil && tgt.exactSCIP {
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

	// Tier 3: ancestor SCIP diff-mapping (with unchanged-blob fast path and
	// hybrid Tier-3 + Tier-1 merge on edited lines).
	if !ovInDeleted && tgt.scipRecord != nil && !tgt.exactSCIP {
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
				heur := internalcodeintel.ExtractHeuristicOccurrences(tgt.canonicalPath, currBytes)
				merged, preciseCount, _ := internalcodeintel.MergeHybridOccurrences(mapped, heur, lm)
				if len(merged) > 0 {
					if preciseCount > 0 {
						resp.Precision = precisionPreciseMapped
					} else {
						resp.Precision = precisionHeuristic
					}
					resp.IndexedCommitId = indexedCommit
					resp.IndexerName = tgt.scipRecord.Index.GetIndexerName()
					resp.IndexerVersion = tgt.scipRecord.Index.GetIndexerVersion()
					resp.Occurrences = toHybridProtoOccurrences(merged, mapped)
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

	// Overlay-first resolution for draft changesets and unindexed trees.
	overlays := s.findTreeOverlays(ctx, tgt)
	matchedOv, ovInFiles, ovInDeleted := pickOverlayForPath(overlays, tgt.canonicalPath)
	if ovInFiles && matchedOv != nil {
		fileShard := matchedOv.Files[tgt.canonicalPath]
		if occ, ok := internalcodeintel.FindOccurrenceAt(fileShard, req.GetLine(), req.GetCol()); ok {
			baseRec := s.resolveOverlayBaseRecord(ctx, tgt, matchedOv)
			var baseSym *internalcodeintel.SymbolRecord
			if baseRec != nil {
				baseSym, _ = s.shards().GetSymbol(ctx, baseRec.RootObjectKey, occ.Symbol)
			}
			indexedCommit := matchedOv.BaseCommitID
			if indexedCommit == "" && baseRec != nil && baseRec.Index != nil {
				indexedCommit = baseRec.Index.GetCommitId()
			}
			return s.buildOverlayResolveResponse(
				ctx,
				tgt,
				matchedOv,
				indexedCommit,
				occ,
				baseSym,
				overlays,
				refLimit,
			), nil
		}
	}

	// Tier 2: exact SCIP resolution.
	if !ovInDeleted && tgt.scipRecord != nil && tgt.exactSCIP {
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
					overlays,
					refLimit,
				), nil
			}
		}
	}

	// Tier 3: ancestor SCIP diff-mapped resolution (with unchanged-blob fast path).
	var preloadedCurr []byte
	var preloadedCurrOK bool
	if !ovInDeleted && tgt.scipRecord != nil && !tgt.exactSCIP {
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
						overlays,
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
							overlays,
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
	s.prefetchPreviews(ctx, tgt, tgt.commitID, tgt.rootTreeID, nil, nil, previewCache, res.Definitions, res.Implementations, res.References)
	return &corev1.ResolveSymbolResponse{
		Precision:       precisionHeuristic,
		Symbol:          res.Symbol,
		DisplayName:     res.DisplayName,
		Kind:            res.Kind,
		HoverMarkdown:   res.HoverMarkdown,
		Definitions:     s.hydrateLocations(ctx, tgt, res.Definitions, tgt.commitID, tgt.rootTreeID, nil, nil, previewCache),
		Implementations: s.hydrateLocations(ctx, tgt, res.Implementations, tgt.commitID, tgt.rootTreeID, nil, nil, previewCache),
		References:      s.hydrateLocations(ctx, tgt, res.References, tgt.commitID, tgt.rootTreeID, nil, nil, previewCache),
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
	overlays []*internalcodeintel.SCIPOverlay,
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

	resolvedSym, liveTreePaths, didProject := s.projectSymbolRecordAcrossFiles(
		ctx,
		tgt,
		indexedCommit,
		occ.Symbol,
		symRec,
		currentFileLineMap,
		overlays,
	)
	if resolvedSym != nil {
		if resolvedSym.DisplayName != "" {
			resp.DisplayName = resolvedSym.DisplayName
		}
		if resolvedSym.Kind != "" {
			resp.Kind = resolvedSym.Kind
		}
		resp.HoverMarkdown = resolvedSym.HoverMarkdown
		resp.TotalReferences = resolvedSym.TotalReferences

		refs := resolvedSym.References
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
		hydrateLineMap := currentFileLineMap
		if didProject {
			// Cross-file projection already shifted tgt.canonicalPath and all
			// other modified files to tgt.rootTreeID coordinates.
			hydrateLineMap = nil
		}
		s.prefetchPreviews(ctx, tgt, locCommit, locTree, hydrateLineMap, liveTreePaths, previewCache, resolvedSym.Definitions, resolvedSym.Implementations, refs)
		resp.Definitions = s.hydrateLocations(ctx, tgt, resolvedSym.Definitions, locCommit, locTree, hydrateLineMap, liveTreePaths, previewCache)
		resp.Implementations = s.hydrateLocations(ctx, tgt, resolvedSym.Implementations, locCommit, locTree, hydrateLineMap, liveTreePaths, previewCache)
		resp.References = s.hydrateLocations(ctx, tgt, refs, locCommit, locTree, hydrateLineMap, liveTreePaths, previewCache)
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
	liveTreePaths map[string]bool,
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
			if liveTreePaths[loc.Path] {
				commitID = tgt.commitID
				treeID = tgt.rootTreeID
			} else if currentFileLineMap != nil && loc.Path == tgt.canonicalPath {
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
	liveTreePaths map[string]bool,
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

		if liveTreePaths[loc.Path] {
			commitID = tgt.commitID
			treeID = tgt.rootTreeID
		} else if currentFileLineMap != nil && loc.Path == tgt.canonicalPath {
			// Fallback when cross-file tree diff was unavailable: shift
			// locations inside the current file to current-file coordinates.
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
	pathFilter := func(p string) bool {
		return svckit.EnsureRepositoryPathInSlice(tgt.slice, p) == nil
	}
	draftOverlay := &draftFallbackOverlay{svc: s, tgt: tgt}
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
			var (
				baseSyms   []codesearch.Symbol
				baseLoaded bool
			)
			if s.SearchIndex != nil && tgt.commitID != "" && len(included) > 0 {
				res, used, serr := s.SearchIndex.FindSymbolsAtCommit(ctx, tgt.commitID, searchshard.FindSymbolsRequest{
					Name:         symbolName,
					PathPrefixes: included,
					PathFilter:   pathFilter,
					MaxResults:   limit,
				})
				if serr == nil && used && res != nil {
					baseLoaded = true
					baseSyms = make([]codesearch.Symbol, 0, len(res.Symbols))
					for _, m := range res.Symbols {
						baseSyms = append(baseSyms, codesearch.Symbol{
							Name:      m.Name,
							Kind:      m.Kind,
							Path:      m.Path,
							Line:      m.Line,
							Signature: m.Signature,
						})
					}
				}
			}
			if !baseLoaded && s.Derived != nil && tgt.commitID != "" && len(included) > 0 {
				res, err := s.Derived.QuerySymbols(ctx, derived.SymbolQueryOptions{
					CommitID:          tgt.commitID,
					PathPrefixes:      included,
					Query:             symbolName,
					MaxResults:        limit,
					MaxColdDeriveDirs: 64,
				})
				if err == nil && res != nil {
					baseSyms = res.Symbols
				}
			}
			return draftOverlay.mergeDeclarations(ctx, baseSyms, symbolName, limit), nil
		},
		QueryReferences: func(ctx context.Context, symbolName string, limit int) ([]codesearch.Reference, error) {
			var (
				baseRefs   []codesearch.Reference
				baseLoaded bool
			)
			if s.SearchIndex != nil && tgt.commitID != "" && len(included) > 0 {
				res, used, serr := s.SearchIndex.FindReferencesAtCommit(ctx, tgt.commitID, searchshard.FindReferencesRequest{
					Symbol:        symbolName,
					CaseSensitive: true,
					PathPrefixes:  included,
					PathFilter:    pathFilter,
					MaxResults:    limit,
				})
				if serr == nil && used && res != nil {
					baseLoaded = true
					baseRefs = make([]codesearch.Reference, 0, len(res.References))
					for _, m := range res.References {
						baseRefs = append(baseRefs, codesearch.Reference{
							Name:   m.Name,
							Kind:   m.Kind,
							Path:   m.Path,
							Line:   m.Line,
							Column: m.Column,
							Target: m.Target,
						})
					}
				}
			}
			if !baseLoaded && s.Derived != nil && tgt.commitID != "" && len(included) > 0 {
				res, err := s.Derived.FindReferences(ctx, derived.ReferenceQueryOptions{
					CommitID:          tgt.commitID,
					PathPrefixes:      included,
					Symbol:            symbolName,
					CaseSensitive:     true,
					MaxResults:        limit,
					MaxColdDeriveDirs: 64,
				})
				if err == nil && res != nil {
					baseRefs = res.References
				}
			}
			return draftOverlay.mergeReferences(ctx, baseRefs, symbolName, limit), nil
		},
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

func toHybridProtoOccurrences(merged, mappedSCIP []internalcodeintel.FileOccurrence) []*corev1.CodeIntelOccurrence {
	type occKey struct {
		sl, sc, el, ec int32
		sym            string
		roles          int32
	}
	preciseSet := make(map[occKey]int, len(mappedSCIP))
	for _, o := range mappedSCIP {
		preciseSet[occKey{o.StartLine, o.StartCol, o.EndLine, o.EndCol, o.Symbol, o.SymbolRoles}]++
	}
	out := make([]*corev1.CodeIntelOccurrence, 0, len(merged))
	for _, o := range merged {
		k := occKey{o.StartLine, o.StartCol, o.EndLine, o.EndCol, o.Symbol, o.SymbolRoles}
		prec := precisionHeuristic
		if preciseSet[k] > 0 {
			preciseSet[k]--
			prec = precisionPreciseMapped
		}
		out = append(out, &corev1.CodeIntelOccurrence{
			StartLine:    o.StartLine,
			StartCol:     o.StartCol,
			EndLine:      o.EndLine,
			EndCol:       o.EndCol,
			Symbol:       o.Symbol,
			IsDefinition: o.IsDefinition(),
			Precision:    prec,
			SymbolRoles:  o.SymbolRoles,
		})
	}
	return out
}
