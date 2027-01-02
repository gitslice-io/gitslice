package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

// agentKeyTargetTx finds the target subject for API key management:
//   - agentAccount == "": the actor itself (user or agent), locking its subject row;
//   - agentAccount != "": the agent whose personal account is agentAccount, when
//     actorID is the agent itself, its controller_subject_id, or an owner of its
//     account. Anyone else gets ErrNotFound so the call does not reveal which
//     accounts are agents.
func (s *AuthStore) agentKeyTargetTx(ctx context.Context, tx *sql.Tx, actorID, agentAccount string) (subjectID, account string, err error) {
	actorID = strings.TrimSpace(actorID)
	agentAccount = strings.TrimSpace(agentAccount)
	if agentAccount == "" {
		if actorID == "" {
			return "", "", ErrUnauthenticated
		}
		err = tx.QueryRowContext(ctx, `
			select s.id, coalesce((
				select a.slug
				from account_memberships m
				join accounts a on a.id = m.account_id
				where m.subject_id = s.id
				  and a.kind = 'personal'
				  and `+notOthersAgentAccountSQL+`
				order by a.slug
				limit 1
			), '')
			from subjects s
			where s.id = $1
			for update
		`, actorID).Scan(&subjectID, &account)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", fmt.Errorf("%w: subject not found", ErrNotFound)
		}
		return subjectID, account, err
	}
	if agentAccount, err = storage.NormalizeSlug(agentAccount, "agent"); err != nil {
		return "", "", err
	}
	err = tx.QueryRowContext(ctx, `
		select s.id, a.slug
		from subjects s
		join account_memberships self_m on self_m.subject_id = s.id
		join accounts a on a.id = self_m.account_id
		where a.kind = 'personal'
		  and a.slug = $1
		  and s.kind = 'agent'
		  and not exists (
			select 1 from agent_registrations r2
			where r2.account_id = a.id and r2.subject_id <> s.id
		  )
		  and (
			s.id = $2
			or s.controller_subject_id = $2
			or exists (
				select 1 from account_memberships m
				where m.account_id = a.id and m.subject_id = $2 and m.role = 'owner'
			)
		  )
		limit 1
		for update
	`, agentAccount, actorID).Scan(&subjectID, &account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("%w: no agent account you own or are signed in as", ErrNotFound)
	}
	return subjectID, account, err
}

func apiKeyTextArrayExpr(d sqldb.Dialect, col string) string {
	if isMySQLDialect(d) {
		return "coalesce(cast(" + col + " as char), '[]')"
	}
	return "coalesce(to_json(" + col + ")::text, '[]')"
}

func apiKeySliceIDsExpr(d sqldb.Dialect, prefix string) string {
	return apiKeyTextArrayExpr(d, prefix+"slice_ids")
}

func apiKeyWritePathGlobsExpr(d sqldb.Dialect, prefix string) string {
	return apiKeyTextArrayExpr(d, prefix+"write_path_globs")
}

func apiKeyColumnsFor(d sqldb.Dialect) string {
	return `
	id, subject_id, name, created_at, last_used_at, expires_at, revoked_at,
	slice_ids is not null, ` + apiKeySliceIDsExpr(d, "") + `,
	coalesce(max_role, ''), coalesce(parent_key_id, ''),
	purpose, daemon_id, conversation_id,
	` + apiKeyWritePathGlobsExpr(d, "") + `,
	max_changesets, changesets_used, delegator_subject_id,
	attested_model, attested_model_family`
}

func scanAPIKey(row scanner) (storage.APIKey, error) {
	var key storage.APIKey
	var lastUsed, expires, revoked sql.NullTime
	var sliceIDsJSON, writePathsJSON string
	if err := row.Scan(
		&key.ID, &key.SubjectID, &key.Name, &key.CreatedAt, &lastUsed, &expires, &revoked,
		&key.HasSliceScope, &sliceIDsJSON, &key.MaxRole, &key.ParentKeyID,
		&key.Purpose, &key.DaemonID, &key.ConversationID,
		&writePathsJSON, &key.MaxChangesets, &key.ChangesetsUsed, &key.DelegatorSubjectID,
		&key.AttestedModel, &key.AttestedModelFamily,
	); err != nil {
		return storage.APIKey{}, err
	}
	key.CreatedAt = key.CreatedAt.UTC()
	if lastUsed.Valid {
		key.LastUsedAt = lastUsed.Time.UTC()
	}
	if expires.Valid {
		key.ExpiresAt = expires.Time.UTC()
	}
	if revoked.Valid {
		key.RevokedAt = revoked.Time.UTC()
	}
	if key.HasSliceScope {
		if err := json.Unmarshal([]byte(sliceIDsJSON), &key.SliceIDs); err != nil {
			return storage.APIKey{}, err
		}
		if key.SliceIDs == nil {
			key.SliceIDs = []string{}
		}
	}
	if err := json.Unmarshal([]byte(writePathsJSON), &key.WritePathGlobs); err != nil {
		return storage.APIKey{}, err
	}
	if len(key.WritePathGlobs) == 0 {
		key.WritePathGlobs = nil
	}
	return key, nil
}

func (s *AuthStore) ListAPIKeys(ctx context.Context, actorID, agentAccount string) (string, string, []storage.APIKey, error) {
	type listResult struct {
		subjectID string
		account   string
		keys      []storage.APIKey
	}
	res, err := inTx(ctx, s.db, func(tx *sql.Tx) (listResult, error) {
		subjectID, account, err := s.agentKeyTargetTx(ctx, tx, actorID, agentAccount)
		if err != nil {
			return listResult{}, err
		}
		principal, hasPrincipal := authctx.PrincipalFrom(ctx)
		if hasPrincipal && principal.KeyID != "" && subjectID != principal.SubjectID {
			return listResult{}, fmt.Errorf("%w: an API key cannot list keys for another subject", ErrUnauthorized)
		}
		keys, err := querySlice(ctx, tx, func(rows *sql.Rows) (storage.APIKey, error) {
			return scanAPIKey(rows)
		}, `select `+apiKeyColumnsFor(dialectForDB(s.db))+` from api_keys where subject_id = $1 order by created_at desc, id`, subjectID)
		if err != nil {
			return listResult{}, err
		}
		if hasPrincipal && principal.KeyID != "" {
			keys = storage.FilterAPIKeysForCallerKey(keys, principal.KeyID)
		}
		return listResult{subjectID: subjectID, account: account, keys: keys}, nil
	})
	if err != nil {
		return "", "", nil, err
	}
	return res.subjectID, res.account, res.keys, nil
}

func (s *AuthStore) CreateAPIKey(ctx context.Context, in storage.CreateAPIKeyInput) (storage.APIKey, string, string, string, error) {
	now := time.Now().UTC()
	if in.ParentKeyID == "" {
		if principal, ok := authctx.PrincipalFrom(ctx); ok && principal.KeyID != "" {
			in.ParentKeyID = principal.KeyID
		}
	}
	normalized, err := storage.NormalizeCreateAPIKeyInput(in, now)
	if err != nil {
		return storage.APIKey{}, "", "", "", err
	}
	secret, keyID, hashed, err := newAPIKey()
	if err != nil {
		return storage.APIKey{}, "", "", "", err
	}
	type createResult struct {
		key       storage.APIKey
		subjectID string
		account   string
	}
	res, err := inTx(ctx, s.db, func(tx *sql.Tx) (createResult, error) {
		subjectID, account, err := s.agentKeyTargetTx(ctx, tx, normalized.ActorID, normalized.AgentAccount)
		if err != nil {
			return createResult{}, err
		}
		if principal, ok := authctx.PrincipalFrom(ctx); ok && principal.KeyID != "" && subjectID != principal.SubjectID {
			return createResult{}, fmt.Errorf("%w: an API key cannot create keys for another subject", ErrUnauthorized)
		}
		if normalized.ParentKeyID != "" {
			parent, err := s.loadActiveParentAPIKeyTx(ctx, tx, normalized.ParentKeyID)
			if err != nil {
				return createResult{}, err
			}
			if parent.SubjectID != subjectID {
				return createResult{}, fmt.Errorf("%w: an API key cannot create keys for another subject", ErrUnauthorized)
			}
			normalized, err = storage.AttenuateAPIKeyInput(parent, normalized, now)
			if err != nil {
				return createResult{}, err
			}
		}
		var active int
		if err := tx.QueryRowContext(ctx, `
			select count(*) from api_keys
			where subject_id = $1 and revoked_at is null and (expires_at is null or expires_at > now())
		`, subjectID).Scan(&active); err != nil {
			return createResult{}, err
		}
		if active >= storage.MaxActiveAPIKeys {
			label := account
			if label == "" {
				label = subjectID
			}
			return createResult{}, fmt.Errorf("%w: %s already has %d active API keys; revoke one first", ErrConflict, label, active)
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
		d := dialectForDB(s.db)
		var key storage.APIKey
		if isMySQLDialect(d) {
			var sliceIDsJSON any
			if normalized.HasSliceScope {
				encoded, err := encodeJSON(sliceIDsArg)
				if err != nil {
					return createResult{}, err
				}
				sliceIDsJSON = encoded
			}
			writePathsJSON, err := encodeJSON(writePathsArg)
			if err != nil {
				return createResult{}, err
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
			`, keyID, subjectID, normalized.Name, hashed, expiresAt,
				sliceIDsJSON, normalized.MaxRole, normalized.ParentKeyID,
				normalized.Purpose, normalized.DaemonID, normalized.ConversationID,
				writePathsJSON, normalized.MaxChangesets, normalized.DelegatorSubjectID,
				normalized.AttestedModel, normalized.AttestedModelFamily,
			); err != nil {
				return createResult{}, err
			}
			key, err = scanAPIKey(tx.QueryRowContext(ctx, `
				select `+apiKeyColumnsFor(d)+` from api_keys where id = $1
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
				returning `+apiKeyColumnsFor(d),
				keyID, subjectID, normalized.Name, hashed, expiresAt,
				normalized.HasSliceScope, sliceIDsArg, normalized.MaxRole, normalized.ParentKeyID,
				normalized.Purpose, normalized.DaemonID, normalized.ConversationID,
				writePathsArg, normalized.MaxChangesets, normalized.DelegatorSubjectID,
				normalized.AttestedModel, normalized.AttestedModelFamily,
			))
		}
		if err != nil {
			return createResult{}, err
		}
		return createResult{key: key, subjectID: subjectID, account: account}, nil
	})
	if err != nil {
		return storage.APIKey{}, "", "", "", err
	}
	return res.key, secret, res.subjectID, res.account, nil
}

// loadActiveParentAPIKeyTx locks the parent key row and verifies every ancestor
// in its parent_key_id chain is unrevoked and unexpired.
func (s *AuthStore) loadActiveParentAPIKeyTx(ctx context.Context, tx *sql.Tx, parentKeyID string) (storage.APIKey, error) {
	// Lock the parent row first so concurrent revocation serializes cleanly.
	var dummy string
	err := tx.QueryRowContext(ctx, `select id from api_keys where id = $1 for update`, parentKeyID).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.APIKey{}, fmt.Errorf("%w: parent API key not found", ErrUnauthenticated)
	}
	if err != nil {
		return storage.APIKey{}, err
	}
	active, err := verifyActiveAPIKeyChain(ctx, tx, "", parentKeyID)
	if err != nil {
		return storage.APIKey{}, err
	}
	if !active {
		return storage.APIKey{}, fmt.Errorf("%w: parent API key is revoked or expired", ErrUnauthenticated)
	}
	key, err := scanAPIKey(tx.QueryRowContext(ctx, `
		select `+apiKeyColumnsFor(dialectForDB(s.db))+`
		from api_keys
		where id = $1
	`, parentKeyID))
	if errors.Is(err, sql.ErrNoRows) {
		return storage.APIKey{}, fmt.Errorf("%w: parent API key is revoked or expired", ErrUnauthenticated)
	}
	return key, err
}

// verifyActiveAPIKeyChain walks parent_key_id links upward in Go (avoiding
// recursive CTEs and array operators) and returns true iff startParentID leads
// to an active root key without cycles.
func verifyActiveAPIKeyChain(ctx context.Context, q dbtx, childKeyID, startParentID string) (bool, error) {
	now := time.Now().UTC()
	visited := map[string]bool{}
	if childKeyID != "" {
		visited[childKeyID] = true
	}
	curr := startParentID
	for curr != "" {
		if visited[curr] {
			return false, nil
		}
		visited[curr] = true
		var nextParent sql.NullString
		err := q.QueryRowContext(ctx, `
			select parent_key_id
			from api_keys
			where id = $1
			  and revoked_at is null
			  and (expires_at is null or expires_at > $2)
		`, curr, now).Scan(&nextParent)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !nextParent.Valid || nextParent.String == "" {
			return true, nil
		}
		curr = nextParent.String
	}
	return false, nil
}

// descendantAPIKeyIDsTx returns rootKeyID and all its descendant key IDs for
// subjectID using a single query and Go-side BFS instead of a recursive CTE.
func descendantAPIKeyIDsTx(ctx context.Context, tx *sql.Tx, subjectID, rootKeyID string) ([]string, bool, error) {
	rows, err := tx.QueryContext(ctx, `
		select id, coalesce(parent_key_id, '')
		from api_keys
		where subject_id = $1
	`, subjectID)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	exists := false
	children := map[string][]string{}
	for rows.Next() {
		var id, parentID string
		if err := rows.Scan(&id, &parentID); err != nil {
			return nil, false, err
		}
		if id == rootKeyID {
			exists = true
		}
		if parentID != "" {
			children[parentID] = append(children[parentID], id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if !exists {
		return nil, false, nil
	}
	visited := map[string]bool{rootKeyID: true}
	queue := []string{rootKeyID}
	for i := 0; i < len(queue); i++ {
		for _, child := range children[queue[i]] {
			if !visited[child] {
				visited[child] = true
				queue = append(queue, child)
			}
		}
	}
	return queue, true, nil
}

func (s *AuthStore) RevokeAPIKey(ctx context.Context, actorID, agentAccount, keyID string) (storage.APIKey, error) {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return storage.APIKey{}, fmt.Errorf("%w: key id is required", ErrInvalid)
	}
	return inTx(ctx, s.db, func(tx *sql.Tx) (storage.APIKey, error) {
		subjectID, _, err := s.agentKeyTargetTx(ctx, tx, actorID, agentAccount)
		if err != nil {
			return storage.APIKey{}, err
		}
		if principal, ok := authctx.PrincipalFrom(ctx); ok && principal.KeyID != "" {
			if subjectID != principal.SubjectID {
				return storage.APIKey{}, fmt.Errorf("%w: an API key cannot revoke keys for another subject", ErrUnauthorized)
			}
			if err := s.authorizeKeyRevokeByCallerKeyTx(ctx, tx, subjectID, principal.KeyID, keyID); err != nil {
				return storage.APIKey{}, err
			}
		}
		descendants, found, err := descendantAPIKeyIDsTx(ctx, tx, subjectID, keyID)
		if err != nil {
			return storage.APIKey{}, err
		}
		if !found {
			return storage.APIKey{}, fmt.Errorf("%w: no such API key for this agent", ErrNotFound)
		}
		now := time.Now().UTC()
		if err := sqldb.ChunkSlice(descendants, 1000, func(chunk []string) error {
			inSQL, inArgs := inClauseStrings(2, chunk)
			args := append([]any{now}, inArgs...)
			_, err := tx.ExecContext(ctx, `
				update api_keys
				set revoked_at = coalesce(revoked_at, $1)
				where id in (`+inSQL+`)
			`, args...)
			return err
		}); err != nil {
			return storage.APIKey{}, err
		}
		key, err := scanAPIKey(tx.QueryRowContext(ctx, `
			select `+apiKeyColumnsFor(dialectForDB(s.db))+`
			from api_keys
			where id = $1
		`, keyID))
		if errors.Is(err, sql.ErrNoRows) {
			return storage.APIKey{}, fmt.Errorf("%w: no such API key for this agent", ErrNotFound)
		}
		if err != nil {
			return storage.APIKey{}, err
		}
		return key, nil
	})
}

func (s *AuthStore) authorizeKeyRevokeByCallerKeyTx(ctx context.Context, tx *sql.Tx, subjectID, callerKeyID, targetKeyID string) error {
	var hasScope bool
	var maxRole, parentID, writePathsJSON string
	var maxChangesets int32
	d := dialectForDB(s.db)
	err := tx.QueryRowContext(ctx, `
		select slice_ids is not null, coalesce(max_role, ''), coalesce(parent_key_id, ''),
		       `+apiKeyWritePathGlobsExpr(d, "")+`, max_changesets
		from api_keys
		where id = $1 and subject_id = $2
	`, callerKeyID, subjectID).Scan(&hasScope, &maxRole, &parentID, &writePathsJSON, &maxChangesets)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUnauthenticated
	}
	if err != nil {
		return err
	}
	var writePaths []string
	if err := json.Unmarshal([]byte(writePathsJSON), &writePaths); err != nil {
		return err
	}
	// Root uncapped/unscoped keys may revoke any key belonging to the same subject.
	if !hasScope && maxRole == "" && len(writePaths) == 0 && maxChangesets == 0 && parentID == "" {
		return nil
	}
	var targetExists bool
	if err := tx.QueryRowContext(ctx, `
		select exists(select 1 from api_keys where id = $1 and subject_id = $2)
	`, targetKeyID, subjectID).Scan(&targetExists); err != nil {
		return err
	}
	if !targetExists {
		return fmt.Errorf("%w: no such API key for this agent", ErrNotFound)
	}
	if targetKeyID == callerKeyID {
		return nil
	}
	descendants, _, err := descendantAPIKeyIDsTx(ctx, tx, subjectID, callerKeyID)
	if err != nil {
		return err
	}
	isDescendant := false
	for _, id := range descendants {
		if id == targetKeyID {
			isDescendant = true
			break
		}
	}
	if !isDescendant {
		return fmt.Errorf("%w: an attenuated or child API key can only revoke itself or its descendants", ErrUnauthorized)
	}
	return nil
}

// loadAPIKeyChainIDsTx walks parent_key_id links from keyID up to the root,
// returning the deduplicated chain IDs without cycles.
func loadAPIKeyChainIDsTx(ctx context.Context, tx *sql.Tx, keyID string) ([]string, error) {
	var chain []string
	visited := map[string]bool{}
	cur := keyID
	for cur != "" {
		if visited[cur] {
			return nil, ErrUnauthenticated
		}
		visited[cur] = true
		var parentID sql.NullString
		err := tx.QueryRowContext(ctx, `select parent_key_id from api_keys where id = $1`, cur).Scan(&parentID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnauthenticated
		}
		if err != nil {
			return nil, err
		}
		chain = append(chain, cur)
		if !parentID.Valid {
			break
		}
		cur = parentID.String
	}
	return chain, nil
}

func (s *AuthStore) ConsumeAPIKeyChangesetQuota(ctx context.Context, keyID string) error {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return fmt.Errorf("%w: key id is required", ErrInvalid)
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		chain, err := loadAPIKeyChainIDsTx(ctx, tx, keyID)
		if err != nil {
			return err
		}
		lockOrder := slices.Clone(chain)
		slices.Sort(lockOrder)
		now := time.Now().UTC()
		type quotaRow struct {
			id             string
			maxChangesets  int32
			changesetsUsed int32
		}
		rows := make(map[string]quotaRow, len(lockOrder))
		for _, id := range lockOrder {
			var revokedAt, expiresAt sql.NullTime
			var maxCS, usedCS int32
			err := tx.QueryRowContext(ctx, `
				select revoked_at, expires_at, max_changesets, changesets_used
				from api_keys
				where id = $1
				for update
			`, id).Scan(&revokedAt, &expiresAt, &maxCS, &usedCS)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrUnauthenticated
			}
			if err != nil {
				return err
			}
			if revokedAt.Valid || (expiresAt.Valid && !expiresAt.Time.After(now)) {
				return ErrUnauthenticated
			}
			rows[id] = quotaRow{id: id, maxChangesets: maxCS, changesetsUsed: usedCS}
		}
		for _, id := range chain {
			r := rows[id]
			if r.maxChangesets > 0 && r.changesetsUsed >= r.maxChangesets {
				return fmt.Errorf("%w: API key changeset quota exhausted (%d/%d)", ErrUnauthorized, r.changesetsUsed, r.maxChangesets)
			}
		}
		for _, id := range lockOrder {
			r := rows[id]
			if r.maxChangesets > 0 {
				if _, err := tx.ExecContext(ctx, `
					update api_keys
					set changesets_used = changesets_used + 1
					where id = $1
				`, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *AuthStore) ReleaseAPIKeyChangesetQuota(ctx context.Context, keyID string) error {
	keyID = strings.TrimSpace(keyID)
	if keyID == "" {
		return nil
	}
	return execInTx(ctx, s.db, func(tx *sql.Tx) error {
		chain, err := loadAPIKeyChainIDsTx(ctx, tx, keyID)
		if err != nil {
			if errors.Is(err, ErrUnauthenticated) {
				return nil
			}
			return err
		}
		lockOrder := slices.Clone(chain)
		slices.Sort(lockOrder)
		for _, id := range lockOrder {
			var maxCS int32
			err := tx.QueryRowContext(ctx, `
				select max_changesets
				from api_keys
				where id = $1
				for update
			`, id).Scan(&maxCS)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if maxCS > 0 {
				if _, err := tx.ExecContext(ctx, `
					update api_keys
					set changesets_used = case when changesets_used > 0 then changesets_used - 1 else 0 end
					where id = $1
				`, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
