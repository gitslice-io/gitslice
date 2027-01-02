package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/storage"
)

type AuthStore struct {
	db             *sql.DB
	readPool       *sql.DB
	trees          *treestore.Store
	Secrets        *secretbox.Box
	perAccountRefs bool
	globalFreeze   *globalRefFreezeState
}

// SetPerAccountRefs enables or disables automatic per-account ref provisioning
// on newly created accounts.
func (s *AuthStore) SetPerAccountRefs(enabled bool) {
	if s != nil {
		s.perAccountRefs = enabled
	}
}

func (s *AuthStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

func (s *AuthStore) principalForAPIKey(ctx context.Context, token string) (*authctx.Principal, error) {
	var principal authctx.Principal
	var lastUsedAt sql.NullTime
	var parentKeyID sql.NullString
	var sliceIDsJSON, writePathsJSON string
	var keyAttestedModel, keyAttestedFamily, subjDefaultModel, subjDefaultFamily string
	d := dialectForDB(s.db)
	err := s.db.QueryRowContext(ctx, `
		select k.id, k.last_used_at, k.parent_key_id,
		       k.slice_ids is not null,
		       `+apiKeySliceIDsExpr(d, "k.")+`,
		       coalesce(k.max_role, ''),
		       `+apiKeyWritePathGlobsExpr(d, "k.")+`,
		       k.max_changesets, k.changesets_used, k.delegator_subject_id,
		       k.purpose, k.daemon_id, k.conversation_id,
		       k.attested_model, k.attested_model_family,
		       subjects.id, subjects.kind, coalesce(subjects.controller_subject_id, ''),
		       subjects.default_model, subjects.default_model_family
		from api_keys k
		join subjects on subjects.id = k.subject_id
		where k.token_hash = $1
		  and k.revoked_at is null
		  and (k.expires_at is null or k.expires_at > now())
	`, tokenHash(token)).Scan(
		&principal.KeyID, &lastUsedAt, &parentKeyID,
		&principal.HasSliceScope, &sliceIDsJSON, &principal.MaxRole,
		&writePathsJSON, &principal.MaxChangesets, &principal.ChangesetsUsed, &principal.DelegatorSubjectID,
		&principal.Purpose, &principal.DaemonID, &principal.ConversationID,
		&keyAttestedModel, &keyAttestedFamily,
		&principal.SubjectID, &principal.SubjectKind, &principal.ControllerSubjectID,
		&subjDefaultModel, &subjDefaultFamily,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(keyAttestedModel) != "" || strings.TrimSpace(keyAttestedFamily) != "" {
		principal.AttestedModel = strings.TrimSpace(keyAttestedModel)
		principal.AttestedModelFamily = strings.TrimSpace(keyAttestedFamily)
	} else {
		principal.AttestedModel = strings.TrimSpace(subjDefaultModel)
		principal.AttestedModelFamily = strings.TrimSpace(subjDefaultFamily)
	}
	// Delegated keys (with a parent_key_id) must have an unbroken, active,
	// non-revoked ancestor chain all the way to a root key.
	if parentKeyID.Valid {
		rootActive, err := verifyActiveAPIKeyChain(ctx, s.db, principal.KeyID, parentKeyID.String)
		if err != nil {
			return nil, err
		}
		if !rootActive {
			return nil, ErrUnauthenticated
		}
	}
	if principal.HasSliceScope {
		if err := json.Unmarshal([]byte(sliceIDsJSON), &principal.SliceIDs); err != nil {
			return nil, err
		}
		if principal.SliceIDs == nil {
			principal.SliceIDs = []string{}
		}
	}
	if err := json.Unmarshal([]byte(writePathsJSON), &principal.WritePathGlobs); err != nil {
		return nil, err
	}
	if len(principal.WritePathGlobs) == 0 {
		principal.WritePathGlobs = nil
	}
	if !lastUsedAt.Valid || time.Since(lastUsedAt.Time) >= apiKeyLastUsedGranularity {
		now := time.Now().UTC()
		staleBefore := now.Add(-apiKeyLastUsedGranularity)
		// Best effort: a failed usage stamp must not fail authentication.
		_, _ = s.db.ExecContext(ctx, `
			update api_keys
			set last_used_at = $2
			where id = $1
			  and (last_used_at is null or last_used_at < $3)
		`, principal.KeyID, now, staleBefore)
	}
	return &principal, nil
}

func (s *AuthStore) AuthenticateToken(ctx context.Context, token string) (*authctx.Principal, error) {
	if strings.HasPrefix(token, storage.APIKeyPrefix) {
		return s.principalForAPIKey(ctx, token)
	}
	var principal authctx.Principal
	err := s.db.QueryRowContext(ctx, `
		select subjects.id, subjects.kind, coalesce(subjects.controller_subject_id, ''),
		       subjects.default_model, subjects.default_model_family
		from sessions
		join subjects on subjects.id = sessions.subject_id
		where sessions.token_hash = $1
		  and sessions.revoked_at is null
		  and sessions.expires_at > now()
	`, tokenHash(token)).Scan(
		&principal.SubjectID, &principal.SubjectKind, &principal.ControllerSubjectID,
		&principal.AttestedModel, &principal.AttestedModelFamily,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	return &principal, nil
}

const webSessionTokenPrefix = "websess"

// CreateSession mints a new revocable session token for subjectID stored in
// the sessions table.
func (s *AuthStore) CreateSession(ctx context.Context, subjectID string, ttl time.Duration) (string, time.Time, error) {
	subjectID = strings.TrimSpace(subjectID)
	if subjectID == "" {
		return "", time.Time{}, ErrInvalid
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	token, sessionID, hashedToken, expiresAt, err := newSessionWithTTL(subjectID, webSessionTokenPrefix, ttl)
	if err != nil {
		return "", time.Time{}, err
	}
	if _, err := s.db.ExecContext(ctx, `
		insert into sessions(id, subject_id, token_hash, expires_at)
		values ($1, $2, $3, $4)
	`, sessionID, subjectID, hashedToken, expiresAt); err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// RevokeSession marks the session matching token as revoked. Missing or
// already-revoked tokens are ignored idempotently.
func (s *AuthStore) RevokeSession(ctx context.Context, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		update sessions
		set revoked_at = now()
		where token_hash = $1
		  and revoked_at is null
	`, tokenHash(token))
	return err
}

func (s *AuthStore) SubjectForToken(ctx context.Context, token string) (*Subject, error) {
	principal, err := s.AuthenticateToken(ctx, token)
	if err != nil {
		return nil, err
	}
	subjects, err := s.SubjectsByIDs(ctx, []string{principal.SubjectID})
	if err != nil {
		return nil, err
	}
	if subj, ok := subjects[principal.SubjectID]; ok {
		return &subj, nil
	}
	return &Subject{
		ID:                  principal.SubjectID,
		Kind:                principal.SubjectKind,
		ControllerSubjectID: principal.ControllerSubjectID,
	}, nil
}

func (s *AuthStore) SubjectsByIDs(ctx context.Context, subjectIDs []string) (map[string]storage.Subject, error) {
	return querySubjectsByIDs(ctx, s.db, subjectIDs)
}

func (s *AuthStore) EnsureAccountMember(ctx context.Context, subjectID, accountSlug string) error {
	_, err := s.AccountRole(ctx, subjectID, accountSlug)
	return err
}

func (s *AuthStore) AccountRole(ctx context.Context, subjectID, accountSlug string) (string, error) {
	var role string
	err := s.db.QueryRowContext(ctx, `
		select m.role
		from account_memberships m
		join accounts a on a.id = m.account_id
		where a.slug = $1 and m.subject_id = $2
		order by case m.role
			when 'owner' then 1
			when 'admin' then 2
			when 'writer' then 3
			when 'member' then 4
			when 'contributor' then 5
			when 'reader' then 6
			when 'guest' then 7
			else 8
		end
		limit 1
	`, accountSlug, subjectID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnauthorized
	}
	if err != nil {
		return "", err
	}
	return role, nil
}

func (s *AuthStore) ListSubjectAccountSlugs(ctx context.Context, subjectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		select a.slug
		from account_memberships m
		join accounts a on a.id = m.account_id
		where m.subject_id = $1
		order by
			-- The caller's own personal account comes first, whether the
			-- subject is a seeded user, an external login or an agent;
			-- callers such as daemon registration key off it. Agent accounts
			-- the caller claimed come last.
			case
				when a.kind = 'personal' and `+notOthersAgentAccountSQL+` then 0
				when not (`+notOthersAgentAccountSQL+`) then 2
				else 1
			end,
			a.slug
	`, subjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, err
		}
		out = append(out, slug)
	}
	return out, rows.Err()
}

func (s *AuthStore) ExternalIdentity(ctx context.Context, subjectID string) (string, string, error) {
	var provider, externalID string
	err := s.db.QueryRowContext(ctx, `
		select coalesce(external_provider, ''), coalesce(external_subject, '')
		from subjects
		where id = $1
	`, strings.TrimSpace(subjectID)).Scan(&provider, &externalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", err
	}
	return provider, externalID, nil
}

func (s *AuthStore) VerifiedEmails(ctx context.Context, subjectID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		select email from subject_emails where subject_id = $1 order by email
	`, strings.TrimSpace(subjectID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var email string
		if err := rows.Scan(&email); err != nil {
			return nil, err
		}
		out = append(out, email)
	}
	return out, rows.Err()
}

func (s *AuthStore) SetVerifiedEmails(ctx context.Context, subjectID, source string, emails []string) error {
	subjectID = strings.TrimSpace(subjectID)
	source = strings.TrimSpace(source)
	if subjectID == "" || source == "" {
		return fmt.Errorf("%w: subject and source are required", ErrInvalid)
	}
	normalized := storage.NormalizeEmails(emails)

	d := dialectForDB(s.db)
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		if len(normalized) == 0 {
			if _, err := tx.ExecContext(ctx, `
				delete from subject_emails
				where subject_id = $1 and source = $2
			`, subjectID, source); err != nil {
				return err
			}
		} else {
			inSQL, inArgs := inClauseStrings(3, normalized)
			delArgs := append([]any{subjectID, source}, inArgs...)
			if _, err := tx.ExecContext(ctx, `
				delete from subject_emails
				where subject_id = $1 and source = $2 and email not in (`+inSQL+`)
			`, delArgs...); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		upsertSQL := d.UpsertDoUpdateSQL(
			"subject_emails",
			[]string{"subject_id", "email", "source", "verified_at"},
			[]string{"subject_id", "email"},
			[]string{"source", "verified_at"},
			1,
		)
		for _, email := range normalized {
			if _, err := tx.ExecContext(ctx, upsertSQL, subjectID, email, source, now); err != nil {
				return err
			}
		}
		return nil
	})
}
