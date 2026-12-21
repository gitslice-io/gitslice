package codeintel

import (
	"context"
	"path"
	"sort"
	"strings"
	"sync"

	internalcodeintel "gitslice.io/gitslice/codeintel"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/service/internal/svckit"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	defaultSearchSymbolsLimit = 50
	maxSearchSymbolsLimit     = 200
	searchCatalogConcurrency  = 8
	maxSearchQueryBytes       = 256
)

type activeSearchIndex struct {
	rec      *storage.CodeIntelIndexRecord
	manifest *internalcodeintel.Manifest
	exact    bool
}

// SearchSymbols searches compiler-precise symbol definitions across a slice's
// active SCIP indexes by name (exact, prefix, word/camelCase, or substring),
// optional kind, and optional path prefix.
func (s *Service) SearchSymbols(ctx context.Context, req *corev1.SearchSymbolsRequest) (*corev1.SearchSymbolsResponse, error) {
	if req == nil || req.GetSlice() == nil {
		return nil, status.Error(codes.InvalidArgument, "slice is required")
	}
	query := strings.TrimSpace(req.GetQuery())
	if len(query) > maxSearchQueryBytes {
		return nil, status.Errorf(codes.InvalidArgument, "query must be at most %d bytes", maxSearchQueryBytes)
	}

	subjectID := svckit.OptionalSubject(ctx)
	slice, err := svckit.ResolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
	if err != nil {
		return nil, err
	}

	effCommit := strings.TrimSpace(req.GetCommitId())
	if effCommit == "" && s.Repository != nil {
		targetRef, rerr := svckit.ResolveSliceTargetRef(ctx, s.Auth, slice, "")
		if rerr == nil && targetRef != "" {
			if ref, gerr := s.Repository.GetRef(ctx, targetRef); gerr == nil && ref != nil {
				effCommit = strings.TrimSpace(ref.GetCommitId())
			}
		}
	}

	pathPrefixes, err := resolveSearchPathPrefixes(slice, req.GetPathPrefix())
	if err != nil {
		return nil, err
	}

	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = defaultSearchSymbolsLimit
	}
	if limit > maxSearchSymbolsLimit {
		limit = maxSearchSymbolsLimit
	}

	if s.CodeIntel == nil || s.ObjectStore == nil {
		return &corev1.SearchSymbolsResponse{CommitId: effCommit}, nil
	}

	indexes := s.selectActiveIndexesForSearch(ctx, subjectID, slice, effCommit, pathPrefixes)
	if len(indexes) == 0 {
		return &corev1.SearchSymbolsResponse{CommitId: effCommit}, nil
	}

	kindFilter := internalcodeintel.NormalizeCatalogKind(req.GetKind())
	allowPath := func(canonicalPath string) bool {
		return svckit.EnsureRepositoryPathInSlice(slice, canonicalPath) == nil
	}

	type rankedHit struct {
		hit   *corev1.CodeIntelSymbolHit
		rank  int
		exact bool
	}
	var (
		mu             sync.Mutex
		collected      []rankedHit
		anyTruncated   bool
		anyPrecise     bool
		anyMapped      bool
		searchedCounts int32
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(searchCatalogConcurrency)
	for _, idx := range indexes {
		idx := idx
		g.Go(func() error {
			cat, cerr := s.shards().GetSymbolCatalog(gctx, idx.rec.RootObjectKey)
			if cerr != nil || cat == nil {
				return nil
			}
			res := internalcodeintel.SearchCatalog(cat, internalcodeintel.SymbolSearchOptions{
				Query:        query,
				Kind:         kindFilter,
				PathPrefixes: pathPrefixes,
				AllowPath:    allowPath,
				Limit:        limit + 1,
			})
			prec := precisionPreciseMapped
			if idx.exact {
				prec = precisionPrecise
			}
			idxCommit := strings.TrimSpace(idx.rec.Index.GetCommitId())
			indexerName := strings.TrimSpace(idx.rec.Index.GetIndexerName())
			indexerVersion := strings.TrimSpace(idx.rec.Index.GetIndexerVersion())

			localHits := make([]rankedHit, 0, len(res.Matches))
			for _, m := range res.Matches {
				e := m.Entry
				localHits = append(localHits, rankedHit{
					rank:  m.Rank,
					exact: idx.exact,
					hit: &corev1.CodeIntelSymbolHit{
						Symbol:          e.Symbol,
						Name:            e.Name,
						Kind:            e.Kind,
						Path:            e.Path,
						StartLine:       e.StartLine,
						StartCol:        e.StartCol,
						EndLine:         e.EndLine,
						EndCol:          e.EndCol,
						Signature:       e.Signature,
						EnclosingSymbol: e.EnclosingSymbol,
						TotalReferences: e.TotalReferences,
						Precision:       prec,
						IndexerName:     indexerName,
						IndexerVersion:  indexerVersion,
						IndexedCommitId: idxCommit,
					},
				})
			}

			mu.Lock()
			searchedCounts++
			if res.Truncated {
				anyTruncated = true
			}
			if idx.exact {
				anyPrecise = true
			} else {
				anyMapped = true
			}
			collected = append(collected, localHits...)
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, svckit.GRPCError(err)
	}

	// Deduplicate across indexes (prefer exact commit, then higher ref count).
	type dedupKey struct {
		symbol string
		path   string
		line   int32
		col    int32
	}
	deduped := make(map[dedupKey]rankedHit, len(collected))
	for _, rh := range collected {
		k := dedupKey{
			symbol: rh.hit.GetSymbol(),
			path:   rh.hit.GetPath(),
			line:   rh.hit.GetStartLine(),
			col:    rh.hit.GetStartCol(),
		}
		prev, exists := deduped[k]
		if !exists ||
			(rh.exact && !prev.exact) ||
			(rh.exact == prev.exact && rh.hit.GetTotalReferences() > prev.hit.GetTotalReferences()) {
			deduped[k] = rh
		}
	}

	merged := make([]rankedHit, 0, len(deduped))
	for _, rh := range deduped {
		merged = append(merged, rh)
	}
	sort.Slice(merged, func(i, j int) bool {
		if merged[i].rank != merged[j].rank {
			return merged[i].rank < merged[j].rank
		}
		if merged[i].hit.GetTotalReferences() != merged[j].hit.GetTotalReferences() {
			return merged[i].hit.GetTotalReferences() > merged[j].hit.GetTotalReferences()
		}
		if len(merged[i].hit.GetName()) != len(merged[j].hit.GetName()) {
			return len(merged[i].hit.GetName()) < len(merged[j].hit.GetName())
		}
		if merged[i].hit.GetName() != merged[j].hit.GetName() {
			return merged[i].hit.GetName() < merged[j].hit.GetName()
		}
		if merged[i].hit.GetPath() != merged[j].hit.GetPath() {
			return merged[i].hit.GetPath() < merged[j].hit.GetPath()
		}
		if merged[i].hit.GetStartLine() != merged[j].hit.GetStartLine() {
			return merged[i].hit.GetStartLine() < merged[j].hit.GetStartLine()
		}
		return merged[i].hit.GetSymbol() < merged[j].hit.GetSymbol()
	})

	truncated := anyTruncated
	if len(merged) > limit {
		merged = merged[:limit]
		truncated = true
	}

	outSymbols := make([]*corev1.CodeIntelSymbolHit, 0, len(merged))
	for _, rh := range merged {
		outSymbols = append(outSymbols, rh.hit)
	}

	overallPrecision := ""
	switch {
	case searchedCounts == 0:
		overallPrecision = ""
	case anyMapped && !anyPrecise:
		overallPrecision = precisionPreciseMapped
	case anyMapped && anyPrecise:
		// If every returned hit is exact, report precise; otherwise precise_mapped.
		allExact := len(outSymbols) > 0
		for _, h := range outSymbols {
			if h.GetPrecision() != precisionPrecise {
				allExact = false
				break
			}
		}
		if allExact {
			overallPrecision = precisionPrecise
		} else {
			overallPrecision = precisionPreciseMapped
		}
	default:
		overallPrecision = precisionPrecise
	}

	return &corev1.SearchSymbolsResponse{
		CommitId:        effCommit,
		Precision:       overallPrecision,
		Symbols:         outSymbols,
		Truncated:       truncated,
		IndexesSearched: searchedCounts,
	}, nil
}

func resolveSearchPathPrefixes(slice *corev1.Slice, rawPrefix string) ([]string, error) {
	trimmed := strings.TrimSpace(rawPrefix)
	if trimmed == "" {
		return nil, nil
	}
	if strings.Contains(trimmed, "..") {
		return nil, status.Error(codes.InvalidArgument, "path_prefix must not contain '..'")
	}
	if strings.HasPrefix(trimmed, "/") {
		clean, err := paths.Canonical(trimmed)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return []string{clean}, nil
	}
	// Slice-relative prefix: expand against each slice included root.
	included := slice.GetDefinition().GetIncludedPaths()
	if len(included) == 0 {
		clean, err := paths.Canonical("/" + strings.TrimLeft(trimmed, "/"))
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		return []string{clean}, nil
	}
	out := make([]string, 0, len(included))
	seen := make(map[string]struct{}, len(included))
	for _, inc := range included {
		joined := path.Clean(strings.TrimRight(inc, "/") + "/" + strings.TrimLeft(trimmed, "/"))
		if !strings.HasPrefix(joined, "/") {
			joined = "/" + joined
		}
		if _, dup := seen[joined]; !dup {
			seen[joined] = struct{}{}
			out = append(out, joined)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (s *Service) selectActiveIndexesForSearch(
	ctx context.Context,
	subjectID string,
	slice *corev1.Slice,
	effCommit string,
	pathPrefixes []string,
) []activeSearchIndex {
	direct := s.selectDistinctIndexesForSlice(ctx, slice, effCommit, pathPrefixes)
	if len(direct) > 0 {
		return direct
	}
	// If the target slice has no direct indexes (e.g. a sub-slice like gitslice/cli
	// or umbrella slice like gitslice/home), reuse active indexes from authorized
	// overlapping slices in the same account.
	if s.Slices == nil || slice == nil || slice.GetRef() == nil {
		return nil
	}
	account := strings.TrimSpace(slice.GetRef().GetAccount())
	if account == "" {
		return nil
	}
	candidates := s.listAccountSlices(ctx, account)
	if len(candidates) == 0 {
		return nil
	}
	var authorizer authz.Authorizer
	if s.Auth != nil {
		authorizer = authz.New(s.Auth)
	}
	type scopeKey struct {
		indexer string
		prefix  string
	}
	bestByScope := make(map[scopeKey]activeSearchIndex)
	for _, other := range candidates {
		if other == nil || other.GetId() == "" || other.GetId() == slice.GetId() {
			continue
		}
		if !slicesOverlap(slice, other) {
			continue
		}
		if s.Auth != nil && authorizer.Authorize(ctx, subjectID, other, authz.ActionRead) != nil {
			continue
		}
		for _, idx := range s.selectDistinctIndexesForSlice(ctx, other, effCommit, pathPrefixes) {
			k := scopeKey{
				indexer: strings.ToLower(strings.TrimSpace(idx.rec.Index.GetIndexerName())),
				prefix:  internalcodeintel.NormalizeManifestPathPrefix(idx.manifest.PathPrefix),
			}
			prev, exists := bestByScope[k]
			if !exists || (idx.exact && !prev.exact) ||
				(idx.exact == prev.exact && idx.rec.Index.GetCreatedAt() > prev.rec.Index.GetCreatedAt()) {
				bestByScope[k] = idx
			}
		}
	}
	out := make([]activeSearchIndex, 0, len(bestByScope))
	for _, idx := range bestByScope {
		out = append(out, idx)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].rec.Index.GetId() < out[j].rec.Index.GetId()
	})
	return out
}

func (s *Service) selectDistinctIndexesForSlice(
	ctx context.Context,
	ownerSlice *corev1.Slice,
	effCommit string,
	pathPrefixes []string,
) []activeSearchIndex {
	if ownerSlice == nil || ownerSlice.GetId() == "" {
		return nil
	}
	sliceID := ownerSlice.GetId()
	recent := s.listRecentIndexes(ctx, sliceID)
	if effCommit != "" && len(recent) >= recentIndexListLimit {
		if exactList, err := s.CodeIntel.ListCodeIntelIndexes(ctx, sliceID, effCommit, 20); err == nil && len(exactList) > 0 {
			seen := make(map[string]struct{}, len(recent))
			for _, r := range recent {
				if r != nil && r.Index != nil {
					seen[r.Index.GetId()] = struct{}{}
				}
			}
			for _, r := range exactList {
				if r != nil && r.Index != nil {
					if _, ok := seen[r.Index.GetId()]; !ok {
						recent = append(recent, r)
					}
				}
			}
		}
	}
	if len(recent) == 0 {
		return nil
	}

	type scopeKey struct {
		indexer string
		prefix  string
	}
	bestByScope := make(map[scopeKey]activeSearchIndex)
	for _, rec := range recent {
		if rec == nil || rec.Index == nil || strings.TrimSpace(rec.RootObjectKey) == "" {
			continue
		}
		manifest, err := s.shards().GetManifest(ctx, rec.RootObjectKey)
		if err != nil || !manifest.IsSupported() || manifest.DocumentCount == 0 {
			continue
		}
		if !manifestIntersectsPrefixes(ownerSlice, manifest.PathPrefix, pathPrefixes) {
			continue
		}
		exact := effCommit != "" && strings.TrimSpace(rec.Index.GetCommitId()) == effCommit
		k := scopeKey{
			indexer: strings.ToLower(strings.TrimSpace(rec.Index.GetIndexerName())),
			prefix:  internalcodeintel.NormalizeManifestPathPrefix(manifest.PathPrefix),
		}
		prev, exists := bestByScope[k]
		if !exists ||
			(exact && !prev.exact) ||
			(exact == prev.exact && rec.Index.GetCreatedAt() > prev.rec.Index.GetCreatedAt()) {
			bestByScope[k] = activeSearchIndex{
				rec:      rec,
				manifest: manifest,
				exact:    exact,
			}
		}
	}
	out := make([]activeSearchIndex, 0, len(bestByScope))
	for _, idx := range bestByScope {
		out = append(out, idx)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].rec.Index.GetId() < out[j].rec.Index.GetId()
	})
	return out
}

func manifestIntersectsPrefixes(ownerSlice *corev1.Slice, manifestPrefix string, prefixes []string) bool {
	mp := internalcodeintel.NormalizeManifestPathPrefix(manifestPrefix)
	if len(prefixes) == 0 || mp == "" {
		return true
	}
	// A normalized manifest PathPrefix has no leading slash and may be either
	// canonical (e.g. "okou-ai/okou/turbo") or slice-relative (e.g. "turbo").
	// Check both interpretations against the requested canonical path prefixes.
	roots := []string{"/" + mp}
	if ownerSlice != nil && ownerSlice.GetDefinition() != nil {
		for _, inc := range ownerSlice.GetDefinition().GetIncludedPaths() {
			inc = strings.TrimSpace(inc)
			if inc == "" {
				continue
			}
			joined := path.Clean(strings.TrimRight(inc, "/") + "/" + mp)
			if !strings.HasPrefix(joined, "/") {
				joined = "/" + joined
			}
			roots = append(roots, joined)
		}
	}
	for _, root := range roots {
		mr := strings.TrimRight(root, "/")
		for _, p := range prefixes {
			clean := strings.TrimRight(p, "/")
			if clean == "" || clean == "/" {
				return true
			}
			if mr == clean || strings.HasPrefix(mr, clean+"/") || strings.HasPrefix(clean, mr+"/") {
				return true
			}
		}
	}
	return false
}

func slicesOverlap(a, b *corev1.Slice) bool {
	aPaths := a.GetDefinition().GetIncludedPaths()
	bPaths := b.GetDefinition().GetIncludedPaths()
	if len(aPaths) == 0 || len(bPaths) == 0 {
		return true
	}
	for _, ap := range aPaths {
		ca := strings.TrimRight(strings.TrimSpace(ap), "/")
		for _, bp := range bPaths {
			cb := strings.TrimRight(strings.TrimSpace(bp), "/")
			if ca == "" || cb == "" || ca == cb || strings.HasPrefix(ca, cb+"/") || strings.HasPrefix(cb, ca+"/") {
				return true
			}
		}
	}
	return false
}
