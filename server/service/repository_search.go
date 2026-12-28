package service

import (
	"context"
	"errors"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/storage"
)

const (
	searchCodeDefaultResults      = 50
	searchCodeMaxResults          = 100
	searchCodeMaxQueryBytes       = 512
	searchCodeMaxMatchesPerFile   = 10
	searchCodeMaxSnippetRunes     = 240
	searchCodeMultiRefConcurrency = 4
)

type searchCodeTarget struct {
	refName  string
	commitID string
	prefixes []string
}

// SearchCode searches file contents across a slice, an account, or all
// accounts/slices readable to the caller at a commit.
func (s *RepositoryService) SearchCode(ctx context.Context, req *corev1.SearchCodeRequest) (*corev1.SearchCodeResponse, error) {
	subjectID := optionalSubject(ctx)
	query := req.GetQuery()
	if strings.TrimSpace(query) == "" {
		return nil, status.Error(codes.InvalidArgument, "query must not be empty")
	}
	if len(query) > searchCodeMaxQueryBytes {
		return nil, status.Errorf(codes.InvalidArgument, "query must be at most %d bytes", searchCodeMaxQueryBytes)
	}

	fmPreds, textQuery := fileschema.ParseFrontmatterQuery(query)
	searchTerm := query
	if len(fmPreds) > 0 {
		searchTerm = textQuery
	}

	var re *regexp.Regexp
	var err error
	if searchTerm != "" {
		if req.GetRegex() {
			pat := searchTerm
			if !req.GetCaseSensitive() {
				pat = "(?i)" + pat
			}
			re, err = regexp.Compile(pat)
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid regular expression: %v", err)
			}
		} else if !req.GetCaseSensitive() {
			re, err = regexp.Compile("(?i)" + regexp.QuoteMeta(searchTerm))
			if err != nil {
				return nil, status.Errorf(codes.InvalidArgument, "invalid query: %v", err)
			}
		}
	}

	glob := strings.TrimSpace(req.GetGlob())
	if glob != "" && !doublestar.ValidatePattern(glob) {
		return nil, status.Errorf(codes.InvalidArgument, "invalid glob pattern %q", glob)
	}

	maxResults := int(req.GetMaxResults())
	if maxResults <= 0 {
		maxResults = searchCodeDefaultResults
	}
	maxResults = min(maxResults, searchCodeMaxResults)

	scope, err := s.resolveSearchCodeScope(ctx, subjectID, req)
	if err != nil {
		return nil, err
	}

	targets, err := s.resolveSearchCodeTargets(ctx, scope, strings.TrimSpace(req.GetCommitId()))
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return &corev1.SearchCodeResponse{}, nil
	}
	if len(scope.prefixes) == 0 {
		return &corev1.SearchCodeResponse{CommitId: targets[0].commitID}, nil
	}

	if len(targets) == 1 {
		targetScope := &searchCodeScope{
			prefixes:   targets[0].prefixes,
			fixedSlice: scope.fixedSlice,
		}
		return s.searchCodeAtTarget(ctx, subjectID, req, targetScope, targets[0].commitID, query, searchTerm, fmPreds, re, glob, maxResults)
	}

	return s.searchCodeMultiTargets(ctx, subjectID, req, scope.fixedSlice, targets, query, searchTerm, fmPreds, re, glob, maxResults)
}

func (s *RepositoryService) resolveSearchCodeTargets(ctx context.Context, scope *searchCodeScope, explicitCommitID string) ([]searchCodeTarget, error) {
	if explicitCommitID != "" {
		return []searchCodeTarget{{
			commitID: explicitCommitID,
			prefixes: scope.prefixes,
		}}, nil
	}
	if len(scope.prefixes) == 0 {
		targetRef, refErr := resolveAccountTargetRef(ctx, s.Auth, "", "")
		if refErr != nil {
			return nil, refErr
		}
		ref, err := s.Repository.GetRef(ctx, targetRef)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil, nil
			}
			return nil, grpcError(err)
		}
		cid := strings.TrimSpace(ref.GetCommitId())
		if cid == "" {
			return nil, nil
		}
		return []searchCodeTarget{{refName: targetRef, commitID: cid}}, nil
	}

	// Group authorized prefixes by each account's authoritative target ref so
	// cross-account search (`gs search --all`) queries every account's live head
	// instead of falling back to refs/global/main.
	byRef := make(map[string][]string)
	refOrder := make([]string, 0, len(scope.prefixes))
	for _, p := range scope.prefixes {
		acct := accountSlugForRepositoryPath(p)
		targetRef, refErr := resolveAccountTargetRef(ctx, s.Auth, acct, "")
		if refErr != nil {
			return nil, refErr
		}
		if _, seen := byRef[targetRef]; !seen {
			refOrder = append(refOrder, targetRef)
		}
		byRef[targetRef] = append(byRef[targetRef], p)
	}
	sort.Strings(refOrder)

	targets := make([]searchCodeTarget, 0, len(refOrder))
	for _, refName := range refOrder {
		ref, err := s.Repository.GetRef(ctx, refName)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, grpcError(err)
		}
		cid := strings.TrimSpace(ref.GetCommitId())
		if cid == "" {
			continue
		}
		targets = append(targets, searchCodeTarget{
			refName:  refName,
			commitID: cid,
			prefixes: byRef[refName],
		})
	}
	return targets, nil
}

func (s *RepositoryService) searchCodeMultiTargets(
	ctx context.Context,
	subjectID string,
	req *corev1.SearchCodeRequest,
	fixedSlice *corev1.SliceRef,
	targets []searchCodeTarget,
	query, searchTerm string,
	fmPreds []fileschema.FrontmatterPredicate,
	re *regexp.Regexp,
	glob string,
	maxResults int,
) (*corev1.SearchCodeResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	results := make([]*corev1.SearchCodeResponse, len(targets))
	errs := make([]error, len(targets))
	sem := make(chan struct{}, min(searchCodeMultiRefConcurrency, len(targets)))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, target searchCodeTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}
			defer func() { <-sem }()
			targetScope := &searchCodeScope{
				prefixes:   target.prefixes,
				fixedSlice: fixedSlice,
			}
			res, err := s.searchCodeAtTarget(ctx, subjectID, req, targetScope, target.commitID, query, searchTerm, fmPreds, re, glob, maxResults)
			if err != nil {
				errs[idx] = err
				cancel()
				return
			}
			results[idx] = res
		}(i, t)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	type matchKey struct {
		path string
		line int32
		col  int32
	}
	seen := make(map[matchKey]struct{})
	var merged []*corev1.SearchCodeMatch
	truncated := false
	var shardsTotal, shardsRouted int32
	var deltaFiles int64
	indexSource := ""
	sourcePriority := func(src string) int {
		switch src {
		case "codeintel":
			return 4
		case "frontmatter":
			return 3
		case "searchshard", "searchshard-symbols":
			return 2
		case "live_scan":
			return 1
		default:
			return 0
		}
	}

	for _, res := range results {
		if res == nil {
			continue
		}
		if res.GetTruncated() {
			truncated = true
		}
		shardsTotal += res.GetShardsTotal()
		shardsRouted += res.GetShardsRouted()
		deltaFiles += res.GetDeltaFilesScanned()
		if sourcePriority(res.GetIndexSource()) > sourcePriority(indexSource) {
			indexSource = res.GetIndexSource()
		}
		for _, m := range res.GetMatches() {
			if m == nil {
				continue
			}
			k := matchKey{path: m.GetPath(), line: m.GetLine(), col: m.GetColumn()}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			merged = append(merged, m)
		}
	}

	sort.Slice(merged, func(i, j int) bool {
		if merged[i].GetPath() != merged[j].GetPath() {
			return merged[i].GetPath() < merged[j].GetPath()
		}
		if merged[i].GetLine() != merged[j].GetLine() {
			return merged[i].GetLine() < merged[j].GetLine()
		}
		return merged[i].GetColumn() < merged[j].GetColumn()
	})
	if len(merged) > maxResults {
		merged = merged[:maxResults]
		truncated = true
	}

	return &corev1.SearchCodeResponse{
		Matches:           merged,
		Truncated:         truncated,
		IndexSource:       indexSource,
		ShardsTotal:       shardsTotal,
		ShardsRouted:      shardsRouted,
		DeltaFilesScanned: deltaFiles,
	}, nil
}

func (s *RepositoryService) searchCodeAtTarget(
	ctx context.Context,
	subjectID string,
	req *corev1.SearchCodeRequest,
	scope *searchCodeScope,
	commitID string,
	query, searchTerm string,
	fmPreds []fileschema.FrontmatterPredicate,
	re *regexp.Regexp,
	glob string,
	maxResults int,
) (*corev1.SearchCodeResponse, error) {
	pathFilter := func(repoPath string) bool {
		ep := cleanSearchRepoPath(repoPath)
		if ep == "" || ep == "/" {
			return false
		}
		if !paths.InAnyPrefix(scope.prefixes, ep) {
			return false
		}
		if codesearch.IsLikelyBinaryPath(ep) {
			return false
		}
		rel := searchRelativePath(scope.prefixes, ep)
		if !req.GetIncludeIgnored() && codesearch.IsDefaultIgnoredPath(rel) {
			return false
		}
		if glob != "" && !matchSearchGlob(glob, rel, ep) {
			return false
		}
		return true
	}

	// Structured symbol search (`sym:<query> [kind:<kind>]`): query compiler-precise
	// CodeIntel v3 SCIP catalogs first, falling back to searchshard symbols when
	// no SCIP index matches (e.g. unindexed slices or languages).
	if !req.GetRegex() {
		if symQuery, symKind, ok := parseSymbolSearchQuery(query); ok {
			return s.searchCodeSymbols(ctx, subjectID, req, scope, commitID, pathFilter, symQuery, symKind, maxResults)
		}
	}

	// Structured Markdown YAML frontmatter search (`fm:key=value [text]`).
	if len(fmPreds) > 0 {
		fmPathFilter := func(repoPath string) bool {
			return pathFilter(repoPath) && isMarkdownSearchPath(repoPath)
		}
		matches, truncated, err := s.searchCodeLiveScan(ctx, commitID, scope.prefixes, fmPathFilter, searchTerm, re, req.GetCaseSensitive(), req.GetIncludeIgnored(), maxResults, fmPreds)
		if err != nil {
			return nil, err
		}
		if err := s.attachSearchMatchSlices(ctx, subjectID, scope.fixedSlice, matches); err != nil {
			return nil, err
		}
		return &corev1.SearchCodeResponse{
			CommitId:    commitID,
			Matches:     matches,
			Truncated:   truncated,
			IndexSource: "frontmatter",
		}, nil
	}

	// Fast path: stateless range-read trigram shards with commit-exact delta overlay.
	if s.SearchIndex != nil {
		shardRes, used, err := s.SearchIndex.SearchCodeAtCommit(ctx, commitID, searchshard.SearchCodeRequest{
			Pattern:           query,
			Regex:             req.GetRegex(),
			CaseSensitive:     req.GetCaseSensitive(),
			PathPrefixes:      scope.prefixes,
			PathFilter:        pathFilter,
			MaxResults:        maxResults,
			MaxMatchesPerFile: searchCodeMaxMatchesPerFile,
		})
		if err != nil {
			if errors.Is(err, searchshard.ErrQueryTooBroad) {
				return nil, status.Error(codes.InvalidArgument, "query is too broad: enter at least 3 literal characters")
			}
			return nil, grpcError(err)
		}
		if used && shardRes != nil {
			matches := make([]*corev1.SearchCodeMatch, 0, len(shardRes.Matches))
			for _, m := range shardRes.Matches {
				ep := cleanSearchRepoPath(m.Path)
				matches = append(matches, &corev1.SearchCodeMatch{
					Path:   ep,
					Line:   int32(m.Line),
					Column: int32(m.Column),
					Text:   trimSearchSnippet(m.Snippet, searchCodeMaxSnippetRunes),
				})
			}
			if err := s.attachSearchMatchSlices(ctx, subjectID, scope.fixedSlice, matches); err != nil {
				return nil, err
			}
			return &corev1.SearchCodeResponse{
				CommitId:          commitID,
				Matches:           matches,
				Truncated:         shardRes.Truncated,
				IndexSource:       "searchshard",
				ShardsTotal:       int32(shardRes.Stats.ShardsTotal),
				ShardsRouted:      int32(shardRes.Stats.ShardsRouted),
				DeltaFilesScanned: shardRes.Stats.DeltaFilesScanned,
			}, nil
		}
	}

	// Fallback: bounded live tree scan (used in unit tests or before initial shard warm-up).
	matches, truncated, err := s.searchCodeLiveScan(ctx, commitID, scope.prefixes, pathFilter, query, re, req.GetCaseSensitive(), req.GetIncludeIgnored(), maxResults, nil)
	if err != nil {
		return nil, err
	}
	if err := s.attachSearchMatchSlices(ctx, subjectID, scope.fixedSlice, matches); err != nil {
		return nil, err
	}
	return &corev1.SearchCodeResponse{
		CommitId:    commitID,
		Matches:     matches,
		Truncated:   truncated,
		IndexSource: "live_scan",
	}, nil
}

func cleanSearchRepoPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	cleaned := path.Clean(trimmed)
	if !strings.HasPrefix(cleaned, "/") {
		return "/" + cleaned
	}
	return cleaned
}

func searchRelativePath(prefixes []string, ep string) string {
	bestRel := strings.TrimPrefix(ep, "/")
	for _, prefix := range prefixes {
		if !repositoryPathContains(prefix, ep) {
			continue
		}
		if prefix == "/" {
			return strings.TrimPrefix(ep, "/")
		}
		if ep == prefix {
			return path.Base(ep)
		}
		rel := strings.TrimPrefix(ep, prefix+"/")
		if len(rel) < len(bestRel) {
			bestRel = rel
		}
	}
	return bestRel
}

func matchSearchGlob(pattern, relPath, fullPath string) bool {
	if pattern == "" {
		return true
	}
	candidates := []string{relPath, strings.TrimPrefix(fullPath, "/"), path.Base(fullPath)}
	for _, cand := range candidates {
		if ok, err := doublestar.Match(pattern, cand); err == nil && ok {
			return true
		}
	}
	return false
}

func trimSearchSnippet(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	b.Grow(maxRunes + 4)
	n := 0
	for _, r := range s {
		if n >= maxRunes {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}
