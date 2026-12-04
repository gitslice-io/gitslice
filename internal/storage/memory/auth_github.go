package memory

import (
	"context"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/storage"
)

func (s *AuthStore) UpsertGitHubIdentity(ctx context.Context, in storage.UpsertGitHubIdentityInput) (*storage.GitHubIdentity, error) {
	subjectID := strings.TrimSpace(in.SubjectID)
	if subjectID == "" {
		return nil, storage.ErrInvalid
	}
	host, err := storage.NormalizeGitHubHost(in.Host)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return nil, storage.ErrInvalid
	}
	authKind := strings.TrimSpace(in.AuthKind)
	if authKind == "" {
		authKind = storage.GitHubAuthKindPAT
	}

	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.githubIdentities == nil {
		s.b.githubIdentities = map[string]map[string]storage.GitHubIdentityWithToken{}
	}
	if s.b.githubIdentities[subjectID] == nil {
		s.b.githubIdentities[subjectID] = map[string]storage.GitHubIdentityWithToken{}
	}
	rec := storage.GitHubIdentityWithToken{
		GitHubIdentity: storage.GitHubIdentity{
			SubjectID:    subjectID,
			Host:         host,
			GitHubUserID: in.GitHubUserID,
			GitHubLogin:  strings.TrimSpace(in.GitHubLogin),
			GitHubEmail:  strings.TrimSpace(in.GitHubEmail),
			AuthKind:     authKind,
			UpdatedAt:    time.Now().UTC(),
		},
		Token: token,
	}
	s.b.githubIdentities[subjectID][host] = rec
	meta := rec.GitHubIdentity
	return &meta, nil
}

func (s *AuthStore) GetGitHubIdentity(ctx context.Context, subjectID, host string) (*storage.GitHubIdentity, error) {
	withToken, err := s.GetGitHubIdentityWithToken(ctx, subjectID, host)
	if err != nil {
		return nil, err
	}
	meta := withToken.GitHubIdentity
	return &meta, nil
}

func (s *AuthStore) GetGitHubIdentityWithToken(ctx context.Context, subjectID, host string) (*storage.GitHubIdentityWithToken, error) {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return nil, storage.ErrNotFound
	}
	normHost, err := storage.NormalizeGitHubHost(host)
	if err != nil {
		return nil, err
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	byHost := s.b.githubIdentities[subjectID]
	if byHost == nil {
		return nil, storage.ErrNotFound
	}
	rec, ok := byHost[normHost]
	if !ok {
		return nil, storage.ErrNotFound
	}
	copied := rec
	return &copied, nil
}

func (s *AuthStore) DeleteGitHubIdentity(ctx context.Context, subjectID, host string) error {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return storage.ErrNotFound
	}
	normHost, err := storage.NormalizeGitHubHost(host)
	if err != nil {
		return err
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if byHost := s.b.githubIdentities[subjectID]; byHost != nil {
		delete(byHost, normHost)
		if len(byHost) == 0 {
			delete(s.b.githubIdentities, subjectID)
		}
	}
	return nil
}
