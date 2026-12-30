package codeintel

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/contracts/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
)

type analyzedFileResult struct {
	summary   *corev1.ImpactFileSummary
	delta     internalcodeintel.FileImpactDelta
	scipRec   *storage.CodeIntelIndexRecord
	exactSCIP bool
	oldBytes  []byte
	oldHash   string
	baseShard *internalcodeintel.FileShard
	ancLineLM *internalcodeintel.LineMap
	ancCommit string
}

// AnalyzeChangesetImpact computes language-agnostic semantic impact for a
// changeset patchset with strict per-request authorization, explicit read
// states, unambiguous SCIP declaration matching, bounded work budgets, and
// opt-in same-slice open-changeset reference overlap warnings.
func (s *Service) AnalyzeChangesetImpact(ctx context.Context, req *corev1.AnalyzeChangesetImpactRequest) (*corev1.AnalyzeChangesetImpactResponse, error) {
	tgt, err := s.resolveImpactTarget(ctx, req)
	if err != nil {
		return nil, err
	}

	maxSymbols := int(req.GetMaxChangedSymbols())
	if maxSymbols <= 0 {
		maxSymbols = defaultImpactMaxSymbols
	}
	if maxSymbols > maxImpactMaxSymbols {
		maxSymbols = maxImpactMaxSymbols
	}
	maxRefsPerSym := int(req.GetMaxReferencesPerSymbol())
	if maxRefsPerSym <= 0 {
		maxRefsPerSym = defaultImpactMaxRefsPerSym
	}
	if maxRefsPerSym > maxImpactMaxRefsPerSym {
		maxRefsPerSym = maxImpactMaxRefsPerSym
	}

	selectedPaths, filesTruncated := prioritizeImpactPaths(tgt.allChangedPaths)
	budget := newImpactBudget()

	// Step 1: Bounded concurrent file delta extraction + same-slice verified SCIP shard lookup.
	fileResults := make([]analyzedFileResult, len(selectedPaths))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxImpactConcurrency)

	for i, p := range selectedPaths {
		i, p := i, p
		g.Go(func() error {
			oldState, oldHash, oldBytes := s.readFileWithState(gctx, tgt.baseTreeID, p, budget)
			newState, _, newBytes := s.readFileWithState(gctx, tgt.resultTreeID, p, budget)
			delta := internalcodeintel.AnalyzeFileDelta(p, oldState, oldBytes, newState, newBytes)

			fr := analyzedFileResult{
				delta:    delta,
				oldBytes: oldBytes,
				oldHash:  oldHash,
				summary: &corev1.ImpactFileSummary{
					Path:                 delta.Path,
					EditKind:             delta.EditKind,
					ImpactKind:           delta.ImpactKind,
					Language:             delta.Language,
					ChangedSymbolCount:   int32(len(delta.ChangedDeclarations)),
					PublicApiChangeCount: int32(delta.PublicAPIChangeCount),
					Limitation:           delta.Limitation,
				},
			}

			// Look up same-slice exact or verified-ancestor SCIP shard for analyzed code files.
			if isAnalyzedCodeFile(delta.ImpactKind) {
				rec, exact := s.selectSameSliceVerifiedIndex(gctx, tgt, p)
				if rec != nil {
					if shard, serr := s.shards().GetFileShard(gctx, rec.RootObjectKey, p); serr == nil && shard != nil {
						ancCommit := strings.TrimSpace(rec.Index.GetCommitId())
						if exact {
							fr.scipRec = rec
							fr.exactSCIP = true
							fr.baseShard = shard
							fr.ancCommit = ancCommit
							fr.summary.Precision = precisionPrecise
						} else if oldState == internalcodeintel.FileStatePresent && ancCommit != "" {
							// For verified ancestor SCIP, verify whether the base file matches the
							// ancestor blob or compute an explicit line map from ancestor -> base.
							ancTree := s.rootTreeForCommit(gctx, ancCommit)
							if ancTree != "" {
								ancMeta := s.lookupTreeFileAtTree(gctx, ancTree, p)
								if ancMeta.found && ancMeta.contentHash != "" {
									if ancMeta.contentHash == oldHash {
										fr.scipRec = rec
										fr.baseShard = shard
										fr.ancCommit = ancCommit
										fr.summary.Precision = precisionPreciseMapped
									} else if ancBytes, ok := s.readBlobByHashStrict(gctx, ancMeta.contentHash, ancMeta.size); ok {
										fr.scipRec = rec
										fr.baseShard = shard
										fr.ancCommit = ancCommit
										fr.ancLineLM = internalcodeintel.ComputeLineMap(ancBytes, oldBytes)
										fr.summary.Precision = precisionPreciseMapped
									}
								}
							}
						}
					}
				}
				if fr.summary.Precision == "" {
					fr.summary.Precision = precisionHeuristic
				}
			}

			fileResults[i] = fr
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, svckit.GRPCError(err)
	}

	// Step 2: Aggregate file coverage, indexers, and candidate changed symbols.
	coverage := &corev1.ImpactCoverage{
		TotalChangedFiles: int32(len(tgt.allChangedPaths)),
		FilesTruncated:    filesTruncated,
	}
	indexerSet := make(map[string]struct{})
	limitationsSet := make(map[string]struct{})
	addLimitation := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg != "" {
			limitationsSet[msg] = struct{}{}
		}
	}
	if filesTruncated {
		addLimitation(fmt.Sprintf("analyzed %d of %d changed files (file budget cap)", len(selectedPaths), len(tgt.allChangedPaths)))
	}

	var (
		fileSummaries     = make([]*corev1.ImpactFileSummary, 0, len(fileResults))
		pubAPIFiles       int32
		implOnlyFiles     int32
		totalChangedSyms  int32
		pubAPIChangeCount int32
	)

	type candidateSym struct {
		fileIdx int
		decl    internalcodeintel.ChangedDeclaration
		scipSym string
		prec    string
	}
	var candidates []candidateSym

	for fi := range fileResults {
		fr := &fileResults[fi]
		fileSummaries = append(fileSummaries, fr.summary)
		switch fr.delta.ImpactKind {
		case internalcodeintel.FileImpactPublicAPIChanged:
			coverage.AnalyzedCodeFiles++
			pubAPIFiles++
		case internalcodeintel.FileImpactImplementationOnly:
			coverage.AnalyzedCodeFiles++
			implOnlyFiles++
		case internalcodeintel.FileImpactNoSemanticChange:
			coverage.AnalyzedCodeFiles++
		case internalcodeintel.FileImpactConfigOrBuild:
			coverage.ConfigFiles++
		case internalcodeintel.FileImpactNonCode:
			coverage.NonCodeFiles++
		case internalcodeintel.FileImpactUnknown:
			coverage.UnknownFiles++
			if fr.delta.Limitation != "" {
				addLimitation(fr.delta.Limitation)
			}
		case internalcodeintel.FileImpactSkipped:
			coverage.SkippedFiles++
			if fr.delta.Limitation != "" {
				addLimitation(fr.delta.Limitation)
			}
		}

		if isAnalyzedCodeFile(fr.delta.ImpactKind) {
			switch fr.summary.Precision {
			case precisionPrecise:
				coverage.ExactIndexedFiles++
			case precisionPreciseMapped:
				coverage.MappedIndexedFiles++
			default:
				coverage.HeuristicFiles++
			}
			if fr.scipRec != nil && fr.scipRec.Index != nil {
				if name := strings.TrimSpace(fr.scipRec.Index.GetIndexerName()); name != "" {
					indexerSet[name] = struct{}{}
				}
			}
		}

		for _, decl := range fr.delta.ChangedDeclarations {
			totalChangedSyms++
			if internalcodeintel.IsPublicOrRestricted(decl.Visibility) && decl.ChangeKind != internalcodeintel.ChangeImplementationChanged {
				pubAPIChangeCount++
			}
			var (
				scipSym string
				prec    string
			)
			// Match base declarations unambiguously against exact/verified-ancestor SCIP shard.
			if fr.baseShard != nil && decl.ChangeKind != internalcodeintel.ChangeAdded && decl.OldLine >= 1 {
				lookupRange := decl.OldNameRange
				canMatch := true
				if fr.ancLineLM != nil {
					if ancLine, ok := fr.ancLineLM.MapCurrentToAncestor(lookupRange.StartLine); ok {
						lookupRange.StartLine = ancLine
						lookupRange.EndLine = ancLine
					} else {
						canMatch = false
					}
				}
				if canMatch {
					if matched, ok := internalcodeintel.MatchDeclarationToSCIP(fr.baseShard, lookupRange, decl.Name); ok {
						scipSym = matched
						prec = fr.summary.Precision
					}
				}
			}
			candidates = append(candidates, candidateSym{
				fileIdx: fi,
				decl:    decl,
				scipSym: scipSym,
				prec:    prec,
			})
		}
	}

	// Deterministic pre-ranking before bounded reference lookups so budget consumption is deterministic.
	sort.Slice(candidates, func(i, j int) bool {
		ri := internalcodeintel.ChangeKindRank(candidates[i].decl.ChangeKind, candidates[i].decl.Visibility)
		rj := internalcodeintel.ChangeKindRank(candidates[j].decl.ChangeKind, candidates[j].decl.Visibility)
		if ri != rj {
			return ri < rj
		}
		if candidates[i].decl.Path != candidates[j].decl.Path {
			return candidates[i].decl.Path < candidates[j].decl.Path
		}
		li := candidates[i].decl.NewLine
		if li == 0 {
			li = candidates[i].decl.OldLine
		}
		lj := candidates[j].decl.NewLine
		if lj == 0 {
			lj = candidates[j].decl.OldLine
		}
		if li != lj {
			return li < lj
		}
		if candidates[i].decl.Name != candidates[j].decl.Name {
			return candidates[i].decl.Name < candidates[j].decl.Name
		}
		return candidates[i].decl.Kind < candidates[j].decl.Kind
	})

	symbolsTruncated := false
	if len(candidates) > maxSymbols {
		candidates = candidates[:maxSymbols]
		symbolsTruncated = true
	}

	// Step 3: Resolve authorized references & implementations per candidate symbol.
	var (
		changedSymbols     = make([]*corev1.ImpactChangedSymbol, 0, len(candidates))
		symRefsForPeers    = make([]analyzedSymbolRefs, 0, len(candidates))
		dirInputs          []internalcodeintel.DirectoryRollupInput
		totalExtRefs       int32
		heuristicLookups   int
		anyRefCapReached   bool
		previewPathsNeeded = make(map[string]struct{})
		symbolCache        = make(map[string]*internalcodeintel.SymbolRecord)
	)

	for _, cand := range candidates {
		fr := &fileResults[cand.fileIdx]
		protoSym := &corev1.ImpactChangedSymbol{
			Name:         cand.decl.Name,
			Kind:         cand.decl.Kind,
			Path:         cand.decl.Path,
			NewLine:      cand.decl.NewLine,
			OldLine:      cand.decl.OldLine,
			Receiver:     cand.decl.Receiver,
			Visibility:   cand.decl.Visibility,
			ChangeKind:   cand.decl.ChangeKind,
			OldSignature: cand.decl.OldSignature,
			NewSignature: cand.decl.NewSignature,
			ScipSymbol:   cand.scipSym,
			Precision:    cand.prec,
		}

		var (
			authRefs  []internalcodeintel.SymbolLocation
			authImpls []internalcodeintel.SymbolLocation
			refPrec   = cand.prec
			refCommit = fr.ancCommit
			refsTrunc bool
			implTrunc bool
		)

		// SCIP reference resolution (strictly same-slice, path-filtered BEFORE counting/ranking).
		if cand.scipSym != "" && fr.scipRec != nil {
			protoSym.IndexedCommitId = fr.ancCommit
			bucketID := internalcodeintel.SymbolBucketIndex(cand.scipSym)
			cacheKey := fr.scipRec.RootObjectKey + "|" + cand.scipSym
			symRec, cached := symbolCache[cacheKey]
			if !cached {
				if budget.tryReserveBucket(fr.scipRec.RootObjectKey, bucketID) {
					loaded, serr := s.shards().GetSymbol(ctx, fr.scipRec.RootObjectKey, cand.scipSym)
					if serr == nil {
						symRec = loaded
					}
					symbolCache[cacheKey] = symRec
				}
			}
			if symRec != nil {
				if int(symRec.TotalReferences) > len(symRec.References) || len(symRec.References) >= internalcodeintel.MaxStoredReferencesPerSymbol {
					refsTrunc = true
					anyRefCapReached = true
				}
				if len(symRec.Implementations) >= internalcodeintel.MaxStoredDefsPerSymbol {
					implTrunc = true
				}
				for _, loc := range symRec.References {
					if loc.Path == "" || svckit.EnsureRepositoryPathInSlice(tgt.slice, loc.Path) != nil {
						continue
					}
					authRefs = append(authRefs, loc)
				}
				for _, loc := range symRec.Implementations {
					if loc.Path == "" || svckit.EnsureRepositoryPathInSlice(tgt.slice, loc.Path) != nil {
						continue
					}
					authImpls = append(authImpls, loc)
				}
			}
		} else if cand.decl.ChangeKind != internalcodeintel.ChangeAdded &&
			cand.decl.ChangeKind != internalcodeintel.ChangeImplementationChanged &&
			internalcodeintel.IsPublicOrRestricted(cand.decl.Visibility) &&
			s.SearchIndex != nil &&
			tgt.baseCommitID != "" &&
			heuristicLookups < maxImpactHeuristicLookups {
			// Bounded Tier-1 heuristic fallback via commit-exact searchshard.
			heuristicLookups++
			included := tgt.slice.GetDefinition().GetIncludedPaths()
			if len(included) > 0 {
				pathFilter := func(p string) bool {
					return svckit.EnsureRepositoryPathInSlice(tgt.slice, p) == nil
				}
				res, used, serr := s.SearchIndex.FindReferencesAtCommit(ctx, tgt.baseCommitID, searchshard.FindReferencesRequest{
					Symbol:        cand.decl.Name,
					CaseSensitive: true,
					PathPrefixes:  included,
					PathFilter:    pathFilter,
					MaxResults:    maxRefsPerSym + 1,
				})
				if serr == nil && used && res != nil {
					refPrec = precisionHeuristic
					protoSym.Precision = precisionHeuristic
					refCommit = tgt.baseCommitID
					if len(res.References) > maxRefsPerSym || res.Truncated {
						refsTrunc = true
					}
					for _, r := range res.References {
						if r.Kind == codesearch.RefKindDeclaration {
							continue
						}
						if r.Path == "" || svckit.EnsureRepositoryPathInSlice(tgt.slice, r.Path) != nil {
							continue
						}
						col := int32(r.Column)
						if col < 1 {
							col = 1
						}
						authRefs = append(authRefs, internalcodeintel.SymbolLocation{
							Path:      r.Path,
							StartLine: int32(r.Line),
							StartCol:  col,
							EndLine:   int32(r.Line),
							EndCol:    col + int32(len(r.Name)),
						})
					}
				}
			}
		}

		// Deterministic ordering of authorized references: external files first, then path/line/col.
		sort.Slice(authRefs, func(i, j int) bool {
			ei := tgt.changedPathSet[authRefs[i].Path]
			ej := tgt.changedPathSet[authRefs[j].Path]
			if ei != ej {
				return !ei && ej
			}
			if authRefs[i].Path != authRefs[j].Path {
				return authRefs[i].Path < authRefs[j].Path
			}
			if authRefs[i].StartLine != authRefs[j].StartLine {
				return authRefs[i].StartLine < authRefs[j].StartLine
			}
			return authRefs[i].StartCol < authRefs[j].StartCol
		})

		var extCount, inChangedCount int32
		for _, loc := range authRefs {
			if tgt.changedPathSet[loc.Path] {
				inChangedCount++
			} else {
				extCount++
				dirInputs = append(dirInputs, internalcodeintel.DirectoryRollupInput{
					Path:       loc.Path,
					SymbolName: cand.decl.Name,
				})
			}
		}
		totalExtRefs += extCount

		protoSym.ObservedReferenceCount = int32(len(authRefs))
		protoSym.ExternalReferenceCount = extCount
		protoSym.InChangedFileReferenceCount = inChangedCount
		if len(authRefs) > maxRefsPerSym {
			refsTrunc = true
		}
		protoSym.ReferencesTruncated = refsTrunc

		sampleRefs := authRefs
		if len(sampleRefs) > maxRefsPerSym {
			sampleRefs = sampleRefs[:maxRefsPerSym]
		}
		for _, loc := range sampleRefs {
			if req.GetIncludePreviews() && len(previewPathsNeeded) < maxImpactPreviewFiles {
				previewPathsNeeded[loc.Path] = struct{}{}
			}
			protoSym.References = append(protoSym.References, &corev1.ImpactReference{
				Location: &corev1.CodeIntelLocation{
					Path:            loc.Path,
					StartLine:       loc.StartLine,
					StartCol:        loc.StartCol,
					EndLine:         loc.EndLine,
					EndCol:          loc.EndCol,
					EnclosingSymbol: loc.EnclosingSymbol,
					CommitId:        refCommit,
				},
				Precision:     refPrec,
				InChangedFile: tgt.changedPathSet[loc.Path],
			})
		}

		protoSym.ObservedImplementationCount = int32(len(authImpls))
		if len(authImpls) > maxRefsPerSym {
			implTrunc = true
		}
		protoSym.ImplementationsTruncated = implTrunc
		sampleImpls := authImpls
		if len(sampleImpls) > maxRefsPerSym {
			sampleImpls = sampleImpls[:maxRefsPerSym]
		}
		for _, loc := range sampleImpls {
			protoSym.Implementations = append(protoSym.Implementations, &corev1.ImpactReference{
				Location: &corev1.CodeIntelLocation{
					Path:            loc.Path,
					StartLine:       loc.StartLine,
					StartCol:        loc.StartCol,
					EndLine:         loc.EndLine,
					EndCol:          loc.EndCol,
					EnclosingSymbol: loc.EnclosingSymbol,
					CommitId:        refCommit,
				},
				Precision:     refPrec,
				InChangedFile: tgt.changedPathSet[loc.Path],
			})
		}

		changedSymbols = append(changedSymbols, protoSym)
		if len(authRefs) > 0 {
			symRefsForPeers = append(symRefsForPeers, analyzedSymbolRefs{
				symbol:         protoSym,
				authorizedRefs: authRefs,
				precision:      refPrec,
			})
		}
	}

	// Step 4: Optional opt-in line preview hydration.
	if req.GetIncludePreviews() && len(previewPathsNeeded) > 0 {
		previewLines := s.loadPreviewLinesForPaths(ctx, tgt.baseTreeID, previewPathsNeeded, budget)
		for _, sym := range changedSymbols {
			for _, ref := range sym.GetReferences() {
				loc := ref.GetLocation()
				if loc == nil {
					continue
				}
				if lines, ok := previewLines[loc.GetPath()]; ok && int(loc.GetStartLine()) >= 1 && int(loc.GetStartLine()) <= len(lines) {
					preview := strings.TrimSpace(lines[loc.GetStartLine()-1])
					if len(preview) > maxPreviewLen {
						preview = preview[:maxPreviewLen]
					}
					loc.LinePreview = preview
				}
			}
		}
	}

	// Step 5: Opt-in authenticated peer open-changeset overlap check.
	var semanticConflicts []*corev1.ImpactSemanticConflict
	if req.GetIncludeOpenConflicts() {
		var peerTrunc bool
		var peerLim string
		semanticConflicts, peerTrunc, peerLim = s.collectPeerSemanticConflicts(ctx, tgt, symRefsForPeers)
		coverage.OpenChangesetsTruncated = peerTrunc
		if peerLim != "" {
			addLimitation(peerLim)
		}
		if peerTrunc {
			addLimitation(fmt.Sprintf("peer open-changeset scan capped at %d drafts", maxImpactPeerListLimit))
		}
	}

	// Step 6: Downstream directory rollup + honest precision & completeness summary.
	rollup := internalcodeintel.BuildDirectoryRollup(dirInputs, maxImpactDownstreamDirs, 5)
	downstreamDirs := make([]*corev1.ImpactDirectorySummary, 0, len(rollup))
	for _, r := range rollup {
		downstreamDirs = append(downstreamDirs, &corev1.ImpactDirectorySummary{
			Path:                   r.DirPath,
			ExternalReferenceCount: r.ExternalReferenceCount,
			AffectedFileCount:      r.AffectedFileCount,
			SampleSymbols:          r.SampleSymbols,
		})
	}

	if budget.isExhausted() {
		addLimitation("request work budget reached; some files or symbol buckets were omitted")
	}
	if anyRefCapReached {
		addLimitation(fmt.Sprintf("one or more symbols exceeded the %d stored SCIP reference cap", internalcodeintel.MaxStoredReferencesPerSymbol))
	}
	if coverage.AnalyzedCodeFiles > 0 && coverage.ExactIndexedFiles == 0 && coverage.MappedIndexedFiles == 0 {
		addLimitation("no exact or verified-ancestor SCIP index found for base commit")
	}

	indexers := make([]string, 0, len(indexerSet))
	for name := range indexerSet {
		indexers = append(indexers, name)
	}
	sort.Strings(indexers)
	coverage.Indexers = indexers

	limitations := make([]string, 0, len(limitationsSet))
	for lim := range limitationsSet {
		limitations = append(limitations, lim)
	}
	sort.Strings(limitations)
	coverage.Limitations = limitations

	coverage.Precision = computeImpactOverallPrecision(coverage)
	coverage.AnalysisState = computeImpactAnalysisState(coverage, budget.isExhausted(), symbolsTruncated)

	return &corev1.AnalyzeChangesetImpactResponse{
		ChangesetId:                tgt.changeset.GetId(),
		PatchsetId:                 tgt.patchset.GetId(),
		BaseCommitId:               tgt.baseCommitID,
		BaseTreeId:                 tgt.baseTreeID,
		ResultTreeId:               tgt.resultTreeID,
		Coverage:                   coverage,
		PublicApiChangedFiles:      pubAPIFiles,
		ImplementationOnlyFiles:    implOnlyFiles,
		TotalChangedSymbols:        totalChangedSyms,
		PublicApiChangeCount:       pubAPIChangeCount,
		ObservedExternalReferences: totalExtRefs,
		DownstreamDirectoryCount:   int32(len(downstreamDirs)),
		Files:                      fileSummaries,
		ChangedSymbols:             changedSymbols,
		DownstreamDirectories:      downstreamDirs,
		SemanticConflicts:          semanticConflicts,
		SymbolsTruncated:           symbolsTruncated,
	}, nil
}

func isAnalyzedCodeFile(impactKind string) bool {
	return impactKind == internalcodeintel.FileImpactPublicAPIChanged ||
		impactKind == internalcodeintel.FileImpactImplementationOnly ||
		impactKind == internalcodeintel.FileImpactNoSemanticChange
}

func computeImpactOverallPrecision(cov *corev1.ImpactCoverage) string {
	if cov == nil || cov.AnalyzedCodeFiles == 0 {
		return ""
	}
	hasExact := cov.ExactIndexedFiles > 0
	hasMapped := cov.MappedIndexedFiles > 0
	hasHeur := cov.HeuristicFiles > 0
	switch {
	case hasExact && !hasMapped && !hasHeur:
		return precisionPrecise
	case hasMapped && !hasExact && !hasHeur:
		return precisionPreciseMapped
	case !hasExact && !hasMapped && hasHeur:
		return precisionHeuristic
	default:
		return "mixed"
	}
}

func computeImpactAnalysisState(cov *corev1.ImpactCoverage, budgetExhausted, symbolsTruncated bool) string {
	if cov == nil {
		return "unavailable"
	}
	if cov.TotalChangedFiles > 0 && cov.AnalyzedCodeFiles == 0 && cov.ConfigFiles == 0 && cov.NonCodeFiles == 0 {
		return "unavailable"
	}
	if cov.SkippedFiles > 0 || cov.UnknownFiles > 0 || cov.FilesTruncated || cov.OpenChangesetsTruncated || budgetExhausted || symbolsTruncated {
		return "partial"
	}
	return "complete"
}

func (s *Service) loadPreviewLinesForPaths(
	ctx context.Context,
	rootTreeID string,
	pathsSet map[string]struct{},
	budget *impactBudget,
) map[string][]string {
	pathsList := make([]string, 0, len(pathsSet))
	for p := range pathsSet {
		pathsList = append(pathsList, p)
	}
	sort.Strings(pathsList)
	var (
		mu  sync.Mutex
		out = make(map[string][]string, len(pathsList))
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxImpactConcurrency)
	for _, p := range pathsList {
		p := p
		g.Go(func() error {
			st, _, data := s.readFileWithState(gctx, rootTreeID, p, budget)
			if st == internalcodeintel.FileStatePresent && len(data) > 0 {
				lines := strings.Split(string(data), "\n")
				mu.Lock()
				out[p] = lines
				mu.Unlock()
			}
			return nil
		})
	}
	_ = g.Wait()
	return out
}
