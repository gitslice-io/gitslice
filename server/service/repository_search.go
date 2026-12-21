package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gitslice.io/gitslice/contracts/codesearch"
	"gitslice.io/gitslice/contracts/fileschema"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/paths"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/storage"
)

const (
	searchCodeDefaultResults    = 50
	searchCodeMaxResults        = 100
	searchCodeMaxQueryBytes     = 512
	searchCodeMaxMatchesPerFile = 10
	searchCodeMaxSnippetRunes   = 240
	searchCodeLiveScanMaxFiles  = 400
	searchCodeLiveScanMaxDirs   = 512
	searchCodeLiveScanMaxBytes  = 512 << 10
	searchCodeLiveScanConc      = 16
	searchCodeAccountSliceLimit = 500
)

type searchCodeScope struct {
	prefixes   []string
	fixedSlice *corev1.SliceRef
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

	commitID := strings.TrimSpace(req.GetCommitId())
	if commitID == "" {
		targetRef, refErr := resolveAccountTargetRef(ctx, s.Auth, singleAccountForPaths(scope.prefixes), "")
		if refErr != nil {
			return nil, refErr
		}
		ref, err := s.Repository.GetRef(ctx, targetRef)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return &corev1.SearchCodeResponse{}, nil
			}
			return nil, grpcError(err)
		}
		commitID = strings.TrimSpace(ref.GetCommitId())
	}
	if commitID == "" {
		return &corev1.SearchCodeResponse{}, nil
	}

	if len(scope.prefixes) == 0 {
		return &corev1.SearchCodeResponse{CommitId: commitID}, nil
	}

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

func (s *RepositoryService) resolveSearchCodeScope(ctx context.Context, subjectID string, req *corev1.SearchCodeRequest) (*searchCodeScope, error) {
	var (
		authPrefixes []string
		fixedSlice   *corev1.SliceRef
	)

	p, hasPrincipal := authctx.PrincipalFrom(ctx)
	scopedKey := hasPrincipal && p.KeyID != "" && p.SubjectID == subjectID && p.HasSliceScope

	switch {
	case req.GetSlice() != nil:
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.GetSlice(), authz.ActionRead)
		if err != nil {
			return nil, err
		}
		for _, raw := range slice.GetDefinition().GetIncludedPaths() {
			if cp, err := repositoryReadPath(raw); err == nil && cp != "" {
				authPrefixes = append(authPrefixes, cp)
			}
		}
		fixedSlice = slice.GetRef()

	case strings.TrimSpace(req.GetAccount()) != "":
		account, err := storage.NormalizeSlug(req.GetAccount(), "account")
		if err != nil {
			return nil, grpcError(err)
		}
		if scopedKey {
			scopedPrefixes, err := s.readableScopedPrefixes(ctx, subjectID, p.SliceIDs)
			if err != nil {
				return nil, err
			}
			for _, sp := range scopedPrefixes {
				if accountSlugForRepositoryPath(sp) == account {
					authPrefixes = append(authPrefixes, sp)
				}
			}
		} else {
			member := false
			if subjectID != "" {
				member, err = canAuthorizeAccount(ctx, s.Auth, subjectID, account, authz.ActionRead)
				if err != nil {
					return nil, err
				}
			}
			if member {
				authPrefixes = []string{"/" + account}
			} else if s.Slices != nil {
				visibilityMode := "public"
				if subjectID != "" {
					visibilityMode = "visible"
				}
				after := ""
				total := 0
				for total < searchCodeAccountSliceLimit {
					batch, next, err := s.Slices.ListSorted(ctx, account, visibilityMode, subjectID, after, 200, false, storage.SliceSortName)
					if err != nil {
						if errors.Is(err, storage.ErrNotFound) {
							break
						}
						return nil, grpcError(err)
					}
					for _, sl := range batch {
						for _, raw := range sl.GetDefinition().GetIncludedPaths() {
							if cp, err := repositoryReadPath(raw); err == nil && cp != "" && cp != "/" {
								authPrefixes = append(authPrefixes, cp)
							}
						}
					}
					total += len(batch)
					if next == "" || next == after || len(batch) == 0 {
						break
					}
					after = next
				}
			}
		}

	default:
		if strings.TrimSpace(subjectID) == "" {
			return nil, status.Error(codes.InvalidArgument, "specify a slice or account, or sign in to search across your accounts")
		}
		prefixes, err := s.readableAccountPrefixes(ctx, subjectID)
		if err != nil {
			return nil, err
		}
		authPrefixes = append(authPrefixes, prefixes...)
		if !scopedKey && s.Slices != nil {
			shared, err := s.Slices.ListShared(ctx, subjectID)
			if err != nil {
				return nil, grpcError(err)
			}
			for _, item := range shared {
				sl := item.Slice
				if sl == nil || sl.GetArchived() {
					continue
				}
				for _, raw := range sl.GetDefinition().GetIncludedPaths() {
					if cp, err := repositoryReadPath(raw); err == nil && cp != "" && cp != "/" {
						authPrefixes = append(authPrefixes, cp)
					}
				}
			}
		}
	}

	authPrefixes = compactSearchPrefixes(authPrefixes)
	narrowed, err := narrowSearchPrefixes(authPrefixes, req.GetPathPrefix())
	if err != nil {
		return nil, err
	}
	return &searchCodeScope{
		prefixes:   narrowed,
		fixedSlice: fixedSlice,
	}, nil
}

func narrowSearchPrefixes(authPrefixes []string, rawPrefix string) ([]string, error) {
	trimmed := strings.TrimSpace(rawPrefix)
	if trimmed == "" || trimmed == "/" || len(authPrefixes) == 0 {
		return authPrefixes, nil
	}
	if strings.HasPrefix(trimmed, "/") {
		cand, err := repositoryReadPath(trimmed)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "invalid path_prefix: %v", err)
		}
		if cand == "/" {
			return authPrefixes, nil
		}
		var out []string
		for _, ap := range authPrefixes {
			switch {
			case repositoryPathContains(ap, cand):
				out = append(out, cand)
			case repositoryPathContains(cand, ap):
				out = append(out, ap)
			}
		}
		return compactSearchPrefixes(out), nil
	}

	// Relative path prefix (e.g. "web/src"): join under each authorized prefix.
	cleaned := path.Clean("/" + trimmed)
	if cleaned == "/" {
		return authPrefixes, nil
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
		return nil, status.Errorf(codes.InvalidArgument, "invalid path_prefix %q", rawPrefix)
	}
	var out []string
	for _, ap := range authPrefixes {
		joined := path.Join(ap, rel)
		if !strings.HasPrefix(joined, "/") {
			joined = "/" + joined
		}
		if repositoryPathContains(ap, joined) {
			out = append(out, joined)
		}
	}
	return compactSearchPrefixes(out), nil
}

func compactSearchPrefixes(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	norm := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, p := range in {
		cp := cleanSearchRepoPath(p)
		if cp == "" {
			continue
		}
		if _, ok := seen[cp]; ok {
			continue
		}
		seen[cp] = struct{}{}
		norm = append(norm, cp)
	}
	sort.Slice(norm, func(i, j int) bool {
		if len(norm[i]) != len(norm[j]) {
			return len(norm[i]) < len(norm[j])
		}
		return norm[i] < norm[j]
	})
	var out []string
	for _, cand := range norm {
		covered := false
		for _, existing := range out {
			if repositoryPathContains(existing, cand) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, cand)
		}
	}
	sort.Strings(out)
	return out
}

func (s *RepositoryService) searchCodeLiveScan(
	ctx context.Context,
	commitID string,
	prefixes []string,
	pathFilter func(string) bool,
	query string,
	re *regexp.Regexp,
	caseSensitive bool,
	includeIgnored bool,
	maxResults int,
	fmPreds []fileschema.FrontmatterPredicate,
) ([]*corev1.SearchCodeMatch, bool, error) {
	rootTreeID, err := s.Repository.RootTreeForCommit(ctx, commitID)
	if err != nil {
		return nil, false, grpcError(err)
	}

	var (
		candidates []storage.TreeEntry
		seenFiles  = make(map[string]struct{})
		dirsLeft   = searchCodeLiveScanMaxDirs
		truncated  = false
	)

	var walk func(dir string) error
	walk = func(dir string) error {
		if len(candidates) >= searchCodeLiveScanMaxFiles || dirsLeft <= 0 {
			truncated = true
			return nil
		}
		dirsLeft--
		entries, err := s.Repository.ListDirectoryAtTree(ctx, rootTreeID, dir)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil
			}
			return grpcError(err)
		}
		for _, entry := range entries {
			ep := cleanSearchRepoPath(entry.Path)
			if ep == "" {
				continue
			}
			if entry.Kind == "directory" {
				if !includeIgnored && codesearch.IsDefaultIgnoredDir(entry.Name) {
					continue
				}
				if err := walk(ep); err != nil {
					return err
				}
				if truncated {
					return nil
				}
				continue
			}
			if entry.Kind != "file" {
				continue
			}
			if _, dup := seenFiles[ep]; dup {
				continue
			}
			if entry.Size <= 0 || entry.Size > searchCodeLiveScanMaxBytes {
				continue
			}
			if !pathFilter(ep) {
				continue
			}
			if len(candidates) >= searchCodeLiveScanMaxFiles {
				truncated = true
				return nil
			}
			seenFiles[ep] = struct{}{}
			entry.Path = ep
			candidates = append(candidates, entry)
		}
		return nil
	}

	for _, prefix := range prefixes {
		entry, err := s.Repository.GetEntryAtTree(ctx, rootTreeID, prefix)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, false, grpcError(err)
		}
		if entry.Kind == "file" {
			ep := cleanSearchRepoPath(entry.Path)
			if _, dup := seenFiles[ep]; !dup && entry.Size > 0 && entry.Size <= searchCodeLiveScanMaxBytes && pathFilter(ep) {
				seenFiles[ep] = struct{}{}
				entry.Path = ep
				candidates = append(candidates, *entry)
			}
			continue
		}
		if err := walk(prefix); err != nil {
			return nil, false, err
		}
		if truncated {
			break
		}
	}

	if len(candidates) == 0 {
		return nil, truncated, nil
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Path < candidates[j].Path
	})

	perFile := make([][]*corev1.SearchCodeMatch, len(candidates))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(searchCodeLiveScanConc)
	for i, cand := range candidates {
		group.Go(func() error {
			rc, err := s.ObjectStore.Get(gctx, objectstore.BlobKey(cand.ContentHash), 0, 0)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return grpcError(err)
			}
			data, readErr := io.ReadAll(io.LimitReader(rc, searchCodeLiveScanMaxBytes+1))
			_ = rc.Close()
			if readErr != nil {
				return grpcError(readErr)
			}
			if len(data) == 0 || len(data) > searchCodeLiveScanMaxBytes {
				return nil
			}
			probe := data
			if len(probe) > 8192 {
				probe = probe[:8192]
			}
			if bytes.IndexByte(probe, 0) >= 0 {
				return nil
			}
			if len(fmPreds) > 0 {
				if _, ok := fileschema.MatchesFrontmatter(data, fmPreds); !ok {
					return nil
				}
				if query == "" {
					perFile[i] = []*corev1.SearchCodeMatch{firstFrontmatterMatch(cand.Path, string(data))}
					return nil
				}
			}
			perFile[i] = scanLinesForSearchMatches(cand.Path, string(data), query, re, caseSensitive, searchCodeMaxMatchesPerFile)
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, false, err
	}

	var matches []*corev1.SearchCodeMatch
	for _, fm := range perFile {
		for _, m := range fm {
			if len(matches) >= maxResults {
				truncated = true
				return matches, truncated, nil
			}
			matches = append(matches, m)
		}
	}
	return matches, truncated, nil
}

func isMarkdownSearchPath(repoPath string) bool {
	ext := strings.ToLower(path.Ext(repoPath))
	return ext == ".md" || ext == ".markdown" || ext == ".mdx"
}

func firstFrontmatterMatch(filePath, content string) *corev1.SearchCodeMatch {
	lines := strings.Split(content, "\n")
	for idx, raw := range lines {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if line == "" || line == "---" {
			continue
		}
		return &corev1.SearchCodeMatch{
			Path:   filePath,
			Line:   int32(idx + 1),
			Column: 1,
			Text:   trimSearchSnippet(line, searchCodeMaxSnippetRunes),
		}
	}
	return &corev1.SearchCodeMatch{
		Path:   filePath,
		Line:   1,
		Column: 1,
		Text:   "---",
	}
}

func scanLinesForSearchMatches(filePath, content, query string, re *regexp.Regexp, caseSensitive bool, maxPerFile int) []*corev1.SearchCodeMatch {
	var out []*corev1.SearchCodeMatch
	lineNo := 0
	for len(content) > 0 {
		lineNo++
		var line string
		if idx := strings.IndexByte(content, '\n'); idx >= 0 {
			line = content[:idx]
			content = content[idx+1:]
		} else {
			line = content
			content = ""
		}
		line = strings.TrimSuffix(line, "\r")
		col := -1
		if re != nil {
			if loc := re.FindStringIndex(line); loc != nil {
				col = loc[0] + 1
			}
		} else if caseSensitive {
			if idx := strings.Index(line, query); idx >= 0 {
				col = idx + 1
			}
		}
		if col > 0 {
			out = append(out, &corev1.SearchCodeMatch{
				Path:   filePath,
				Line:   int32(lineNo),
				Column: int32(col),
				Text:   trimSearchSnippet(line, searchCodeMaxSnippetRunes),
			})
			if maxPerFile > 0 && len(out) >= maxPerFile {
				break
			}
		}
	}
	return out
}

func (s *RepositoryService) attachSearchMatchSlices(ctx context.Context, subjectID string, fixedSlice *corev1.SliceRef, matches []*corev1.SearchCodeMatch) error {
	if len(matches) == 0 {
		return nil
	}
	if fixedSlice != nil {
		for _, m := range matches {
			m.Slice = &corev1.SliceRef{
				Account: fixedSlice.GetAccount(),
				Slice:   fixedSlice.GetSlice(),
			}
		}
		return nil
	}
	if s.Slices == nil {
		return nil
	}

	uniquePaths := make([]string, 0, len(matches))
	seenPaths := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if _, ok := seenPaths[m.Path]; !ok {
			seenPaths[m.Path] = struct{}{}
			uniquePaths = append(uniquePaths, m.Path)
		}
	}
	covering, err := s.Slices.CoveringIDsByPath(ctx, uniquePaths)
	if err != nil {
		return grpcError(err)
	}
	if len(covering) == 0 {
		return nil
	}

	p, hasPrincipal := authctx.PrincipalFrom(ctx)
	scopedKey := hasPrincipal && p.KeyID != "" && p.SubjectID == subjectID && p.HasSliceScope
	authorizer := authz.New(s.Auth)

	loadedSlices := make(map[string]*corev1.Slice)
	for _, ids := range covering {
		for _, id := range ids {
			if _, seen := loadedSlices[id]; seen {
				continue
			}
			if scopedKey && !p.AllowsSlice(id) {
				loadedSlices[id] = nil
				continue
			}
			sl, err := s.Slices.Get(ctx, id)
			if err != nil {
				if errors.Is(err, storage.ErrNotFound) {
					loadedSlices[id] = nil
					continue
				}
				return grpcError(err)
			}
			if sl.GetArchived() || authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil {
				loadedSlices[id] = nil
				continue
			}
			loadedSlices[id] = sl
		}
	}

	bestByPath := make(map[string]*corev1.SliceRef, len(uniquePaths))
	for _, mp := range uniquePaths {
		var best *corev1.Slice
		bestLen := -1
		for _, id := range covering[mp] {
			sl := loadedSlices[id]
			if sl == nil {
				continue
			}
			matchLen := longestIncludedPrefixLen(sl, mp)
			if matchLen < 0 {
				continue
			}
			if best == nil || preferSearchSlice(sl, matchLen, best, bestLen) {
				best = sl
				bestLen = matchLen
			}
		}
		if best != nil && best.GetRef() != nil {
			bestByPath[mp] = &corev1.SliceRef{
				Account: best.GetRef().GetAccount(),
				Slice:   best.GetRef().GetSlice(),
			}
		}
	}

	for _, m := range matches {
		if ref := bestByPath[m.Path]; ref != nil {
			m.Slice = &corev1.SliceRef{
				Account: ref.Account,
				Slice:   ref.Slice,
			}
		}
	}
	return nil
}

func longestIncludedPrefixLen(sl *corev1.Slice, p string) int {
	best := -1
	for _, raw := range sl.GetDefinition().GetIncludedPaths() {
		cp, err := repositoryReadPath(raw)
		if err == nil && repositoryPathContains(cp, p) && len(cp) > best {
			best = len(cp)
		}
	}
	return best
}

// preferSearchSlice prefers non-"home" slices over "home" when a dedicated
// project slice covers the path, then longer (more specific) included paths,
// then lexicographical account/slice for deterministic link targets.
func preferSearchSlice(a *corev1.Slice, aLen int, b *corev1.Slice, bLen int) bool {
	aHome := a.GetRef().GetSlice() == "home"
	bHome := b.GetRef().GetSlice() == "home"
	if aHome != bHome {
		return !aHome
	}
	if aLen != bLen {
		return aLen > bLen
	}
	aKey := a.GetRef().GetAccount() + ":" + a.GetRef().GetSlice()
	bKey := b.GetRef().GetAccount() + ":" + b.GetRef().GetSlice()
	return aKey < bKey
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

// parseSymbolSearchQuery parses structured symbol queries of the form
// `sym:<query> [kind:<kind>]` or `symbol:<query> [kind:<kind>]`.
func parseSymbolSearchQuery(raw string) (symQuery, kindFilter string, ok bool) {
	fields := strings.Fields(strings.TrimSpace(raw))
	if len(fields) == 0 {
		return "", "", false
	}
	hasSym := false
	for _, tok := range fields {
		lower := strings.ToLower(tok)
		switch {
		case strings.HasPrefix(lower, "sym:"):
			val := strings.TrimSpace(tok[len("sym:"):])
			if val == "" {
				return "", "", false
			}
			symQuery = val
			hasSym = true
		case strings.HasPrefix(lower, "symbol:"):
			val := strings.TrimSpace(tok[len("symbol:"):])
			if val == "" {
				return "", "", false
			}
			symQuery = val
			hasSym = true
		case strings.HasPrefix(lower, "kind:"):
			val := strings.TrimSpace(tok[len("kind:"):])
			if val == "" {
				return "", "", false
			}
			kindFilter = val
		default:
			return "", "", false
		}
	}
	if !hasSym {
		return "", "", false
	}
	return symQuery, kindFilter, true
}

func (s *RepositoryService) searchCodeSymbols(
	ctx context.Context,
	subjectID string,
	req *corev1.SearchCodeRequest,
	scope *searchCodeScope,
	commitID string,
	pathFilter func(repoPath string) bool,
	symQuery, symKind string,
	maxResults int,
) (*corev1.SearchCodeResponse, error) {
	// 1. Compiler-precise CodeIntel v3 SCIP symbol catalog lookup.
	if s.CodeIntel != nil {
		var targetSlices []*corev1.SliceRef
		if scope.fixedSlice != nil {
			targetSlices = []*corev1.SliceRef{scope.fixedSlice}
		} else if acct := strings.TrimSpace(req.GetAccount()); acct != "" && s.Slices != nil {
			if listed, _, err := s.Slices.ListSorted(ctx, acct, "all", "", "", 32, false, storage.SliceSortName); err == nil {
				var authorizer authz.Authorizer
				if s.Auth != nil {
					authorizer = authz.New(s.Auth)
				}
				for _, sl := range listed {
					if sl == nil || sl.GetRef() == nil {
						continue
					}
					if s.Auth != nil && authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil {
						continue
					}
					targetSlices = append(targetSlices, sl.GetRef())
				}
			}
		}

		type hitKey struct {
			path string
			line int32
			col  int32
		}
		seen := make(map[hitKey]struct{})
		var matches []*corev1.SearchCodeMatch
		truncated := false
		for _, sliceRef := range targetSlices {
			resp, err := s.CodeIntel.SearchSymbols(ctx, &corev1.SearchSymbolsRequest{
				Slice:      sliceRef,
				CommitId:   commitID,
				Query:      symQuery,
				Kind:       symKind,
				PathPrefix: req.GetPathPrefix(),
				Limit:      int32(maxResults + 1),
			})
			if err != nil || resp == nil {
				continue
			}
			if resp.GetTruncated() {
				truncated = true
			}
			for _, h := range resp.GetSymbols() {
				ep := cleanSearchRepoPath(h.GetPath())
				if !pathFilter(ep) {
					continue
				}
				k := hitKey{path: ep, line: h.GetStartLine(), col: h.GetStartCol()}
				if _, dup := seen[k]; dup {
					continue
				}
				seen[k] = struct{}{}
				text := strings.TrimSpace(h.GetSignature())
				if text == "" {
					if h.GetKind() != "" {
						text = h.GetKind() + " " + h.GetName()
					} else {
						text = h.GetName()
					}
				}
				matches = append(matches, &corev1.SearchCodeMatch{
					Path:   ep,
					Line:   h.GetStartLine(),
					Column: h.GetStartCol(),
					Text:   trimSearchSnippet(text, searchCodeMaxSnippetRunes),
					Slice:  sliceRef,
				})
				if len(matches) >= maxResults {
					truncated = true
					break
				}
			}
			if len(matches) >= maxResults {
				break
			}
		}
		if len(matches) > 0 {
			if err := s.attachSearchMatchSlices(ctx, subjectID, scope.fixedSlice, matches); err != nil {
				return nil, err
			}
			return &corev1.SearchCodeResponse{
				CommitId:    commitID,
				Matches:     matches,
				Truncated:   truncated,
				IndexSource: "codeintel",
			}, nil
		}
	}

	// 2. Fallback to stateless searchshard syntax-extracted symbols when no SCIP
	// index matched (e.g. unindexed slices or languages).
	if s.SearchIndex != nil {
		normKind, ok := codesearch.NormalizeKind(symKind)
		if !ok {
			return nil, status.Errorf(codes.InvalidArgument, "unsupported symbol kind %q", symKind)
		}
		res, used, err := s.SearchIndex.FindSymbolsAtCommit(ctx, commitID, searchshard.FindSymbolsRequest{
			Name:         symQuery,
			Kind:         normKind,
			PathPrefixes: scope.prefixes,
			PathFilter: func(normPath string) bool {
				return pathFilter("/" + strings.TrimLeft(normPath, "/"))
			},
			MaxResults: maxResults,
		})
		if err != nil {
			return nil, grpcError(err)
		}
		if used && res != nil {
			matches := make([]*corev1.SearchCodeMatch, 0, len(res.Symbols))
			for _, sym := range res.Symbols {
				ep := cleanSearchRepoPath("/" + strings.TrimLeft(sym.Path, "/"))
				text := strings.TrimSpace(sym.Signature)
				if text == "" {
					if sym.Kind != "" {
						text = sym.Kind + " " + sym.Name
					} else {
						text = sym.Name
					}
				}
				matches = append(matches, &corev1.SearchCodeMatch{
					Path:   ep,
					Line:   int32(sym.Line),
					Column: 1,
					Text:   trimSearchSnippet(text, searchCodeMaxSnippetRunes),
				})
			}
			if err := s.attachSearchMatchSlices(ctx, subjectID, scope.fixedSlice, matches); err != nil {
				return nil, err
			}
			return &corev1.SearchCodeResponse{
				CommitId:    commitID,
				Matches:     matches,
				Truncated:   res.Truncated,
				IndexSource: "searchshard-symbols",
			}, nil
		}
	}

	return &corev1.SearchCodeResponse{
		CommitId:    commitID,
		IndexSource: "codeintel",
	}, nil
}
