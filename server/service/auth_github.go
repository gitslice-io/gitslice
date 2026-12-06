package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/gitmirror"
	"gitslice.io/gitslice/server/internal/outbound"
	"gitslice.io/gitslice/server/storage"
)

func githubIdentityToProto(id *storage.GitHubIdentity) *corev1.GitHubIdentity {
	if id == nil {
		return &corev1.GitHubIdentity{Host: storage.DefaultGitHubHost}
	}
	return &corev1.GitHubIdentity{
		Host:         id.Host,
		GithubUserId: id.GitHubUserID,
		GithubLogin:  id.GitHubLogin,
		GithubEmail:  id.GitHubEmail,
		AuthKind:     id.AuthKind,
		Connected:    true,
		UpdatedAt:    id.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

func (s *AuthService) SetGitHubIdentity(ctx context.Context, req *corev1.SetGitHubIdentityRequest) (*corev1.GitHubIdentity, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	host, err := storage.NormalizeGitHubHost(req.GetHost())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	token := strings.TrimSpace(req.GetToken())
	if token == "" {
		return nil, status.Error(codes.InvalidArgument, "token is required")
	}

	verify := s.GitHubUserVerifier
	if verify == nil {
		verify = func(ctx context.Context, host, token string) (*gitmirror.GitHubUserInfo, error) {
			return gitmirror.FetchGitHubUser(ctx, outbound.Policy{}, "", host, token)
		}
	}
	info, err := verify(ctx, host, token)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "could not verify GitHub token on %s: %v", host, err)
	}
	login := strings.TrimSpace(info.Login)
	if login == "" {
		login = strings.TrimSpace(req.GetGithubLogin())
	}
	email := strings.TrimSpace(info.Email)
	if reqEmail := strings.TrimSpace(req.GetGithubEmail()); reqEmail != "" && !strings.ContainsAny(reqEmail, "<>\r\n\x00") {
		email = reqEmail
	}
	saved, err := s.Auth.UpsertGitHubIdentity(ctx, storage.UpsertGitHubIdentityInput{
		SubjectID:    subjectID,
		Host:         host,
		GitHubUserID: info.ID,
		GitHubLogin:  login,
		GitHubEmail:  email,
		AuthKind:     storage.GitHubAuthKindPAT,
		Token:        token,
	})
	if err != nil {
		return nil, grpcError(err)
	}
	return githubIdentityToProto(saved), nil
}

func (s *AuthService) GetGitHubIdentity(ctx context.Context, req *corev1.GetGitHubIdentityRequest) (*corev1.GitHubIdentity, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	host, err := storage.NormalizeGitHubHost(req.GetHost())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	id, err := s.Auth.GetGitHubIdentity(ctx, subjectID, host)
	if errors.Is(err, storage.ErrNotFound) {
		return &corev1.GitHubIdentity{Host: host, Connected: false}, nil
	}
	if err != nil {
		return nil, grpcError(err)
	}
	return githubIdentityToProto(id), nil
}

func (s *AuthService) DeleteGitHubIdentity(ctx context.Context, req *corev1.DeleteGitHubIdentityRequest) (*corev1.Empty, error) {
	subjectID, err := requireSubject(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireUnrestrictedKey(ctx, subjectID); err != nil {
		return nil, err
	}
	host, err := storage.NormalizeGitHubHost(req.GetHost())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := s.Auth.DeleteGitHubIdentity(ctx, subjectID, host); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return nil, grpcError(err)
	}
	return &corev1.Empty{}, nil
}
