package service

import (
	"context"
	"errors"
	"path"
	"sort"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const searchCodeAccountSliceLimit = 500

type searchCodeScope struct {
	prefixes   []string
	fixedSlice *corev1.SliceRef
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
