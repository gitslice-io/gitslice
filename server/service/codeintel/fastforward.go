package codeintel

import (
	"context"
	"log/slog"
	"path"
	"sort"
	"strings"

	"gitslice.io/gitslice/core/objectid"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	internalcodeintel "gitslice.io/gitslice/server/internal/codeintel"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
)

const fastForwardSubjectID = "system:codeintel-fastforward"

// FastForwardCommit advances eligible CAS SCIP indexes for covering slices onto
// commitID with zero CI execution:
//   - Case A: non-code, outside-subtree, or delete-only commits publish a new
//     CAS manifest via FastForwardManifest (~1-5ms).
//   - Case B: commits matching a pre-indexed draft SCIP overlay on the landed
//     root tree promote the overlay directly into an exact index via
//     CompileAndStoreSCIPDelta.
//
// Strictly best-effort and bounded so outbox draining never fails on missing
// slices or trees.
func (s *Service) FastForwardCommit(ctx context.Context, targetRef, commitID string) error {
	_ = targetRef
	if s == nil || s.Repository == nil || s.Slices == nil || s.CodeIntel == nil || s.ObjectStore == nil {
		return nil
	}
	commitID = strings.TrimSpace(commitID)
	if commitID == "" || ctx.Err() != nil {
		return nil
	}

	commit, err := s.Repository.GetCommit(ctx, commitID)
	if err != nil || commit == nil {
		return nil
	}
	changedPaths := commit.GetChangedPaths()
	if len(changedPaths) == 0 {
		return nil
	}
	newTree := strings.TrimSpace(commit.GetRootTreeId())
	if newTree == "" {
		newTree = s.rootTreeForCommit(ctx, commitID)
	}
	if newTree == "" {
		return nil
	}

	covering, err := s.Slices.CoveringIDsByPath(ctx, changedPaths)
	if err != nil || len(covering) == 0 {
		return nil
	}
	sliceSet := make(map[string]struct{}, len(covering))
	for _, ids := range covering {
		for _, id := range ids {
			if id = strings.TrimSpace(id); id != "" {
				sliceSet[id] = struct{}{}
			}
		}
	}
	sliceIDs := make([]string, 0, len(sliceSet))
	for id := range sliceSet {
		sliceIDs = append(sliceIDs, id)
	}
	sort.Strings(sliceIDs)
	if len(sliceIDs) > maxFastForwardSlicesPerCommit {
		sliceIDs = sliceIDs[:maxFastForwardSlicesPerCommit]
	}

	for _, sliceID := range sliceIDs {
		if ctx.Err() != nil {
			return nil
		}
		s.fastForwardSliceCommit(ctx, sliceID, commitID, newTree)
	}
	return nil
}

func (s *Service) fastForwardSliceCommit(ctx context.Context, sliceID, commitID, newTree string) {
	slice, err := s.Slices.Get(ctx, sliceID)
	if err != nil || slice == nil {
		return
	}
	allowPath := func(canonicalPath string) bool {
		return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
	}
	var included []string
	if slice.GetDefinition() != nil {
		included = slice.GetDefinition().GetIncludedPaths()
	}

	_ = s.withSliceCodeIntelLock(ctx, sliceID, func(lockCtx context.Context) error {
		if lockCtx.Err() != nil {
			return nil
		}
		recs, lerr := s.CodeIntel.ListCodeIntelIndexes(lockCtx, sliceID, "", 20)
		if lerr != nil || len(recs) == 0 {
			return nil
		}

		type indexKey struct {
			indexer string
			prefix  string
		}
		type newestIndex struct {
			rec      *storage.CodeIntelIndexRecord
			manifest *internalcodeintel.Manifest
		}
		seen := make(map[indexKey]struct{}, len(recs))
		candidates := make([]newestIndex, 0, len(recs))
		for _, rec := range recs {
			if rec == nil || rec.Index == nil || strings.TrimSpace(rec.RootObjectKey) == "" {
				continue
			}
			manifest, merr := s.shards().GetManifest(lockCtx, rec.RootObjectKey)
			if merr != nil || manifest == nil {
				continue
			}
			key := indexKey{
				indexer: strings.ToLower(strings.TrimSpace(rec.Index.GetIndexerName())),
				prefix:  internalcodeintel.NormalizeManifestPathPrefix(manifest.PathPrefix),
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			if strings.TrimSpace(rec.Index.GetCommitId()) == commitID || !manifest.IsSupported() {
				continue
			}
			candidates = append(candidates, newestIndex{rec: rec, manifest: manifest})
		}
		if len(candidates) == 0 {
			return nil
		}

		var (
			treeOverlaysLoaded bool
			treeOverlays       []*internalcodeintel.SCIPOverlay
		)
		loadOverlays := func() []*internalcodeintel.SCIPOverlay {
			if !treeOverlaysLoaded {
				treeOverlaysLoaded = true
				treeOverlays, _ = s.shards().ListOverlays(lockCtx, sliceID, newTree)
			}
			return treeOverlays
		}

		for _, cand := range candidates {
			if lockCtx.Err() != nil {
				return nil
			}
			baseCommitID := strings.TrimSpace(cand.rec.Index.GetCommitId())
			baseTree := s.rootTreeForCommit(lockCtx, baseCommitID)
			if baseTree == "" {
				continue
			}
			diff, ok := s.diffRootTrees(lockCtx, baseTree, newTree)
			if !ok || diff == nil || diff.capped {
				continue
			}

			// Collect deleted paths that were actually indexed in base manifest.
			var deletedPaths []string
			for p, ref := range cand.manifest.FileBlobs {
				if ref.Key != "" && diff.isRemoved(p) {
					deletedPaths = append(deletedPaths, p)
				}
			}
			sort.Strings(deletedPaths)

			// Collect changed/added files inside this index's subtree.
			var relevantChanged []string
			for p := range diff.changed {
				if !allowPath(p) || !pathInIndexSubtree(p, slice, cand.manifest.PathPrefix) {
					continue
				}
				// Skip non-code documentation/media assets that are not tracked in the index.
				if !cand.manifest.HasFilePath(p) && isNonCodeAssetPath(p) {
					continue
				}
				relevantChanged = append(relevantChanged, p)
			}
			sort.Strings(relevantChanged)

			compileOpts := internalcodeintel.CompileOptions{
				SliceIncludedPaths: included,
				PathPrefix:         cand.manifest.PathPrefix,
				IndexerName:        cand.rec.Index.GetIndexerName(),
				IndexerVersion:     cand.rec.Index.GetIndexerVersion(),
				AllowPath:          allowPath,
			}

			newIndexID, idErr := objectid.RandomID("ci")
			if idErr != nil {
				continue
			}
			newRootKey := internalcodeintel.RootObjectKey(sliceID, newIndexID)

			var compiled *internalcodeintel.CompileResult
			if len(relevantChanged) == 0 {
				// Case A: zero changed code files in subtree (non-code, other subproject, or delete-only commit).
				compiled, err = s.shards().FastForwardManifest(lockCtx, newRootKey, cand.rec.RootObjectKey, deletedPaths, compileOpts)
				if err != nil {
					slog.Warn("codeintel: fast-forward manifest failed", "slice_id", sliceID, "commit_id", commitID, "error", err)
					continue
				}
			} else {
				// Case B: promote a matching pre-indexed draft overlay on newTree.
				compiled, err = s.promoteOverlayForCommit(
					lockCtx,
					slice,
					newRootKey,
					cand.rec,
					cand.manifest,
					loadOverlays(),
					relevantChanged,
					deletedPaths,
					compileOpts,
				)
				if err != nil {
					slog.Warn("codeintel: promote draft overlay failed", "slice_id", sliceID, "commit_id", commitID, "error", err)
					continue
				}
				if compiled == nil {
					continue
				}
			}

			_, cerr := s.CodeIntel.CreateCodeIntelIndex(lockCtx, storage.CreateCodeIntelIndexInput{
				ID:                  newIndexID,
				SliceID:             sliceID,
				Slice:               slice.GetRef(),
				CommitID:            commitID,
				IndexerName:         compiled.IndexerName,
				IndexerVersion:      compiled.IndexerVersion,
				RootObjectKey:       newRootKey,
				DocumentCount:       compiled.DocumentCount,
				SymbolCount:         compiled.SymbolCount,
				OccurrenceCount:     compiled.OccurrenceCount,
				SizeBytes:           compiled.SizeBytes,
				UploadedBySubjectID: fastForwardSubjectID,
			})
			if cerr != nil {
				s.deleteIndexObjectsSafely(lockCtx, sliceID, []string{newRootKey})
				slog.Warn("codeintel: persist fast-forward index metadata failed", "slice_id", sliceID, "commit_id", commitID, "error", cerr)
				continue
			}
			s.pruneSupersededIndexesLocked(lockCtx, sliceID, compiled.IndexerName, compiled.PathPrefix)
			s.invalidateSliceIndexesCache(sliceID)
		}
		return nil
	})
}

func (s *Service) promoteOverlayForCommit(
	ctx context.Context,
	slice *corev1.Slice,
	newRootKey string,
	baseRec *storage.CodeIntelIndexRecord,
	baseManifest *internalcodeintel.Manifest,
	overlays []*internalcodeintel.SCIPOverlay,
	relevantChanged []string,
	deletedPaths []string,
	compileOpts internalcodeintel.CompileOptions,
) (*internalcodeintel.CompileResult, error) {
	ov := findPromotableOverlay(overlays, baseRec, baseManifest, relevantChanged)
	if ov == nil {
		return nil, nil
	}
	scipBytes := overlayToSCIPBytes(ov, slice)
	if len(scipBytes) == 0 {
		return nil, nil
	}
	mergedDeletes := mergeUniquePaths(deletedPaths, ov.DeletedPaths, ov.Files)
	return s.shards().CompileAndStoreSCIPDelta(ctx, newRootKey, baseRec.RootObjectKey, scipBytes, internalcodeintel.DeltaCompileOptions{
		CompileOptions: compileOpts,
		DeletedPaths:   mergedDeletes,
	})
}

func findPromotableOverlay(
	overlays []*internalcodeintel.SCIPOverlay,
	baseRec *storage.CodeIntelIndexRecord,
	baseManifest *internalcodeintel.Manifest,
	relevantChanged []string,
) *internalcodeintel.SCIPOverlay {
	if len(overlays) == 0 || baseRec == nil || baseRec.Index == nil || baseManifest == nil {
		return nil
	}
	wantIndexer := strings.ToLower(strings.TrimSpace(baseRec.Index.GetIndexerName()))
	wantPrefix := internalcodeintel.NormalizeManifestPathPrefix(baseManifest.PathPrefix)
	baseCommitID := strings.TrimSpace(baseRec.Index.GetCommitId())
	baseIndexID := strings.TrimSpace(baseRec.Index.GetId())

	var best *internalcodeintel.SCIPOverlay
	for _, ov := range overlays {
		if ov == nil {
			continue
		}
		if wantIndexer != "" && strings.ToLower(strings.TrimSpace(ov.IndexerName)) != wantIndexer {
			continue
		}
		if internalcodeintel.NormalizeManifestPathPrefix(ov.PathPrefix) != wantPrefix {
			continue
		}
		baseMatch := (ov.BaseCommitID != "" && ov.BaseCommitID == baseCommitID) ||
			(ov.BaseIndexID != "" && ov.BaseIndexID == baseIndexID)
		if !baseMatch {
			continue
		}
		coversAll := true
		for _, p := range relevantChanged {
			if fs, ok := ov.Files[p]; !ok || fs == nil {
				coversAll = false
				break
			}
		}
		if !coversAll {
			continue
		}
		if best == nil || ov.CreatedAtUnix > best.CreatedAtUnix {
			best = ov
		}
	}
	return best
}

func overlayToSCIPBytes(ov *internalcodeintel.SCIPOverlay, slice *corev1.Slice) []byte {
	if ov == nil || len(ov.Files) == 0 {
		return nil
	}
	var included []string
	if slice != nil && slice.GetDefinition() != nil {
		included = slice.GetDefinition().GetIncludedPaths()
	}

	// Map symbol definitions to their defining document path so SCIPDocument.Symbols
	// preserves DisplayName, Kind, HoverMarkdown, and EnclosingSymbol on promotion.
	docSymbols := make(map[string][]internalcodeintel.SCIPSymbolInfo, len(ov.Files))
	var externalSymbols []internalcodeintel.SCIPSymbolInfo

	symIDs := make([]string, 0, len(ov.Symbols))
	for symID := range ov.Symbols {
		symIDs = append(symIDs, symID)
	}
	sort.Strings(symIDs)
	for _, symID := range symIDs {
		rec := ov.Symbols[symID]
		if rec == nil {
			continue
		}
		info := internalcodeintel.SCIPSymbolInfo{
			Symbol:          symID,
			Kind:            scipKindFromName(rec.Kind),
			DisplayName:     rec.DisplayName,
			EnclosingSymbol: rec.EnclosingSymbol,
		}
		if rec.HoverMarkdown != "" {
			info.Documentation = []string{rec.HoverMarkdown}
		}
		attached := false
		for _, def := range rec.Definitions {
			if _, ok := ov.Files[def.Path]; ok {
				docSymbols[def.Path] = append(docSymbols[def.Path], info)
				attached = true
				break
			}
		}
		if !attached {
			externalSymbols = append(externalSymbols, info)
		}
	}

	filePaths := make([]string, 0, len(ov.Files))
	for p := range ov.Files {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	docs := make([]internalcodeintel.SCIPDocument, 0, len(filePaths))
	for _, p := range filePaths {
		fs := ov.Files[p]
		if fs == nil {
			continue
		}
		relPath := overlayCanonicalToRelativePath(p, ov.PathPrefix, included)
		if relPath == "" {
			continue
		}
		occs := make([]internalcodeintel.SCIPOccurrence, 0, len(fs.Occurrences))
		for _, o := range fs.Occurrences {
			sl := max(o.StartLine, 1)
			sc := max(o.StartCol, 1)
			el := max(o.EndLine, sl)
			ec := o.EndCol
			if ec < 1 {
				ec = sc
			}
			so := internalcodeintel.SCIPOccurrence{
				StartLine:   sl,
				StartCol:    sc,
				EndLine:     el,
				EndCol:      ec,
				Symbol:      o.Symbol,
				SymbolRoles: o.SymbolRoles,
			}
			if o.OverrideDoc != "" {
				so.OverrideDocumentation = []string{o.OverrideDoc}
			}
			occs = append(occs, so)
		}
		docs = append(docs, internalcodeintel.SCIPDocument{
			RelativePath: relPath,
			Language:     fs.Language,
			Occurrences:  occs,
			Symbols:      docSymbols[p],
		})
	}

	return internalcodeintel.EncodeSCIPIndex(&internalcodeintel.SCIPIndex{
		Metadata: internalcodeintel.SCIPMetadata{
			ToolName:    ov.IndexerName,
			ToolVersion: ov.IndexerVersion,
		},
		Documents:       docs,
		ExternalSymbols: externalSymbols,
	})
}

func overlayCanonicalToRelativePath(canonicalPath, pathPrefix string, included []string) string {
	prefix := internalcodeintel.NormalizeManifestPathPrefix(pathPrefix)
	if prefix == "" {
		return strings.TrimPrefix(canonicalPath, "/")
	}
	if strings.HasPrefix(prefix, "/") {
		base := strings.TrimSuffix(prefix, "/") + "/"
		if strings.HasPrefix(canonicalPath, base) {
			return strings.TrimPrefix(canonicalPath, base)
		}
		return ""
	}
	for _, inc := range included {
		root := path.Join(strings.TrimSuffix(strings.TrimSpace(inc), "/"), prefix) + "/"
		if strings.HasPrefix(canonicalPath, root) {
			return strings.TrimPrefix(canonicalPath, root)
		}
	}
	root := "/" + prefix + "/"
	if strings.HasPrefix(canonicalPath, root) {
		return strings.TrimPrefix(canonicalPath, root)
	}
	return ""
}

func mergeUniquePaths(a, b []string, replaced map[string]*internalcodeintel.FileShard) []string {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, p := range list {
			if p == "" {
				continue
			}
			if _, isReplaced := replaced[p]; isReplaced {
				continue
			}
			if _, dup := seen[p]; dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func pathInIndexSubtree(canonicalPath string, slice *corev1.Slice, manifestPathPrefix string) bool {
	prefix := internalcodeintel.NormalizeManifestPathPrefix(manifestPathPrefix)
	if prefix == "" {
		return true
	}
	if strings.HasPrefix(prefix, "/") {
		clean := strings.TrimSuffix(prefix, "/")
		return canonicalPath == clean || strings.HasPrefix(canonicalPath, clean+"/")
	}
	if slice != nil && slice.GetDefinition() != nil && len(slice.GetDefinition().GetIncludedPaths()) > 0 {
		for _, inc := range slice.GetDefinition().GetIncludedPaths() {
			if inc = strings.TrimSpace(inc); inc == "" {
				continue
			}
			root := path.Join(strings.TrimSuffix(inc, "/"), prefix)
			if canonicalPath == root || strings.HasPrefix(canonicalPath, root+"/") {
				return true
			}
		}
		return false
	}
	root := "/" + prefix
	return canonicalPath == root || strings.HasPrefix(canonicalPath, root+"/")
}

// isNonCodeAssetPath reports whether canonicalPath is unambiguously a non-code
// documentation or static asset file that cannot affect a SCIP compiler index.
// Fails closed (returns false) for all source, build, config, and unknown files.
func isNonCodeAssetPath(canonicalPath string) bool {
	base := strings.ToUpper(path.Base(canonicalPath))
	switch base {
	case "README", "LICENSE", "COPYING", "NOTICE", "CHANGELOG", "AUTHORS", "CODEOWNERS":
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".md", ".mdx", ".markdown", ".txt", ".rst", ".adoc",
		".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico",
		".pdf", ".mp4", ".mov", ".woff", ".woff2", ".ttf", ".eot", ".csv":
		return true
	default:
		return false
	}
}

var scipKindByName = map[string]int32{
	"class":       7,
	"constant":    8,
	"const":       8,
	"constructor": 9,
	"enum":        11,
	"field":       15,
	"function":    17,
	"interface":   21,
	"method":      26,
	"module":      29,
	"namespace":   30,
	"package":     35,
	"property":    41,
	"struct":      49,
	"trait":       53,
	"type":        54,
	"variable":    61,
}

func scipKindFromName(kind string) int32 {
	return scipKindByName[strings.ToLower(strings.TrimSpace(kind))]
}
