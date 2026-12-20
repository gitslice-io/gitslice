package codeintel

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// OverlayIngestOptions configures tree-scoped SCIP overlay ingestion for draft
// changesets or unindexed trees.
type OverlayIngestOptions struct {
	RootTreeID   string
	BaseIndexID  string
	BaseCommitID string
	DeletedPaths []string
}

// OverlayInfo summarizes an ingested SCIP overlay stored for a tree.
type OverlayInfo struct {
	SliceID         string
	RootTreeID      string
	BaseIndexID     string
	BaseCommitID    string
	IndexerName     string
	IndexerVersion  string
	PathPrefix      string
	DocumentCount   int32
	SymbolCount     int32
	OccurrenceCount int32
	SizeBytes       int64
}

// IngestSCIPOverlay compiles and stores a tree-scoped precise SCIP overlay for
// (slice, opts.RootTreeID), enforcing allowPath containment and same-slice
// base index isolation.
func (s *Service) IngestSCIPOverlay(
	ctx context.Context,
	slice *corev1.Slice,
	pathPrefix, indexerName, indexerVersion string,
	scipData []byte,
	opts OverlayIngestOptions,
	uploadedBySubjectID string,
	allowPath func(canonicalPath string) bool,
) (*OverlayInfo, error) {
	if s == nil || s.ObjectStore == nil {
		return nil, status.Error(codes.Unavailable, "code intelligence storage is not enabled on this server")
	}
	if slice == nil || strings.TrimSpace(slice.GetId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	rootTreeID := strings.TrimSpace(opts.RootTreeID)
	if rootTreeID == "" {
		return nil, status.Error(codes.InvalidArgument, "root_tree_id is required")
	}
	if len(scipData) == 0 && len(opts.DeletedPaths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "scip_data or delete_path is required")
	}
	if allowPath == nil {
		allowPath = func(canonicalPath string) bool {
			return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
		}
	}

	wantIndexer := strings.TrimSpace(indexerName)
	if wantIndexer == "" && len(scipData) > 0 {
		meta, err := internalcodeintel.PeekSCIPMetadata(scipData)
		if err != nil {
			return nil, mapCodeIntelCompileError(err)
		}
		wantIndexer = strings.TrimSpace(meta.ToolName)
	}

	baseIndexID := strings.TrimSpace(opts.BaseIndexID)
	baseCommitID := strings.TrimSpace(opts.BaseCommitID)
	if s.CodeIntel != nil {
		if baseIndexID != "" && !strings.EqualFold(baseIndexID, "latest") {
			// Explicit BaseIndexID must belong to this slice (never leak cross-slice indexes).
			baseRec, err := s.resolveBaseIndex(ctx, slice.GetId(), baseIndexID, "", wantIndexer, pathPrefix, allowPath)
			if err != nil {
				return nil, err
			}
			baseIndexID = baseRec.Index.GetId()
			if baseCommitID == "" {
				baseCommitID = strings.TrimSpace(baseRec.Index.GetCommitId())
			}
		} else if strings.EqualFold(baseIndexID, "latest") {
			if baseRec, err := s.resolveBaseIndex(ctx, slice.GetId(), "latest", baseCommitID, wantIndexer, pathPrefix, allowPath); err == nil && baseRec != nil {
				baseIndexID = baseRec.Index.GetId()
				if baseCommitID == "" {
					baseCommitID = strings.TrimSpace(baseRec.Index.GetCommitId())
				}
			} else {
				baseIndexID = ""
			}
		} else if baseCommitID != "" {
			if baseRec, err := s.resolveBaseIndex(ctx, slice.GetId(), "", baseCommitID, wantIndexer, pathPrefix, allowPath); err == nil && baseRec != nil {
				baseIndexID = baseRec.Index.GetId()
			}
		}
	}

	var included []string
	if slice.GetDefinition() != nil {
		included = slice.GetDefinition().GetIncludedPaths()
	}

	var (
		overlay   *internalcodeintel.SCIPOverlay
		sizeBytes int64
	)
	if err := s.withSliceCodeIntelLock(ctx, slice.GetId(), func(lockCtx context.Context) error {
		ov, sz, cerr := s.shards().CompileAndStoreOverlay(
			lockCtx,
			slice.GetId(),
			rootTreeID,
			baseIndexID,
			baseCommitID,
			scipData,
			internalcodeintel.DeltaCompileOptions{
				CompileOptions: internalcodeintel.CompileOptions{
					SliceIncludedPaths: included,
					PathPrefix:         pathPrefix,
					IndexerName:        indexerName,
					IndexerVersion:     indexerVersion,
					AllowPath:          allowPath,
				},
				DeletedPaths: opts.DeletedPaths,
			},
		)
		if cerr != nil {
			return mapCodeIntelCompileError(cerr)
		}
		overlay = ov
		sizeBytes = sz
		s.invalidateOverlayCache(slice.GetId(), rootTreeID)
		return nil
	}); err != nil {
		return nil, err
	}

	return &OverlayInfo{
		SliceID:         overlay.SliceID,
		RootTreeID:      overlay.RootTreeID,
		BaseIndexID:     overlay.BaseIndexID,
		BaseCommitID:    overlay.BaseCommitID,
		IndexerName:     overlay.IndexerName,
		IndexerVersion:  overlay.IndexerVersion,
		PathPrefix:      overlay.PathPrefix,
		DocumentCount:   overlay.DocumentCount,
		SymbolCount:     overlay.SymbolCount,
		OccurrenceCount: overlay.OccurrenceCount,
		SizeBytes:       sizeBytes,
	}, nil
}

// --- Overlay Caching & Lookup Helpers ---

func overlayCacheKey(sliceID, rootTreeID string) string {
	return strings.TrimSpace(sliceID) + "|" + strings.TrimSpace(rootTreeID)
}

func (s *Service) invalidateOverlayCache(sliceID, rootTreeID string) {
	if s == nil || s.cache == nil {
		return
	}
	if key := overlayCacheKey(sliceID, rootTreeID); key != "|" {
		s.cache.overlays.Delete(key)
	}
}

func (s *Service) listTreeOverlays(ctx context.Context, sliceID, rootTreeID string) []*internalcodeintel.SCIPOverlay {
	if s == nil || s.ObjectStore == nil {
		return nil
	}
	sliceID = strings.TrimSpace(sliceID)
	rootTreeID = strings.TrimSpace(rootTreeID)
	if sliceID == "" || rootTreeID == "" {
		return nil
	}
	key := overlayCacheKey(sliceID, rootTreeID)
	ovs, err := s.caches().overlays.GetOrLoad(ctx, key, key, func(loadCtx context.Context) ([]*internalcodeintel.SCIPOverlay, time.Time, bool, error) {
		listed, lerr := s.shards().ListOverlays(loadCtx, sliceID, rootTreeID)
		if lerr != nil {
			return nil, time.Time{}, false, lerr
		}
		return listed, time.Now().Add(overlayCacheTTL), true, nil
	})
	if err != nil {
		return nil
	}
	return ovs
}

func (s *Service) findTreeOverlays(ctx context.Context, tgt *resolvedTarget) []*internalcodeintel.SCIPOverlay {
	if s == nil || s.ObjectStore == nil || tgt == nil || tgt.slice == nil || tgt.rootTreeID == "" {
		return nil
	}
	if !tgt.isDraft && tgt.exactSCIP {
		return nil
	}
	var out []*internalcodeintel.SCIPOverlay
	primaryID := strings.TrimSpace(tgt.slice.GetId())
	if primaryID != "" {
		if ovs := s.listTreeOverlays(ctx, primaryID, tgt.rootTreeID); len(ovs) > 0 {
			out = append(out, ovs...)
		}
	}
	if tgt.scipRecord != nil {
		donorID := strings.TrimSpace(tgt.scipRecord.SliceID)
		if donorID != "" && donorID != primaryID {
			if ovs := s.listTreeOverlays(ctx, donorID, tgt.rootTreeID); len(ovs) > 0 {
				out = append(out, ovs...)
			}
		}
	}
	return out
}

func pickOverlayForPath(overlays []*internalcodeintel.SCIPOverlay, canonicalPath string) (matched *internalcodeintel.SCIPOverlay, inFiles bool, inDeleted bool) {
	if len(overlays) == 0 || canonicalPath == "" {
		return nil, false, false
	}
	bestTier := 0 // 2 = inFiles, 1 = inDeleted
	bestPrefixLen := -1
	var bestCreatedAt int64
	for _, ov := range overlays {
		if ov == nil {
			continue
		}
		tier := 0
		if fs, ok := ov.Files[canonicalPath]; ok && fs != nil {
			tier = 2
		} else {
			for _, dp := range ov.DeletedPaths {
				if dp == canonicalPath {
					tier = 1
					break
				}
			}
		}
		if tier == 0 {
			continue
		}
		pLen := len(ov.PathPrefix)
		if matched == nil ||
			tier > bestTier ||
			(tier == bestTier && pLen > bestPrefixLen) ||
			(tier == bestTier && pLen == bestPrefixLen && ov.CreatedAtUnix > bestCreatedAt) {
			matched = ov
			bestTier = tier
			bestPrefixLen = pLen
			bestCreatedAt = ov.CreatedAtUnix
		}
	}
	return matched, bestTier == 2, bestTier == 1
}

// resolveOverlayBaseRecord locates the base CodeIntelIndexRecord referenced by
// an overlay on the same slice when tgt.scipRecord was nil (for example, a
// brand-new file added in a draft changeset that did not exist in the base index).
func (s *Service) resolveOverlayBaseRecord(ctx context.Context, tgt *resolvedTarget, ov *internalcodeintel.SCIPOverlay) *storage.CodeIntelIndexRecord {
	if tgt != nil && tgt.scipRecord != nil {
		return tgt.scipRecord
	}
	if s == nil || s.CodeIntel == nil || tgt == nil || tgt.slice == nil || ov == nil {
		return nil
	}
	sliceID := strings.TrimSpace(tgt.slice.GetId())
	if ovSlice := strings.TrimSpace(ov.SliceID); ovSlice != "" && ovSlice == sliceID {
		if baseID := strings.TrimSpace(ov.BaseIndexID); baseID != "" {
			if rec, err := s.CodeIntel.GetCodeIntelIndex(ctx, baseID); err == nil && rec != nil && rec.SliceID == sliceID && strings.TrimSpace(rec.RootObjectKey) != "" {
				return rec
			}
		}
	}
	recent := s.listRecentIndexes(ctx, sliceID)
	wantIndexer := strings.ToLower(strings.TrimSpace(ov.IndexerName))
	wantPrefix := internalcodeintel.NormalizeManifestPathPrefix(ov.PathPrefix)
	wantCommit := strings.TrimSpace(ov.BaseCommitID)
	var fallback *storage.CodeIntelIndexRecord
	for _, rec := range recent {
		if rec == nil || rec.Index == nil || strings.TrimSpace(rec.RootObjectKey) == "" {
			continue
		}
		if wantIndexer != "" && strings.ToLower(strings.TrimSpace(rec.Index.GetIndexerName())) != wantIndexer {
			continue
		}
		if manifest, err := s.shards().GetManifest(ctx, rec.RootObjectKey); err == nil && manifest != nil {
			if internalcodeintel.NormalizeManifestPathPrefix(manifest.PathPrefix) != wantPrefix {
				continue
			}
		}
		if wantCommit != "" && strings.TrimSpace(rec.Index.GetCommitId()) == wantCommit {
			return rec
		}
		if fallback == nil {
			fallback = rec
		}
	}
	return fallback
}

func (s *Service) buildOverlayResolveResponse(
	ctx context.Context,
	tgt *resolvedTarget,
	matchedOv *internalcodeintel.SCIPOverlay,
	indexedCommit string,
	occ internalcodeintel.FileOccurrence,
	baseSym *internalcodeintel.SymbolRecord,
	overlays []*internalcodeintel.SCIPOverlay,
	refLimit int,
) *corev1.ResolveSymbolResponse {
	respCommit := indexedCommit
	if respCommit == "" {
		respCommit = tgt.commitID
	}
	resp := &corev1.ResolveSymbolResponse{
		Precision:       precisionPrecise,
		IndexedCommitId: respCommit,
		Symbol:          occ.Symbol,
		DisplayName:     internalcodeintel.SCIPDisplayName("", occ.Symbol),
		Kind:            internalcodeintel.SCIPKindName(0, occ.Symbol),
		IndexerName:     matchedOv.IndexerName,
		IndexerVersion:  matchedOv.IndexerVersion,
	}

	mergedSym, _, _ := s.projectSymbolRecordAcrossFiles(ctx, tgt, indexedCommit, occ.Symbol, baseSym, nil, overlays)
	if mergedSym != nil {
		if mergedSym.DisplayName != "" {
			resp.DisplayName = mergedSym.DisplayName
		}
		if mergedSym.Kind != "" {
			resp.Kind = mergedSym.Kind
		}
		resp.HoverMarkdown = mergedSym.HoverMarkdown
		resp.TotalReferences = mergedSym.TotalReferences

		refs := mergedSym.References
		if len(refs) > refLimit {
			refs = refs[:refLimit]
		}
		previewCache := make(map[string][]string)
		locCommit := tgt.commitID
		locTree := tgt.rootTreeID
		s.prefetchPreviews(ctx, tgt, locCommit, locTree, nil, nil, previewCache, mergedSym.Definitions, mergedSym.Implementations, refs)
		resp.Definitions = s.hydrateLocations(ctx, tgt, mergedSym.Definitions, locCommit, locTree, nil, nil, previewCache)
		resp.Implementations = s.hydrateLocations(ctx, tgt, mergedSym.Implementations, locCommit, locTree, nil, nil, previewCache)
		resp.References = s.hydrateLocations(ctx, tgt, refs, locCommit, locTree, nil, nil, previewCache)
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

// --- Cross-File Tree Diff & LineMap Projection ---

type cachedTreeDiff struct {
	changed map[string]storage.TreeEntry
	removed map[string]struct{}
	capped  bool
}

func (d *cachedTreeDiff) isRemoved(canonicalPath string) bool {
	if d == nil || len(d.removed) == 0 || canonicalPath == "" {
		return false
	}
	cur := canonicalPath
	for cur != "" && cur != "/" {
		if _, ok := d.removed[cur]; ok {
			return true
		}
		idx := strings.LastIndexByte(cur, '/')
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
	}
	return false
}

func (s *Service) diffRootTrees(ctx context.Context, oldRootTreeID, newRootTreeID string) (*cachedTreeDiff, bool) {
	if s == nil || s.Repository == nil {
		return nil, false
	}
	oldRootTreeID = strings.TrimSpace(oldRootTreeID)
	newRootTreeID = strings.TrimSpace(newRootTreeID)
	if oldRootTreeID == "" || newRootTreeID == "" {
		return nil, false
	}
	if oldRootTreeID == newRootTreeID {
		return &cachedTreeDiff{}, true
	}
	key := oldRootTreeID + "|" + newRootTreeID
	diff, err := s.caches().treeDiffs.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*cachedTreeDiff, time.Time, bool, error) {
		changedEntries, removedPaths, derr := s.Repository.DiffTreeAtTree(loadCtx, oldRootTreeID, newRootTreeID, "/")
		if derr != nil {
			return nil, time.Time{}, false, derr
		}
		res := &cachedTreeDiff{
			changed: make(map[string]storage.TreeEntry, min(len(changedEntries), maxCrossFileDiffPaths)),
			removed: make(map[string]struct{}, min(len(removedPaths), maxCrossFileDiffPaths)),
		}
		count := 0
		for _, entry := range changedEntries {
			if entry.Kind == "directory" {
				continue
			}
			p, perr := paths.Canonical(entry.Path)
			if perr != nil || p == "" || p == "/" {
				continue
			}
			if count >= maxCrossFileDiffPaths {
				res.capped = true
				break
			}
			entry.Path = p
			res.changed[p] = entry
			count++
		}
		for _, rawRem := range removedPaths {
			p, perr := paths.Canonical(rawRem)
			if perr != nil || p == "" || p == "/" {
				continue
			}
			if count >= maxCrossFileDiffPaths {
				res.capped = true
				break
			}
			res.removed[p] = struct{}{}
			count++
		}
		return res, time.Time{}, true, nil
	})
	if err != nil || diff == nil {
		return nil, false
	}
	return diff, true
}

func (s *Service) cachedLineMap(ctx context.Context, oldHash string, oldSize int64, newHash string, newSize int64) *internalcodeintel.LineMap {
	if s == nil || s.ObjectStore == nil || oldHash == "" || newHash == "" || oldHash == newHash {
		return nil
	}
	key := oldHash + "|" + newHash
	lm, err := s.caches().lineMaps.GetOrLoad(ctx, key, key, func(loadCtx context.Context) (*internalcodeintel.LineMap, time.Time, bool, error) {
		var (
			oldBytes, newBytes []byte
			oldOK, newOK       bool
			wg                 sync.WaitGroup
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			oldBytes, oldOK = s.readBlobByHash(loadCtx, oldHash, oldSize)
		}()
		go func() {
			defer wg.Done()
			newBytes, newOK = s.readBlobByHash(loadCtx, newHash, newSize)
		}()
		wg.Wait()
		if !oldOK || !newOK {
			return nil, time.Time{}, false, storage.ErrNotFound
		}
		return internalcodeintel.ComputeLineMap(oldBytes, newBytes), time.Time{}, true, nil
	})
	if err != nil {
		return nil
	}
	return lm
}

// projectSymbolRecordAcrossFiles shifts base SCIP locations across modified
// files, drops locations in deleted files, and merges any active tree overlays
// without mutating cached SymbolRecords.
func (s *Service) projectSymbolRecordAcrossFiles(
	ctx context.Context,
	tgt *resolvedTarget,
	indexedCommit string,
	symbol string,
	symRec *internalcodeintel.SymbolRecord,
	currentFileLineMap *internalcodeintel.LineMap,
	overlays []*internalcodeintel.SCIPOverlay,
) (projected *internalcodeintel.SymbolRecord, liveTreePaths map[string]bool, didProject bool) {
	liveTreePaths = make(map[string]bool)
	overlayAffected := make(map[string]struct{})
	for _, ov := range overlays {
		if ov == nil {
			continue
		}
		for p := range ov.Files {
			overlayAffected[p] = struct{}{}
			liveTreePaths[p] = true
		}
		for _, p := range ov.DeletedPaths {
			overlayAffected[p] = struct{}{}
		}
	}

	cur := symRec
	if cur != nil && tgt != nil && !tgt.exactSCIP && indexedCommit != "" && tgt.rootTreeID != "" {
		ancRootTree := s.rootTreeForCommit(ctx, indexedCommit)
		if ancRootTree != "" && ancRootTree != tgt.rootTreeID {
			if diff, ok := s.diffRootTrees(ctx, ancRootTree, tgt.rootTreeID); ok {
				loader := func(canonicalPath string) (*internalcodeintel.LineMap, bool, bool) {
					if svckit.EnsureRepositoryPathInSlice(tgt.slice, canonicalPath) != nil {
						return nil, true, false
					}
					// Skip blob/diff work for files replaced or deleted by an overlay;
					// MergeOverlaySymbol will prune them cleanly below.
					if _, handled := overlayAffected[canonicalPath]; handled {
						return nil, false, true
					}
					if canonicalPath == tgt.canonicalPath && currentFileLineMap != nil {
						liveTreePaths[canonicalPath] = true
						return currentFileLineMap, false, false
					}
					if diff.isRemoved(canonicalPath) {
						return nil, true, false
					}
					entry, isChanged := diff.changed[canonicalPath]
					if !isChanged {
						return nil, false, true
					}
					ancMeta := s.lookupTreeFileAtTree(ctx, ancRootTree, canonicalPath)
					if !ancMeta.found || ancMeta.contentHash == "" || ancMeta.contentHash == entry.ContentHash {
						return nil, false, true
					}
					lm := s.cachedLineMap(ctx, ancMeta.contentHash, ancMeta.size, entry.ContentHash, entry.Size)
					if lm == nil {
						return nil, false, true
					}
					liveTreePaths[canonicalPath] = true
					return lm, false, false
				}

				cp := *cur
				cp.Definitions = internalcodeintel.ProjectLocationsAcrossFiles(cur.Definitions, loader)
				cp.Implementations = internalcodeintel.ProjectLocationsAcrossFiles(cur.Implementations, loader)
				origRefsLen := len(cur.References)
				cp.References = internalcodeintel.ProjectLocationsAcrossFiles(cur.References, loader)
				if dropped := origRefsLen - len(cp.References); dropped > 0 && cp.TotalReferences > 0 {
					cp.TotalReferences -= int32(dropped)
					if cp.TotalReferences < int32(len(cp.References)) {
						cp.TotalReferences = int32(len(cp.References))
					}
				}
				cur = &cp
				didProject = true
			}
		}
	}

	if len(overlays) > 0 {
		ordered := make([]*internalcodeintel.SCIPOverlay, 0, len(overlays))
		for _, ov := range overlays {
			if ov != nil {
				ordered = append(ordered, ov)
			}
		}
		sort.Slice(ordered, func(i, j int) bool {
			return ordered[i].CreatedAtUnix < ordered[j].CreatedAtUnix
		})
		for _, ov := range ordered {
			cur = internalcodeintel.MergeOverlaySymbol(cur, ov, symbol)
		}
	}

	return cur, liveTreePaths, didProject
}

// --- Draft-Aware Tier-1 Fallback Helpers ---

type draftFileAnalysis struct {
	path     string
	analysis codesearch.FileAnalysis
}

type draftFallbackOverlay struct {
	svc  *Service
	tgt  *resolvedTarget
	once sync.Once
	diff *cachedTreeDiff
	docs []draftFileAnalysis
}

func (d *draftFallbackOverlay) load(ctx context.Context) {
	d.once.Do(func() {
		if d.svc == nil || d.tgt == nil || !d.tgt.isDraft || d.tgt.rootTreeID == "" || d.svc.Repository == nil {
			return
		}
		baseTree := d.svc.rootTreeForCommit(ctx, d.tgt.commitID)
		if baseTree == "" || baseTree == d.tgt.rootTreeID {
			return
		}
		diff, ok := d.svc.diffRootTrees(ctx, baseTree, d.tgt.rootTreeID)
		if !ok || diff == nil {
			return
		}
		d.diff = diff

		changedPaths := make([]string, 0, len(diff.changed))
		for p := range diff.changed {
			if !codesearch.SupportsSymbols(p) {
				continue
			}
			if svckit.EnsureRepositoryPathInSlice(d.tgt.slice, p) != nil {
				continue
			}
			changedPaths = append(changedPaths, p)
		}
		sort.Strings(changedPaths)
		if len(changedPaths) > maxDraftFallbackFiles {
			changedPaths = changedPaths[:maxDraftFallbackFiles]
		}
		d.docs = make([]draftFileAnalysis, 0, len(changedPaths))
		for _, p := range changedPaths {
			entry := diff.changed[p]
			var (
				data []byte
				ok   bool
			)
			if entry.ContentHash != "" {
				data, ok = d.svc.readBlobByHash(ctx, entry.ContentHash, entry.Size)
			} else {
				data, ok = d.svc.readFileAtTree(ctx, d.tgt.rootTreeID, p)
			}
			if !ok || len(data) == 0 {
				continue
			}
			d.docs = append(d.docs, draftFileAnalysis{
				path:     p,
				analysis: codesearch.AnalyzeFile(p, data),
			})
		}
	})
}

func (d *draftFallbackOverlay) mergeDeclarations(ctx context.Context, base []codesearch.Symbol, symbolName string, limit int) []codesearch.Symbol {
	d.load(ctx)
	if d.diff == nil {
		return base
	}
	out := make([]codesearch.Symbol, 0, len(base)+8)
	for _, doc := range d.docs {
		for _, sym := range doc.analysis.Symbols {
			if !strings.EqualFold(sym.Name, symbolName) {
				continue
			}
			if sym.Path == "" {
				sym.Path = doc.path
			}
			out = append(out, sym)
			if limit > 0 && len(out) >= limit {
				return out
			}
		}
	}
	for _, sym := range base {
		if _, modified := d.diff.changed[sym.Path]; modified || d.diff.isRemoved(sym.Path) {
			continue
		}
		out = append(out, sym)
		if limit > 0 && len(out) >= limit {
			return out
		}
	}
	return out
}

func (d *draftFallbackOverlay) mergeReferences(ctx context.Context, base []codesearch.Reference, symbolName string, limit int) []codesearch.Reference {
	d.load(ctx)
	if d.diff == nil {
		return base
	}
	out := make([]codesearch.Reference, 0, len(base)+16)
	for _, doc := range d.docs {
		for _, ref := range doc.analysis.References {
			if ref.Name != symbolName {
				continue
			}
			if ref.Path == "" {
				ref.Path = doc.path
			}
			out = append(out, ref)
			if limit > 0 && len(out) >= limit {
				return out
			}
		}
	}
	for _, ref := range base {
		if _, modified := d.diff.changed[ref.Path]; modified || d.diff.isRemoved(ref.Path) {
			continue
		}
		out = append(out, ref)
		if limit > 0 && len(out) >= limit {
			return out
		}
	}
	return out
}
