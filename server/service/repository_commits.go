package service

import (
	"context"
	"fmt"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/commitgraph"
	"gitslice.io/gitslice/server/storage"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type commitGraphProvider interface {
	CommitGraph() *commitgraph.IdDag
}

// CommitGraph returns the in-memory segmented changelog attached to the
// repository store, if any.
func (s *RepositoryService) CommitGraph() *commitgraph.IdDag {
	if s == nil || s.Repository == nil {
		return nil
	}
	if provider, ok := s.Repository.(commitGraphProvider); ok {
		return provider.CommitGraph()
	}
	return nil
}

// IsCommitAncestor reports whether ancestorID is an ancestor of descendantID,
// using the in-memory IdDag when available and transparently falling back to
// storage queries when either commit is not yet in the graph.
func (s *RepositoryService) IsCommitAncestor(ctx context.Context, ancestorID, descendantID string) (bool, error) {
	if s == nil || s.Repository == nil {
		return false, storage.ErrNotFound
	}
	if repo, ok := s.Repository.(*commitgraph.Repository); ok {
		return repo.IsAncestor(ctx, ancestorID, descendantID)
	}
	return commitgraph.WrapRepository(s.Repository, s.CommitGraph()).IsAncestor(ctx, ancestorID, descendantID)
}

// MergeBaseCommits returns a lowest common ancestor (merge base) of commits a
// and b, using the in-memory IdDag when available and falling back to storage.
func (s *RepositoryService) MergeBaseCommits(ctx context.Context, a, b string) (string, error) {
	if s == nil || s.Repository == nil {
		return "", storage.ErrNotFound
	}
	if repo, ok := s.Repository.(*commitgraph.Repository); ok {
		return repo.MergeBase(ctx, a, b)
	}
	return commitgraph.WrapRepository(s.Repository, s.CommitGraph()).MergeBase(ctx, a, b)
}

// CommitRange returns commits reachable from toID excluding fromID, using the
// in-memory IdDag when available and falling back to storage.
func (s *RepositoryService) CommitRange(ctx context.Context, fromID, toID string) ([]string, error) {
	if s == nil || s.Repository == nil {
		return nil, storage.ErrNotFound
	}
	if repo, ok := s.Repository.(*commitgraph.Repository); ok {
		return repo.Range(ctx, fromID, toID)
	}
	return commitgraph.WrapRepository(s.Repository, s.CommitGraph()).Range(ctx, fromID, toID)
}

// CommitAncestry returns up to limit first-parent ancestors starting at
// startCommitID, accelerated by the in-memory IdDag when wrapped.
func (s *RepositoryService) CommitAncestry(ctx context.Context, startCommitID string, limit int) ([]string, error) {
	if s == nil || s.Repository == nil {
		return nil, storage.ErrNotFound
	}
	return s.Repository.CommitAncestry(ctx, startCommitID, limit)
}

func (s *RepositoryService) observeCommitsInGraph(commits ...*corev1.Commit) {
	dag := s.CommitGraph()
	if dag == nil || len(commits) == 0 {
		return
	}
	// Insert in reverse order (oldest first when coming from newest-first pages)
	// so parent commits land before children whenever possible.
	for i := len(commits) - 1; i >= 0; i-- {
		c := commits[i]
		if c == nil || c.Id == "" || dag.HasCommit(c.Id) {
			continue
		}
		_ = dag.AddCommit(c.Id, c.ParentIds)
	}
}

func (s *RepositoryService) GetCommit(ctx context.Context, req *corev1.GetCommitRequest) (*corev1.Commit, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	commit, err := s.Repository.GetCommit(ctx, req.CommitId)
	if err != nil {
		return nil, grpcError(err)
	}
	if err := s.ensureCommitRead(ctx, subjectID, commit); err != nil {
		return nil, err
	}
	if err := s.resolveCommitAuthors(ctx, commit); err != nil {
		return nil, grpcError(err)
	}
	s.observeCommitsInGraph(commit)
	return commit, nil
}

// attachGitImports sets Commit.git_import on commits published by a Git
// import, so clients can show the original author, date and message.
func (s *RepositoryService) attachGitImports(ctx context.Context, commits ...*corev1.Commit) error {
	ids := make([]string, 0, len(commits))
	for _, commit := range commits {
		if commit != nil && commit.Id != "" {
			ids = append(ids, commit.Id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	imports, err := s.Repository.GitImportsForCommits(ctx, ids)
	if err != nil {
		return err
	}
	for _, commit := range commits {
		if commit == nil {
			continue
		}
		if record, ok := imports[commit.Id]; ok {
			commit.GitImport = gitImportInfo(record)
		}
	}
	return nil
}

// attachChangesets sets Commit.changeset_id, so clients can link a commit to
// the changeset that landed it (commits have no web page of their own).
func (s *RepositoryService) attachChangesets(ctx context.Context, commits ...*corev1.Commit) error {
	ids := make([]string, 0, len(commits))
	for _, commit := range commits {
		if commit != nil && commit.Id != "" {
			ids = append(ids, commit.Id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	landed, err := s.Repository.ChangesetsForCommits(ctx, ids)
	if err != nil {
		return err
	}
	for _, commit := range commits {
		if commit != nil {
			commit.ChangesetId = landed[commit.Id]
		}
	}
	return nil
}

func gitImportInfo(record storage.GitImportedCommitRecord) *corev1.GitImportInfo {
	return &corev1.GitImportInfo{
		GitCommitId: record.GitCommitID,
		AuthorName:  record.AuthorName,
		AuthorEmail: record.AuthorEmail,
		AuthoredAt:  record.AuthoredAt,
		Message:     record.FullMessage,
	}
}

// resolveCommitAuthors rewrites each Commit.Author from the internal subject id
// to the author's username (personal account slug). Authors that don't resolve
// to a personal account (e.g. imported git authors, system commits) are left
// unchanged so the response still carries a stable identifier.
func (s *RepositoryService) resolveCommitAuthors(ctx context.Context, commits ...*corev1.Commit) error {
	seen := map[string]struct{}{}
	var subjectIDs []string
	for _, commit := range commits {
		if commit == nil {
			continue
		}
		author := strings.TrimSpace(commit.Author)
		if author == "" {
			continue
		}
		if _, ok := seen[author]; ok {
			continue
		}
		seen[author] = struct{}{}
		subjectIDs = append(subjectIDs, author)
	}
	// The three lookups read only ids and write different fields, so they run
	// together: each is a storage round trip.
	var usernames map[string]string
	var group errgroup.Group
	group.Go(func() error { return s.attachGitImports(ctx, commits...) })
	group.Go(func() error { return s.attachChangesets(ctx, commits...) })
	if len(subjectIDs) > 0 {
		group.Go(func() error {
			var err error
			usernames, err = newSubjectDirectory(s.Auth).usernames(ctx, subjectIDs...)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	for _, commit := range commits {
		if commit == nil {
			continue
		}
		if username := usernames[commit.Author]; username != "" {
			commit.Author = username
		}
	}
	return nil
}

func (s *RepositoryService) ResolveCommit(ctx context.Context, req *corev1.ResolveCommitRequest) (*corev1.ResolveCommitResponse, error) {
	subjectID := optionalSubject(ctx)
	idPrefix, matchedPrefix, err := normalizeCommitIDPrefix(req.CommitId)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	filters, err := s.listCommitFilters(ctx, subjectID, &corev1.ListCommitsRequest{
		RefName:     req.RefName,
		Path:        req.Path,
		Slice:       req.Slice,
		FollowMoves: req.FollowMoves,
	})
	if err != nil {
		return nil, err
	}
	if filters.filtered && len(filters.prefixes) == 0 && len(filters.entityRefs) == 0 {
		return nil, status.Error(codes.NotFound, "commit not found")
	}
	var candidates []*corev1.Commit
	if len(filters.refGroups) > 1 {
		seen := make(map[string]struct{})
		for _, g := range filters.refGroups {
			found, err := s.Repository.ResolveCommitCandidates(ctx, storage.CommitResolveFilter{
				RefName:      g.refName,
				IDPrefix:     idPrefix,
				PathPrefixes: g.prefixes,
				Limit:        4,
			})
			if err != nil {
				return nil, grpcError(err)
			}
			for _, c := range found {
				if c == nil || c.Id == "" {
					continue
				}
				if _, dup := seen[c.Id]; dup {
					continue
				}
				seen[c.Id] = struct{}{}
				candidates = append(candidates, c)
				if len(candidates) >= 4 {
					break
				}
			}
			if len(candidates) >= 4 {
				break
			}
		}
	} else {
		candidates, err = s.Repository.ResolveCommitCandidates(ctx, storage.CommitResolveFilter{
			RefName:                     filters.refName,
			IDPrefix:                    idPrefix,
			PathPrefixes:                filters.prefixes,
			EntityRefs:                  filters.entityRefs,
			IncludePrefixesWithEntities: filters.includePrefixesWithEntities,
			Limit:                       4,
		})
		if err != nil {
			return nil, grpcError(err)
		}
	}
	switch len(candidates) {
	case 0:
		return nil, status.Error(codes.NotFound, "commit not found")
	case 1:
		if err := s.resolveCommitAuthors(ctx, candidates[0]); err != nil {
			return nil, grpcError(err)
		}
		return &corev1.ResolveCommitResponse{Commit: candidates[0], MatchedPrefix: matchedPrefix}, nil
	default:
		ids := make([]string, 0, len(candidates))
		for _, commit := range candidates {
			ids = append(ids, shortCommitIDForMessage(commit.Id))
		}
		return nil, status.Errorf(codes.FailedPrecondition, "COMMIT_PREFIX_AMBIGUOUS: commit prefix %s matched multiple commits: %s", matchedPrefix, strings.Join(ids, ", "))
	}
}

func (s *RepositoryService) ListCommits(ctx context.Context, req *corev1.ListCommitsRequest) (*corev1.ListCommitsResponse, error) {
	subjectID := optionalSubject(ctx)
	filters, err := s.listCommitFilters(ctx, subjectID, req)
	if err != nil {
		return nil, err
	}
	page, err := s.listCommitPage(ctx, filters.refName, filters, int(req.Limit), req.PageToken)
	if err != nil {
		return nil, err
	}
	if err := s.resolveCommitAuthors(ctx, page.Commits...); err != nil {
		return nil, grpcError(err)
	}
	s.observeCommitsInGraph(page.Commits...)
	return &corev1.ListCommitsResponse{Commits: page.Commits, NextPageToken: page.NextPageToken}, nil
}

func normalizeCommitIDPrefix(value string) (idPrefix string, matchedPrefix string, err error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", "", fmt.Errorf("commit id is required")
	}
	hexPart := value
	if strings.HasPrefix(value, "sha256:") {
		hexPart = strings.TrimPrefix(value, "sha256:")
	}
	if len(hexPart) < 8 {
		return "", "", fmt.Errorf("commit id prefix must be at least 8 hex characters")
	}
	if len(hexPart) > 64 {
		return "", "", fmt.Errorf("commit id prefix must be at most 64 hex characters")
	}
	for _, r := range hexPart {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			continue
		}
		return "", "", fmt.Errorf("commit id prefix must contain only hex characters")
	}
	prefix := "sha256:" + hexPart
	return prefix, prefix, nil
}

func shortCommitIDForMessage(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}
