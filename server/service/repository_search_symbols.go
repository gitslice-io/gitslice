package service

import (
	"context"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"gitslice.io/gitslice/contracts/codesearch"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/searchshard"
	"gitslice.io/gitslice/server/storage"
)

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
			targetSlices = s.readableAccountSlicesForSymbolSearch(ctx, subjectID, acct)
		} else if acct := singleAccountForPaths(scope.prefixes); acct != "" && s.Slices != nil {
			targetSlices = s.readableAccountSlicesForSymbolSearch(ctx, subjectID, acct)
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

func (s *RepositoryService) readableAccountSlicesForSymbolSearch(ctx context.Context, subjectID, acct string) []*corev1.SliceRef {
	listed, _, err := s.Slices.ListSorted(ctx, acct, "all", "", "", 32, false, storage.SliceSortName)
	if err != nil {
		return nil
	}
	var authorizer authz.Authorizer
	if s.Auth != nil {
		authorizer = authz.New(s.Auth)
	}
	var targetSlices []*corev1.SliceRef
	for _, sl := range listed {
		if sl == nil || sl.GetRef() == nil {
			continue
		}
		if s.Auth != nil && authorizer.Authorize(ctx, subjectID, sl, authz.ActionRead) != nil {
			continue
		}
		targetSlices = append(targetSlices, sl.GetRef())
	}
	return targetSlices
}
