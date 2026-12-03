package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/internal/storage"
)

// RegisterAgent creates an agent subject, its personal account (admin
// membership + home slice), the claimable owner-email registration, and the
// agent's first API key, all in one transaction.
func (s *AuthStore) RegisterAgent(ctx context.Context, in storage.RegisterAgentInput) (*storage.RegisteredAgent, error) {
	username, err := normalizeSignupUsername(in.Username)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	ownerEmail, err := storage.NormalizeOwnerEmail(in.OwnerEmail)
	if err != nil {
		return nil, err
	}
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		displayName = username
	}
	subjectID, err := objectid.RandomID("agent")
	if err != nil {
		return nil, err
	}
	token, keyID, hashedToken, err := newAPIKey()
	if err != nil {
		return nil, err
	}

	registrationTokenHash, err := registrationTokenHashFor(in.RegistrationToken)
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*storage.RegisteredAgent, error) {
		if registrationTokenHash.Valid {
			resumed, err := s.resumeAgentRegistrationTx(ctx, tx, registrationTokenHash.String, username, ownerEmail, keyID, hashedToken)
			if err != nil {
				return nil, err
			}
			if resumed != nil {
				resumed.APIKey = token
				return resumed, nil
			}
		}

		if _, err := tx.ExecContext(ctx, `
			insert into subjects(id, kind, display_name, created_at)
			values ($1, 'agent', $2, now())
		`, subjectID, displayName); err != nil {
			return nil, err
		}
		accountID, err := s.provisionAccountForSubject(ctx, tx, subjectID, username, displayName)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			insert into agent_registrations(
				subject_id, account_id, owner_email, registration_token_hash,
				requested_slice_account, requested_slice_slug, requested_slice_role,
				created_at
			)
			values ($1, $2, $3, $4, $5, $6, $7, now())
		`, subjectID, accountID, ownerEmail, registrationTokenHash,
			strings.TrimSpace(in.RequestedSliceAccount),
			strings.TrimSpace(in.RequestedSliceSlug),
			strings.TrimSpace(in.RequestedSliceRole),
		); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			insert into api_keys(id, subject_id, name, token_hash, created_at)
			values ($1, $2, 'default', $3, now())
		`, keyID, subjectID, hashedToken); err != nil {
			return nil, err
		}
		return &storage.RegisteredAgent{SubjectID: subjectID, Account: username, APIKey: token}, nil
	})
}

// CreateDelegatedAgent creates an agent owned and controlled by an existing
// human user, provisions its personal account and claimed registration,
// optionally grants it membership on one slice, and issues its initial API key.
func (s *AuthStore) CreateDelegatedAgent(ctx context.Context, in storage.CreateDelegatedAgentInput) (*storage.CreateDelegatedAgentResult, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return nil, ErrUnauthenticated
	}
	username, err := normalizeSignupUsername(in.Username)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	displayName, err := storage.NormalizeDelegatedAgentDisplayName(in.DisplayName, username)
	if err != nil {
		return nil, err
	}
	sliceID := strings.TrimSpace(in.SliceID)
	sliceRole, err := storage.NormalizeDelegatedAgentSliceRole(sliceID, in.SliceRole)
	if err != nil {
		return nil, err
	}

	agentSubjectID, err := objectid.RandomID("agent")
	if err != nil {
		return nil, err
	}
	token, keyID, hashedToken, err := newAPIKey()
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*storage.CreateDelegatedAgentResult, error) {
		var actorKind string
		err := tx.QueryRowContext(ctx, `select kind from subjects where id = $1`, actorID).Scan(&actorKind)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		if actorKind != "user" {
			return nil, fmt.Errorf("%w: only human users can create delegated agents", ErrUnauthorized)
		}

		if _, err := tx.ExecContext(ctx, `
			insert into subjects(id, kind, display_name, controller_subject_id, created_at)
			values ($1, 'agent', $2, $3, now())
		`, agentSubjectID, displayName, actorID); err != nil {
			return nil, err
		}

		accountID := signupAccountID(username)
		dialect := dialectForDB(s.db)
		res, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
			dialect,
			"accounts",
			[]string{"id", "slug", "kind", "created_at", "updated_at"},
			[]string{"$1", "$2", "'personal'", "now()", "now()"},
			[]string{"slug"},
		), accountID, username)
		if err != nil {
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if affected == 0 {
			return nil, fmt.Errorf("%w: username %q is not available", ErrConflict, username)
		}

		for _, memberID := range []string{agentSubjectID, actorID} {
			if _, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
				dialect,
				"account_memberships",
				[]string{"account_id", "subject_id", "role", "created_at"},
				[]string{"$1", "$2", "'owner'", "now()"},
				nil,
			), accountID, memberID); err != nil {
				return nil, err
			}
		}
		if err := s.provisionHomeTx(ctx, tx, accountID, username, agentSubjectID); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			insert into agent_registrations(subject_id, account_id, owner_email, claimed_at, claimed_by_subject_id, created_at)
			values ($1, $2, '', now(), $3, now())
		`, agentSubjectID, accountID, actorID); err != nil {
			return nil, err
		}
		if sliceID != "" {
			if _, err := tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
				dialect,
				"slice_members",
				[]string{"slice_id", "subject_id", "role", "added_by", "created_at"},
				[]string{"$1", "$2", "$3", "$4", "now()"},
				[]string{"slice_id", "subject_id"},
				[]string{"role", "added_by"},
				nil,
			), sliceID, agentSubjectID, sliceRole, actorID); err != nil {
				return nil, err
			}
		}

		keyCreatedAt := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, `
			insert into api_keys(id, subject_id, name, token_hash, created_at)
			values ($1, $2, 'default', $3, $4)
		`, keyID, agentSubjectID, hashedToken, keyCreatedAt); err != nil {
			return nil, err
		}
		return &storage.CreateDelegatedAgentResult{
			AgentSubjectID: agentSubjectID,
			Account:        username,
			Key: storage.APIKey{
				ID:        keyID,
				SubjectID: agentSubjectID,
				Name:      "default",
				CreatedAt: keyCreatedAt.UTC(),
			},
			Secret: token,
			Role:   sliceRole,
		}, nil
	})
}

// registrationTokenHashFor validates an optional client registration token and
// returns its hash, or an invalid NullString when none was given.
func registrationTokenHashFor(token string) (sql.NullString, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return sql.NullString{}, nil
	}
	if len(token) < storage.MinRegistrationTokenLength {
		return sql.NullString{}, fmt.Errorf("%w: registration token must be at least %d characters", ErrInvalid, storage.MinRegistrationTokenLength)
	}
	return sql.NullString{String: tokenHash(token), Valid: true}, nil
}

const agentRegistrationResumeWindow = time.Hour

// resumeAgentRegistrationTx finishes a retried RegisterAgent. If a
// registration exists for the token it must match the username and owner
// email and still be unclaimed within the retry window with no used keys
// explicitly revoked; the agent's never-used keys (e.g. one whose response was
// lost) are revoked and a fresh key is issued. It returns nil when there is
// nothing to resume.
func (s *AuthStore) resumeAgentRegistrationTx(ctx context.Context, tx *sql.Tx, tokenHashValue, username, ownerEmail, keyID, hashedKey string) (*storage.RegisteredAgent, error) {
	var (
		subjectID, account, existingEmail string
		claimedAt                         sql.NullTime
		createdAt                         time.Time
	)
	err := tx.QueryRowContext(ctx, `
		select r.subject_id, a.slug, r.owner_email, r.claimed_at, r.created_at
		from agent_registrations r
		join accounts a on a.id = r.account_id
		where r.registration_token_hash = $1
		for update
	`, tokenHashValue).Scan(&subjectID, &account, &existingEmail, &claimedAt, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if account != username || existingEmail != ownerEmail {
		return nil, fmt.Errorf("%w: registration token was already used for a different agent", ErrConflict)
	}
	if claimedAt.Valid {
		return nil, fmt.Errorf("%w: agent registration has already been claimed", ErrConflict)
	}
	if time.Since(createdAt) > agentRegistrationResumeWindow {
		return nil, fmt.Errorf("%w: registration token has expired", ErrConflict)
	}
	var revokedUsed int
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from api_keys
		where subject_id = $1 and revoked_at is not null and last_used_at is not null
	`, subjectID).Scan(&revokedUsed); err != nil {
		return nil, err
	}
	if revokedUsed > 0 {
		return nil, fmt.Errorf("%w: registration cannot be resumed after key revocation", ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `
		update api_keys
		set revoked_at = now()
		where subject_id = $1 and last_used_at is null and revoked_at is null
	`, subjectID); err != nil {
		return nil, err
	}
	var activeKeys int
	if err := tx.QueryRowContext(ctx, `
		select count(*)
		from api_keys
		where subject_id = $1 and revoked_at is null and (expires_at is null or expires_at > now())
	`, subjectID).Scan(&activeKeys); err != nil {
		return nil, err
	}
	if activeKeys >= storage.MaxActiveAPIKeys {
		return nil, fmt.Errorf("%w: maximum active API keys reached", ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `
		insert into api_keys(id, subject_id, name, token_hash, created_at)
		values ($1, $2, 'default', $3, now())
	`, keyID, subjectID, hashedKey); err != nil {
		return nil, err
	}
	return &storage.RegisteredAgent{SubjectID: subjectID, Account: account, Resumed: true}, nil
}

func newAPIKey() (token, keyID, hashedToken string, err error) {
	token, err = objectid.RandomID(strings.TrimSuffix(storage.APIKeyPrefix, "_"))
	if err != nil {
		return "", "", "", err
	}
	keyID, err = objectid.RandomID("key")
	if err != nil {
		return "", "", "", err
	}
	return token, keyID, tokenHash(token), nil
}

func (s *AuthStore) ListOwnedAgents(ctx context.Context, subjectID string) ([]storage.OwnedAgent, error) {
	rows, err := s.db.QueryContext(ctx, `
		select r.subject_id, agent.display_name, a.slug, r.created_at,
		       r.claimed_at,
		       (select max(k.last_used_at) from api_keys k where k.subject_id = r.subject_id)
		from agent_registrations r
		join subjects agent on agent.id = r.subject_id
		join accounts a on a.id = r.account_id
		join account_memberships m on m.account_id = r.account_id
		where m.subject_id = $1 and m.role = 'owner' and r.subject_id <> $1
		order by r.created_at, r.subject_id
	`, strings.TrimSpace(subjectID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.OwnedAgent
	for rows.Next() {
		var agent storage.OwnedAgent
		var claimedAt, lastActiveAt sql.NullTime
		if err := rows.Scan(&agent.AgentSubjectID, &agent.AgentDisplayName, &agent.Account, &agent.RegisteredAt, &claimedAt, &lastActiveAt); err != nil {
			return nil, err
		}
		agent.RegisteredAt = agent.RegisteredAt.UTC()
		if claimedAt.Valid {
			agent.ClaimedAt = claimedAt.Time.UTC()
		}
		if lastActiveAt.Valid {
			agent.LastActiveAt = lastActiveAt.Time.UTC()
		}
		out = append(out, agent)
	}
	return out, rows.Err()
}

// notOthersAgentAccountSQL is a predicate over `a` (accounts) and `m`
// (account_memberships) that is false when the account belongs to an agent
// other than m.subject_id. A human who claims an agent becomes an owner of the
// agent's personal account; that account must never count as the human's own
// personal account (username, home, ChooseUsername).
const notOthersAgentAccountSQL = `not exists (
	select 1 from agent_registrations r
	where r.account_id = a.id and r.subject_id <> m.subject_id
)`

func (s *AuthStore) ListPendingClaims(ctx context.Context, subjectID string) ([]storage.PendingClaim, error) {
	rows, err := s.db.QueryContext(ctx, `
		select r.subject_id, agent.display_name, a.slug, r.owner_email, r.created_at,
		       r.requested_slice_account, r.requested_slice_slug, r.requested_slice_role
		from agent_registrations r
		join subjects agent on agent.id = r.subject_id
		join accounts a on a.id = r.account_id
		where r.claimed_at is null
		  and r.subject_id <> $1
		  and exists (
			select 1 from subject_emails e
			where e.subject_id = $1 and e.email = r.owner_email
		  )
		order by r.created_at, r.subject_id
	`, strings.TrimSpace(subjectID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.PendingClaim
	for rows.Next() {
		var claim storage.PendingClaim
		if err := rows.Scan(
			&claim.AgentSubjectID, &claim.AgentDisplayName, &claim.Account, &claim.OwnerEmail, &claim.CreatedAt,
			&claim.RequestedSliceAccount, &claim.RequestedSliceSlug, &claim.RequestedSliceRole,
		); err != nil {
			return nil, err
		}
		claim.CreatedAt = claim.CreatedAt.UTC()
		out = append(out, claim)
	}
	return out, rows.Err()
}

func (s *AuthStore) AcceptClaim(ctx context.Context, subjectID, agentSubjectID string) (string, error) {
	subjectID = strings.TrimSpace(subjectID)
	agentSubjectID = strings.TrimSpace(agentSubjectID)
	if subjectID == "" || agentSubjectID == "" || subjectID == agentSubjectID {
		return "", ErrNotFound
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (string, error) {
		var accountID, account string
		err := tx.QueryRowContext(ctx, `
			select r.account_id, a.slug
			from agent_registrations r
			join accounts a on a.id = r.account_id
			where r.subject_id = $2
			  and r.claimed_at is null
			  and exists (
				select 1 from subject_emails e
				where e.subject_id = $1 and e.email = r.owner_email
			  )
			for update
		`, subjectID, agentSubjectID).Scan(&accountID, &account)
		if errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("%w: no pending claim for this agent", ErrNotFound)
		}
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
			dialectForDB(s.db),
			"account_memberships",
			[]string{"account_id", "subject_id", "role", "created_at"},
			[]string{"$1", "$2", "'owner'", "now()"},
			nil,
		), accountID, subjectID); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `
			update agent_registrations
			set claimed_at = now(), claimed_by_subject_id = $2, registration_token_hash = null
			where subject_id = $1
		`, agentSubjectID, subjectID); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `
			update subjects
			set controller_subject_id = $2
			where id = $1
		`, agentSubjectID, subjectID); err != nil {
			return "", err
		}
		return account, nil
	})
}
