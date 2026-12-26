package service

import (
	"context"
	"sort"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/authz"
	"gitslice.io/gitslice/server/internal/blame"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type refPrefixGroup struct {
	refName  string
	prefixes []string
}

type listCommitFilters struct {
	refName                     string
	prefixes                    []string
	refGroups                   []refPrefixGroup
	entityRefs                  []storage.HistoryEntityRef
	includePrefixesWithEntities bool
	filtered                    bool
}

func (s *RepositoryService) listCommitFilters(ctx context.Context, subjectID string, req *corev1.ListCommitsRequest) (listCommitFilters, error) {
	var prefixes []string
	var resolvedSlice *corev1.Slice
	filtered := false
	if req.Slice != nil {
		filtered = true
		if req.Slice.Account == "" || req.Slice.Slice == "" {
			return listCommitFilters{}, status.Error(codes.InvalidArgument, "slice ref is required")
		}
		slice, err := resolveAuthorizedSlice(ctx, s.Auth, s.Slices, subjectID, req.Slice, authz.ActionRead)
		if err != nil {
			return listCommitFilters{}, err
		}
		resolvedSlice = slice
		for _, included := range slice.Definition.IncludedPaths {
			prefix, err := repositoryReadPath(included)
			if err != nil {
				return listCommitFilters{}, status.Error(codes.InvalidArgument, err.Error())
			}
			prefixes = append(prefixes, prefix)
		}
	}
	pathFilter := strings.TrimSpace(req.Path)
	resolveRef := func(accountHint string) (string, error) {
		if resolvedSlice != nil {
			return resolveSliceTargetRef(ctx, s.Auth, resolvedSlice, req.RefName)
		}
		if accountHint != "" {
			return resolveAccountTargetRef(ctx, s.Auth, accountHint, req.RefName)
		}
		requested := strings.TrimSpace(req.RefName)
		if requested == "" {
			return storage.DefaultTargetRef, nil
		}
		if requested == storage.DefaultTargetRef {
			return requested, nil
		}
		if account, ok := storage.ParseAccountMainRef(requested); ok {
			if err := s.authorizeAccountRefRead(ctx, subjectID, account); err != nil {
				return "", err
			}
			return requested, nil
		}
		return "", status.Errorf(codes.InvalidArgument, "target ref %q is not supported", requested)
	}
	if pathFilter == "" {
		if len(prefixes) == 0 {
			return s.unscopedAccountCommitFilters(ctx, subjectID, req.RefName, resolveRef)
		}
		refName, err := resolveRef("")
		if err != nil {
			return listCommitFilters{}, err
		}
		return listCommitFilters{refName: refName, prefixes: prefixes, filtered: filtered}, nil
	}
	p, err := repositoryReadPath(pathFilter)
	if err != nil {
		return listCommitFilters{}, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(prefixes) == 0 {
		if p == "/" {
			return s.unscopedAccountCommitFilters(ctx, subjectID, req.RefName, resolveRef)
		}
		if err := s.ensureRepositoryPathRead(ctx, subjectID, p); err != nil {
			return listCommitFilters{}, err
		}
		prefixes = []string{p}
	} else {
		prefixes = intersectPathPrefixes(p, prefixes)
	}
	refName, err := resolveRef(accountSlugForRepositoryPath(p))
	if err != nil {
		return listCommitFilters{}, err
	}
	filters := listCommitFilters{refName: refName, prefixes: prefixes, filtered: true}
	if p == "/" || (req.FollowMoves != nil && !req.GetFollowMoves()) || len(prefixes) == 0 {
		return filters, nil
	}
	refs, includePrefixes, err := s.historyEntityRefsForPathPrefixes(ctx, refName, p, prefixes)
	if err != nil {
		return listCommitFilters{}, err
	}
	if len(refs) == 0 {
		return filters, nil
	}
	filters.entityRefs = refs
	filters.includePrefixesWithEntities = includePrefixes
	return filters, nil
}

func intersectPathPrefixes(pathFilter string, prefixes []string) []string {
	if pathFilter == "/" {
		return prefixes
	}
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		switch {
		case repositoryPathContains(pathFilter, prefix):
			out = append(out, prefix)
		case repositoryPathContains(prefix, pathFilter):
			out = append(out, pathFilter)
		}
	}
	return out
}

// maxHistoryMoveTrackEntities caps how many descendant entities a directory
// history query expands for cross-move tracking. Larger directories fall back
// to indexed path-prefix history (ListCommitPageByPathPrefixes) instead of
// binding tens of thousands of entity IDs into SQL parameters.
const maxHistoryMoveTrackEntities = 256

func (s *RepositoryService) historyEntityRefsForPathPrefixes(ctx context.Context, refName, pathFilter string, prefixes []string) ([]storage.HistoryEntityRef, bool, error) {
	entities, err := s.Repository.CurrentPathEntitiesByPrefixesLimited(ctx, refName, prefixes, maxHistoryMoveTrackEntities+1)
	if err != nil {
		return nil, false, grpcError(err)
	}
	if len(entities) > maxHistoryMoveTrackEntities {
		return nil, false, nil
	}
	exactEntities, err := s.Repository.CurrentPathEntitiesByPaths(ctx, refName, []string{pathFilter})
	if err != nil {
		return nil, false, grpcError(err)
	}
	ancestorEntities, err := s.Repository.CurrentPathEntitiesByPaths(ctx, refName, ancestorRepositoryPaths(pathFilter))
	if err != nil {
		return nil, false, grpcError(err)
	}
	entities = append(entities, ancestorEntities...)
	seen := map[string]struct{}{}
	out := make([]storage.HistoryEntityRef, 0, len(entities))
	for _, entity := range entities {
		if entity.AccountID == "" || entity.EntityID == "" {
			continue
		}
		key := entity.AccountID + "\x00" + entity.EntityID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, storage.HistoryEntityRef{AccountID: entity.AccountID, EntityID: entity.EntityID})
	}
	includePrefixes := true
	for _, entity := range exactEntities {
		if entity.Path == pathFilter && entity.Kind == "file" {
			includePrefixes = false
			break
		}
	}
	if len(out) > 0 {
		expanded, err := s.Repository.ExpandEntityLineage(ctx, out, 16)
		if err != nil {
			return nil, false, grpcError(err)
		}
		if len(expanded) > 0 {
			out = expanded
		}
	}
	return out, includePrefixes, nil
}

func ancestorRepositoryPaths(p string) []string {
	p = strings.TrimRight(p, "/")
	if p == "" || p == "/" {
		return nil
	}
	segments := strings.Split(strings.Trim(p, "/"), "/")
	if len(segments) <= 1 {
		return nil
	}
	out := make([]string, 0, len(segments)-1)
	for i := 1; i < len(segments); i++ {
		out = append(out, "/"+strings.Join(segments[:i], "/"))
	}
	return out
}

func repositoryPathContains(prefix, p string) bool {
	if prefix == "/" {
		return true
	}
	prefix = strings.TrimRight(prefix, "/")
	p = strings.TrimRight(p, "/")
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

func (s *RepositoryService) unscopedAccountCommitFilters(
	ctx context.Context,
	subjectID, requestedRef string,
	resolveRef func(string) (string, error),
) (listCommitFilters, error) {
	accountPrefixes, err := s.readableAccountPrefixes(ctx, subjectID)
	if err != nil {
		return listCommitFilters{}, err
	}
	if len(accountPrefixes) == 0 {
		refName, err := resolveRef("")
		if err != nil {
			return listCommitFilters{}, err
		}
		return listCommitFilters{refName: refName, prefixes: nil, filtered: true}, nil
	}
	requested := strings.TrimSpace(requestedRef)
	if acct, ok := storage.ParseAccountMainRef(requested); ok {
		if err := s.authorizeAccountRefRead(ctx, subjectID, acct); err != nil {
			return listCommitFilters{}, err
		}
		acctPrefix := "/" + acct
		matched := make([]string, 0, len(accountPrefixes))
		for _, p := range accountPrefixes {
			if p == acctPrefix || strings.HasPrefix(p, acctPrefix+"/") {
				matched = append(matched, p)
			}
		}
		return listCommitFilters{refName: requested, prefixes: matched, filtered: true}, nil
	}
	if requested != "" && requested != storage.DefaultTargetRef {
		return listCommitFilters{}, status.Errorf(codes.InvalidArgument, "target ref %q is not supported", requested)
	}
	// Fan out across each readable account's authoritative target ref so
	// multi-account history works across per-account refs and survives
	// retirement of refs/global/main.
	byRef := make(map[string][]string)
	refOrder := make([]string, 0, len(accountPrefixes))
	for _, p := range accountPrefixes {
		acct := accountSlugForRepositoryPath(p)
		refName, err := resolveAccountTargetRef(ctx, s.Auth, acct, requested)
		if err != nil {
			return listCommitFilters{}, err
		}
		if _, seen := byRef[refName]; !seen {
			refOrder = append(refOrder, refName)
		}
		byRef[refName] = append(byRef[refName], p)
	}
	if len(refOrder) == 1 {
		refName := refOrder[0]
		return listCommitFilters{refName: refName, prefixes: byRef[refName], filtered: true}, nil
	}
	sort.Strings(refOrder)
	groups := make([]refPrefixGroup, 0, len(refOrder))
	for _, refName := range refOrder {
		groups = append(groups, refPrefixGroup{refName: refName, prefixes: byRef[refName]})
	}
	return listCommitFilters{
		refName:   groups[0].refName,
		prefixes:  accountPrefixes,
		refGroups: groups,
		filtered:  true,
	}, nil
}

func (s *RepositoryService) listCommitPage(ctx context.Context, refName string, filters listCommitFilters, limit int, token string) (*storage.CommitListPage, error) {
	if len(filters.refGroups) > 1 {
		return s.listMultiRefCommitPage(ctx, filters.refGroups, limit, token)
	}
	page, err := s.blameEngine().ListCommitPage(ctx, refName, blame.CommitFilters{
		Prefixes:                    filters.prefixes,
		EntityRefs:                  filters.entityRefs,
		IncludePrefixesWithEntities: filters.includePrefixesWithEntities,
		Filtered:                    filters.filtered,
	}, limit, token)
	if err != nil {
		return nil, grpcError(err)
	}
	return page, nil
}

func (s *RepositoryService) listMultiRefCommitPage(ctx context.Context, groups []refPrefixGroup, limit int, token string) (*storage.CommitListPage, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	if token != "" {
		if _, err := storage.DecodeCommitPageToken(token); err != nil {
			return nil, grpcError(err)
		}
	}
	engine := s.blameEngine()
	seen := make(map[string]*corev1.Commit)
	anyMore := false
	for _, g := range groups {
		page, err := engine.ListCommitPage(ctx, g.refName, blame.CommitFilters{
			Prefixes: g.prefixes,
			Filtered: true,
		}, limit, token)
		if err != nil {
			return nil, grpcError(err)
		}
		if page.NextPageToken != "" {
			anyMore = true
		}
		for _, c := range page.Commits {
			if c != nil && c.Id != "" {
				seen[c.Id] = c
			}
		}
	}
	merged := make([]*corev1.Commit, 0, len(seen))
	for _, c := range seen {
		merged = append(merged, c)
	}
	sort.Slice(merged, func(i, j int) bool {
		ti, erri := time.Parse(time.RFC3339Nano, merged[i].CreatedAt)
		tj, errj := time.Parse(time.RFC3339Nano, merged[j].CreatedAt)
		if erri == nil && errj == nil && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if merged[i].CreatedAt != merged[j].CreatedAt {
			return merged[i].CreatedAt > merged[j].CreatedAt
		}
		return merged[i].Id > merged[j].Id
	})
	hasMore := anyMore || len(merged) > limit
	if len(merged) > limit {
		merged = merged[:limit]
	}
	nextToken := ""
	if hasMore && len(merged) > 0 {
		var err error
		nextToken, err = storage.CommitPageTokenForCommit(merged[len(merged)-1])
		if err != nil {
			return nil, grpcError(err)
		}
	}
	return &storage.CommitListPage{Commits: merged, NextPageToken: nextToken}, nil
}
