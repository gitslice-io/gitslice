package storage

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	// DefaultGitHubHost is the canonical host for github.com credentials.
	DefaultGitHubHost = "github.com"

	// GitHubAuthKindPAT marks a user-supplied personal access token.
	GitHubAuthKindPAT = "pat"
)

// NormalizeGitHubHost normalizes a GitHub host name (or HTTPS URL) to a
// canonical lowercase host (defaulting empty to "github.com").
func NormalizeGitHubHost(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return DefaultGitHubHost, nil
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || strings.TrimSpace(u.Host) == "" {
			return "", fmt.Errorf("%w: invalid GitHub host %q", ErrInvalid, raw)
		}
		s = u.Host
	}
	s = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(s)), "/")
	if s == "" || strings.ContainsAny(s, "/\\ \t\r\n?#@") {
		return "", fmt.Errorf("%w: invalid GitHub host %q", ErrInvalid, raw)
	}
	if s == "www.github.com" {
		s = DefaultGitHubHost
	}
	return s, nil
}

// GitHubIdentity describes a subject's linked GitHub account on a host
// (without exposing the stored token).
type GitHubIdentity struct {
	SubjectID    string
	Host         string
	GitHubUserID int64
	GitHubLogin  string
	GitHubEmail  string
	AuthKind     string
	UpdatedAt    time.Time
}

// GitHubIdentityWithToken includes the decrypted personal access token for
// server-side Git push and GitHub PR API calls.
type GitHubIdentityWithToken struct {
	GitHubIdentity
	Token string
}

// UpsertGitHubIdentityInput stores or replaces a subject's GitHub identity.
type UpsertGitHubIdentityInput struct {
	SubjectID    string
	Host         string
	GitHubUserID int64
	GitHubLogin  string
	GitHubEmail  string
	AuthKind     string
	Token        string
}

// GitHubIdentityStore manages encrypted per-subject GitHub identities.
type GitHubIdentityStore interface {
	UpsertGitHubIdentity(ctx context.Context, in UpsertGitHubIdentityInput) (*GitHubIdentity, error)
	GetGitHubIdentity(ctx context.Context, subjectID, host string) (*GitHubIdentity, error)
	GetGitHubIdentityWithToken(ctx context.Context, subjectID, host string) (*GitHubIdentityWithToken, error)
	DeleteGitHubIdentity(ctx context.Context, subjectID, host string) error
}
