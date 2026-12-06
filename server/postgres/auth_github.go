package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/storage"
)

func githubIdentityAAD(subjectID, host string) []byte {
	return []byte("user_github_identity\x00" + subjectID + "\x00" + host)
}

func (s *AuthStore) sealGitHubToken(subjectID, host, token string) (string, error) {
	if s.Secrets == nil {
		return token, nil
	}
	return s.Secrets.SealWithAAD(token, githubIdentityAAD(subjectID, host))
}

func (s *AuthStore) openGitHubToken(subjectID, host, stored string) (string, error) {
	if s.Secrets == nil {
		if secretbox.IsSealed(stored) {
			return "", fmt.Errorf("cannot decrypt GitHub token without secret encryption key")
		}
		return stored, nil
	}
	return s.Secrets.OpenWithAAD(stored, githubIdentityAAD(subjectID, host))
}

func (s *AuthStore) UpsertGitHubIdentity(ctx context.Context, in storage.UpsertGitHubIdentityInput) (*storage.GitHubIdentity, error) {
	subjectID := strings.TrimSpace(in.SubjectID)
	if subjectID == "" {
		return nil, fmt.Errorf("%w: subject_id is required", ErrInvalid)
	}
	host, err := storage.NormalizeGitHubHost(in.Host)
	if err != nil {
		return nil, err
	}
	token := strings.TrimSpace(in.Token)
	if token == "" {
		return nil, fmt.Errorf("%w: token is required", ErrInvalid)
	}
	authKind := strings.TrimSpace(in.AuthKind)
	if authKind == "" {
		authKind = storage.GitHubAuthKindPAT
	}
	sealed, err := s.sealGitHubToken(subjectID, host, token)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	d := dialectForDB(s.db)
	upsertSQL := d.UpsertDoUpdateSQL(
		"user_github_identities",
		[]string{"subject_id", "host", "github_user_id", "github_login", "github_email", "auth_kind", "encrypted_token", "updated_at"},
		[]string{"subject_id", "host"},
		[]string{"github_user_id", "github_login", "github_email", "auth_kind", "encrypted_token", "updated_at"},
		1,
	)
	if _, err := s.db.ExecContext(
		ctx,
		upsertSQL,
		subjectID,
		host,
		in.GitHubUserID,
		strings.TrimSpace(in.GitHubLogin),
		strings.TrimSpace(in.GitHubEmail),
		authKind,
		sealed,
		now,
	); err != nil {
		return nil, err
	}
	return s.GetGitHubIdentity(ctx, subjectID, host)
}

func (s *AuthStore) GetGitHubIdentity(ctx context.Context, subjectID, host string) (*storage.GitHubIdentity, error) {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return nil, ErrNotFound
	}
	normHost, err := storage.NormalizeGitHubHost(host)
	if err != nil {
		return nil, err
	}
	var out storage.GitHubIdentity
	err = s.db.QueryRowContext(ctx, `
		select subject_id, host, github_user_id, github_login, github_email, auth_kind, updated_at
		from user_github_identities
		where subject_id = $1 and host = $2
	`, subjectID, normHost).Scan(
		&out.SubjectID, &out.Host, &out.GitHubUserID, &out.GitHubLogin, &out.GitHubEmail, &out.AuthKind, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (s *AuthStore) GetGitHubIdentityWithToken(ctx context.Context, subjectID, host string) (*storage.GitHubIdentityWithToken, error) {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return nil, ErrNotFound
	}
	normHost, err := storage.NormalizeGitHubHost(host)
	if err != nil {
		return nil, err
	}
	var out storage.GitHubIdentityWithToken
	var stored string
	err = s.db.QueryRowContext(ctx, `
		select subject_id, host, github_user_id, github_login, github_email, auth_kind, encrypted_token, updated_at
		from user_github_identities
		where subject_id = $1 and host = $2
	`, subjectID, normHost).Scan(
		&out.SubjectID, &out.Host, &out.GitHubUserID, &out.GitHubLogin, &out.GitHubEmail, &out.AuthKind, &stored, &out.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	plain, err := s.openGitHubToken(out.SubjectID, out.Host, stored)
	if err != nil {
		return nil, err
	}
	out.Token = plain
	return &out, nil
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
	_, err = s.db.ExecContext(ctx, `
		delete from user_github_identities
		where subject_id = $1 and host = $2
	`, subjectID, normHost)
	return err
}
