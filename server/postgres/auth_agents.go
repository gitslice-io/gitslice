package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gitslice.io/gitslice/contracts/model"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/server/storage"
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
		defaultTargetRef, err := initialAccountTargetRef(username, s.perAccountRefs)
		if err != nil {
			return nil, err
		}
		if err := s.globalFreeze.check("create_delegated_agent", defaultTargetRef, username, accountID); err != nil {
			return nil, err
		}
		dialect := dialectForDB(s.db)
		res, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
			dialect,
			"accounts",
			[]string{"id", "slug", "kind", "default_target_ref", "created_at", "updated_at"},
			[]string{"$1", "$2", "'personal'", "$3", "now()", "now()"},
			[]string{"slug"},
		), accountID, username, defaultTargetRef)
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
		if err := s.provisionHomeTx(ctx, tx, accountID, username, agentSubjectID, true); err != nil {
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

// EnrollAgent creates an agent subject directly enrolled in an existing account
// without creating a separate personal account or claim flow, optionally grants
// slice memberships, and mints its initial scoped capability API key.
func (s *AuthStore) EnrollAgent(ctx context.Context, in storage.EnrollAgentInput) (*storage.EnrollAgentResult, error) {
	actorID := strings.TrimSpace(in.ActorID)
	if actorID == "" {
		return nil, ErrUnauthenticated
	}
	account := strings.ToLower(strings.TrimSpace(in.Account))
	if account == "" {
		return nil, fmt.Errorf("%w: account is required", ErrInvalid)
	}
	name, err := normalizeSignupUsername(in.Name)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	displayName, err := storage.NormalizeDelegatedAgentDisplayName(in.DisplayName, name)
	if err != nil {
		return nil, err
	}
	role, err := storage.NormalizeEnrollAgentRole(in.Role)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	normalized, err := storage.NormalizeCreateAPIKeyInput(storage.CreateAPIKeyInput{
		ActorID:            actorID,
		Name:               "default",
		HasSliceScope:      in.HasSliceScope,
		SliceIDs:           in.SliceIDs,
		WritePathGlobs:     in.WritePathGlobs,
		MaxChangesets:      in.MaxChangesets,
		DelegatorSubjectID: actorID,
		ExpiresAt:          in.ExpiresAt,
	}, now)
	if err != nil {
		return nil, err
	}
	agentSubjectID, err := objectid.RandomID("agent")
	if err != nil {
		return nil, err
	}
	secret, keyID, hashedToken, err := newAPIKey()
	if err != nil {
		return nil, err
	}

	return inTx(ctx, s.db, func(tx *sql.Tx) (*storage.EnrollAgentResult, error) {
		var actorKind string
		err := tx.QueryRowContext(ctx, `select kind from subjects where id = $1`, actorID).Scan(&actorKind)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		if actorKind != "user" {
			return nil, fmt.Errorf("%w: only human users can enroll agents", ErrUnauthorized)
		}

		var accountID string
		err = tx.QueryRowContext(ctx, `select id from accounts where slug = $1`, account).Scan(&accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: account %q not found", ErrNotFound, account)
		}
		if err != nil {
			return nil, err
		}

		var actorRole string
		err = tx.QueryRowContext(ctx, `
			select role from account_memberships
			where account_id = $1 and subject_id = $2
			order by case role
				when 'owner' then 1
				when 'admin' then 2
				else 3
			end
			limit 1
		`, accountID, actorID).Scan(&actorRole)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: account owner or admin role required", ErrUnauthorized)
		}
		if err != nil {
			return nil, err
		}
		if actorRole != "owner" && actorRole != "admin" {
			return nil, fmt.Errorf("%w: account owner or admin role required", ErrUnauthorized)
		}

		externalSubject := account + "/" + name
		var existingID string
		err = tx.QueryRowContext(ctx, `
			select id from subjects
			where external_provider = 'account_agent' and external_subject = $1
			limit 1
		`, externalSubject).Scan(&existingID)
		if err == nil && existingID != "" {
			return nil, fmt.Errorf("%w: agent %q is already enrolled in account %q", ErrConflict, name, account)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}

		defaultModel := strings.TrimSpace(in.DefaultModel)
		defaultModelFamily := model.NormalizeModelFamily(defaultModel)

		if _, err := tx.ExecContext(ctx, `
			insert into subjects(id, kind, external_provider, external_subject, display_name, controller_subject_id, default_model, default_model_family, created_at)
			values ($1, 'agent', 'account_agent', $2, $3, $4, $5, $6, now())
		`, agentSubjectID, externalSubject, displayName, actorID, defaultModel, defaultModelFamily); err != nil {
			return nil, err
		}

		dialect := dialectForDB(s.db)
		if _, err := tx.ExecContext(ctx, upsertDoNothingValuesSQL(
			dialect,
			"account_memberships",
			[]string{"account_id", "subject_id", "role", "created_at"},
			[]string{"$1", "$2", "$3", "now()"},
			nil,
		), accountID, agentSubjectID, role); err != nil {
			return nil, err
		}

		for _, sliceID := range normalized.SliceIDs {
			if _, err := tx.ExecContext(ctx, upsertDoUpdateValuesSQL(
				dialect,
				"slice_members",
				[]string{"slice_id", "subject_id", "role", "added_by", "created_at"},
				[]string{"$1", "$2", "$3", "$4", "now()"},
				[]string{"slice_id", "subject_id"},
				[]string{"role", "added_by"},
				nil,
			), sliceID, agentSubjectID, role, actorID); err != nil {
				return nil, err
			}
		}

		var expiresAt sql.NullTime
		if !normalized.ExpiresAt.IsZero() {
			expiresAt = sql.NullTime{Time: normalized.ExpiresAt, Valid: true}
		}
		var sliceIDsArg []string
		if normalized.HasSliceScope {
			sliceIDsArg = slices.Clone(normalized.SliceIDs)
			if sliceIDsArg == nil {
				sliceIDsArg = []string{}
			}
		}
		writePathsArg := slices.Clone(normalized.WritePathGlobs)
		if writePathsArg == nil {
			writePathsArg = []string{}
		}

		var key storage.APIKey
		if isMySQLDialect(dialect) {
			var sliceIDsJSON any
			if normalized.HasSliceScope {
				encoded, err := encodeJSON(sliceIDsArg)
				if err != nil {
					return nil, err
				}
				sliceIDsJSON = encoded
			}
			writePathsJSON, err := encodeJSON(writePathsArg)
			if err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `
				insert into api_keys(
					id, subject_id, name, token_hash, created_at, expires_at,
					slice_ids, max_role, parent_key_id, purpose, daemon_id, conversation_id,
					write_path_globs, max_changesets, delegator_subject_id,
					attested_model, attested_model_family
				)
				values (
					$1, $2, $3, $4, now(), $5,
					$6, nullif($7, ''), nullif($8, ''), $9, $10, $11,
					$12, $13, $14,
					$15, $16
				)
			`, keyID, agentSubjectID, normalized.Name, hashedToken, expiresAt,
				sliceIDsJSON, normalized.MaxRole, normalized.ParentKeyID,
				normalized.Purpose, normalized.DaemonID, normalized.ConversationID,
				writePathsJSON, normalized.MaxChangesets, normalized.DelegatorSubjectID,
				defaultModel, defaultModelFamily,
			); err != nil {
				return nil, err
			}
			key, err = scanAPIKey(tx.QueryRowContext(ctx, `
				select `+apiKeyColumnsFor(dialect)+` from api_keys where id = $1
			`, keyID))
		} else {
			key, err = scanAPIKey(tx.QueryRowContext(ctx, `
				insert into api_keys(
					id, subject_id, name, token_hash, created_at, expires_at,
					slice_ids, max_role, parent_key_id, purpose, daemon_id, conversation_id,
					write_path_globs, max_changesets, delegator_subject_id,
					attested_model, attested_model_family
				)
				values (
					$1, $2, $3, $4, now(), $5,
					case when $6::boolean then coalesce($7::text[], '{}'::text[]) else null end,
					nullif($8, ''), nullif($9, ''), $10, $11, $12,
					coalesce($13::text[], '{}'::text[]), $14, $15,
					$16, $17
				)
				returning `+apiKeyColumnsFor(dialect),
				keyID, agentSubjectID, normalized.Name, hashedToken, expiresAt,
				normalized.HasSliceScope, sliceIDsArg, normalized.MaxRole, normalized.ParentKeyID,
				normalized.Purpose, normalized.DaemonID, normalized.ConversationID,
				writePathsArg, normalized.MaxChangesets, normalized.DelegatorSubjectID,
				defaultModel, defaultModelFamily,
			))
		}
		if err != nil {
			return nil, err
		}
		return &storage.EnrollAgentResult{
			AgentSubjectID:     agentSubjectID,
			Username:           name,
			Account:            account,
			Role:               role,
			Key:                key,
			Secret:             secret,
			DefaultModel:       defaultModel,
			DefaultModelFamily: defaultModelFamily,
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
		       (select max(k.last_used_at) from api_keys k where k.subject_id = r.subject_id),
		       agent.default_model, agent.default_model_family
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
		if err := rows.Scan(
			&agent.AgentSubjectID, &agent.AgentDisplayName, &agent.Account, &agent.RegisteredAt,
			&claimedAt, &lastActiveAt, &agent.DefaultModel, &agent.DefaultModelFamily,
		); err != nil {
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
