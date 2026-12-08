package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/server/internal/sqldb"
)

func pathOrderByExpr(d sqldb.Dialect) string {
	if isMySQLDialect(d) {
		return "path"
	}
	return `path collate "C"`
}

func (s *RepositoryStore) CurrentPathEntitiesByPrefixes(ctx context.Context, refName string, prefixes []string) ([]CurrentPathEntity, error) {
	return s.CurrentPathEntitiesByPrefixesLimited(ctx, refName, prefixes, 0)
}

func (s *RepositoryStore) CurrentPathEntitiesByPrefixesLimited(ctx context.Context, refName string, prefixes []string, limit int) ([]CurrentPathEntity, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	prefixes = normalizeCommitPathPrefixes(prefixes)
	if len(prefixes) == 0 {
		return nil, nil
	}
	db := s.readDB()
	where, args := currentPathEntityPrefixWhere(refName, prefixes)
	limitClause := ""
	if limit > 0 {
		args = append(args, limit)
		limitClause = fmt.Sprintf("\n\t\tlimit $%d", len(args))
	}
	rows, err := db.QueryContext(ctx, `
		select path, account_id, entity_id, kind, coalesce(content_hash, ''), coalesce(mode, 0)
		from current_path_entities cpe
		where `+where+`
		order by `+pathOrderByExpr(dialectForDB(db))+limitClause+`
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CurrentPathEntity
	for rows.Next() {
		var entity CurrentPathEntity
		var mode int
		if err := rows.Scan(&entity.Path, &entity.AccountID, &entity.EntityID, &entity.Kind, &entity.ContentHash, &mode); err != nil {
			return nil, err
		}
		if mode > 0 {
			entity.Mode = uint32(mode)
		}
		out = append(out, entity)
	}
	return out, rows.Err()
}

func (s *RepositoryStore) CurrentPathEntitiesByPaths(ctx context.Context, refName string, paths []string) ([]CurrentPathEntity, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	seen := map[string]struct{}{}
	ordered := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimRight(p, "/")
		if p == "" {
			p = "/"
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		ordered = append(ordered, p)
	}
	if len(ordered) == 0 {
		return nil, nil
	}
	args := []any{refName}
	placeholders := make([]string, 0, len(ordered))
	for _, p := range ordered {
		args = append(args, p)
		placeholders = append(placeholders, fmt.Sprintf("$%d", len(args)))
	}
	db := s.readDB()
	rows, err := db.QueryContext(ctx, `
		select path, account_id, entity_id, kind, coalesce(content_hash, ''), coalesce(mode, 0)
		from current_path_entities
		where target_ref = $1 and path in (`+strings.Join(placeholders, ", ")+`)
		order by `+pathOrderByExpr(dialectForDB(db))+`
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CurrentPathEntity
	for rows.Next() {
		var entity CurrentPathEntity
		var mode int
		if err := rows.Scan(&entity.Path, &entity.AccountID, &entity.EntityID, &entity.Kind, &entity.ContentHash, &mode); err != nil {
			return nil, err
		}
		if mode > 0 {
			entity.Mode = uint32(mode)
		}
		out = append(out, entity)
	}
	return out, rows.Err()
}

// ExpandEntityLineage walks fs_entities.(parent_account_id, parent_entity_id,
// parent_cutoff_at) iteratively up to maxDepth hops (same-account only) and
// returns the union of refs plus their ancestor entities bounded by each copy
// cutoff timestamp.
func (s *RepositoryStore) ExpandEntityLineage(ctx context.Context, refs []HistoryEntityRef, maxDepth int) ([]HistoryEntityRef, error) {
	base := normalizeHistoryEntityRefs(refs)
	if len(base) == 0 {
		return nil, nil
	}
	if maxDepth <= 0 {
		maxDepth = 16
	}
	const maxExpandedRefs = 1024

	type entityKey struct {
		accountID string
		entityID  string
	}
	// best tracks the widest (latest or unbounded nil) BeforeCommittedAt seen for each entity.
	best := make(map[entityKey]*time.Time, len(base))
	frontier := make([]HistoryEntityRef, 0, len(base))
	for _, ref := range base {
		k := entityKey{accountID: ref.AccountID, entityID: ref.EntityID}
		best[k] = cloneTimePtr(ref.BeforeCommittedAt)
		frontier = append(frontier, ref)
	}

	db := s.readDB()
	d := dialectForDB(db)
	for depth := 0; depth < maxDepth && len(frontier) > 0 && len(best) < maxExpandedRefs; depth++ {
		nextFrontier := make([]HistoryEntityRef, 0)
		err := sqldb.ChunkSlice(frontier, 200, func(chunk []HistoryEntityRef) error {
			var query string
			var args []any
			if d.SupportsArrayParams() {
				accounts := make([]string, 0, len(chunk))
				entities := make([]string, 0, len(chunk))
				for _, ref := range chunk {
					accounts = append(accounts, ref.AccountID)
					entities = append(entities, ref.EntityID)
				}
				query = `
					select account_id, entity_id,
					       coalesce(parent_account_id, ''),
					       coalesce(parent_entity_id, ''),
					       parent_cutoff_at
					from fs_entities
					where parent_entity_id is not null
					  and (account_id, entity_id) in (
					      select r.account_id, r.entity_id
					      from unnest($1::text[], $2::text[]) as r(account_id, entity_id)
					  )
				`
				args = []any{accounts, entities}
			} else {
				args = make([]any, 0, len(chunk)*2)
				for _, ref := range chunk {
					args = append(args, ref.AccountID, ref.EntityID)
				}
				query = `
					select account_id, entity_id,
					       coalesce(parent_account_id, ''),
					       coalesce(parent_entity_id, ''),
					       parent_cutoff_at
					from fs_entities
					where parent_entity_id is not null
					  and (account_id, entity_id) in (` + sqldb.ValuesClause(1, len(chunk), 2) + `)
				`
			}
			rows, err := db.QueryContext(ctx, query, args...)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var acctID, entID, parentAcctID, parentEntID string
				var cutoff sql.NullTime
				if err := rows.Scan(&acctID, &entID, &parentAcctID, &parentEntID, &cutoff); err != nil {
					return err
				}
				if parentEntID == "" || parentAcctID == "" || parentAcctID != acctID {
					continue
				}
				childKey := entityKey{accountID: acctID, entityID: entID}
				childBound := best[childKey]
				var parentBound *time.Time
				if cutoff.Valid {
					t := cutoff.Time.UTC()
					parentBound = &t
				}
				if childBound != nil {
					if parentBound == nil || childBound.Before(*parentBound) {
						t := childBound.UTC()
						parentBound = &t
					}
				}
				parentKey := entityKey{accountID: parentAcctID, entityID: parentEntID}
				prevBound, exists := best[parentKey]
				if !exists {
					if len(best) >= maxExpandedRefs {
						continue
					}
					best[parentKey] = cloneTimePtr(parentBound)
					nextFrontier = append(nextFrontier, HistoryEntityRef{
						AccountID:         parentAcctID,
						EntityID:          parentEntID,
						BeforeCommittedAt: cloneTimePtr(parentBound),
					})
				} else if widerTimeBound(parentBound, prevBound) {
					best[parentKey] = cloneTimePtr(parentBound)
					nextFrontier = append(nextFrontier, HistoryEntityRef{
						AccountID:         parentAcctID,
						EntityID:          parentEntID,
						BeforeCommittedAt: cloneTimePtr(parentBound),
					})
				}
			}
			return rows.Err()
		})
		if err != nil {
			return nil, err
		}
		frontier = nextFrontier
	}

	out := make([]HistoryEntityRef, 0, len(best))
	for k, bound := range best {
		out = append(out, HistoryEntityRef{
			AccountID:         k.accountID,
			EntityID:          k.entityID,
			BeforeCommittedAt: cloneTimePtr(bound),
		})
	}
	return normalizeHistoryEntityRefs(out), nil
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.UTC()
	return &v
}

// widerTimeBound reports whether candidate covers strictly later timestamps than existing.
func widerTimeBound(candidate, existing *time.Time) bool {
	if existing == nil {
		return false
	}
	if candidate == nil {
		return true
	}
	return candidate.After(*existing)
}
