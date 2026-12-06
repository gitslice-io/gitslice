package postgres

import (
	"context"
	"fmt"
	"strings"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

func buildResolveCommitCandidatesQuery(d sqldb.Dialect, refName string, prefixes []string, refs []HistoryEntityRef, includePrefixesWithEntities bool, idPrefix string, limit int) (string, []any) {
	sourceSQL := ""
	var args []any
	var prefixArg int
	switch {
	case len(refs) > 0 && includePrefixesWithEntities && len(prefixes) > 0:
		entityWhere, entityArgs := commitEntityRefWhere(d, refName, refs)
		pathWhere, pathArgs := commitPathPrefixWhere(refName, prefixes)
		pathWhere = shiftPostgresPlaceholders(pathWhere, len(entityArgs))
		args = append(args, entityArgs...)
		args = append(args, pathArgs...)
		prefixArg = len(args) + 1
		sourceSQL = fmt.Sprintf(`
			select ce.commit_id, ce.committed_at
			from commit_entity_changes ce
			where %s and ce.commit_id like $%d
			union all
			select cp.commit_id, cp.committed_at
			from commit_changed_paths cp
			where %s and cp.commit_id like $%d`, entityWhere, prefixArg, pathWhere, prefixArg)
	case len(refs) > 0:
		where, whereArgs := commitEntityRefWhere(d, refName, refs)
		args = whereArgs
		prefixArg = len(args) + 1
		sourceSQL = fmt.Sprintf(`
			select ce.commit_id, ce.committed_at
			from commit_entity_changes ce
			where %s and ce.commit_id like $%d`, where, prefixArg)
	case len(prefixes) > 0:
		where, whereArgs := commitPathPrefixWhere(refName, prefixes)
		args = whereArgs
		prefixArg = len(args) + 1
		sourceSQL = fmt.Sprintf(`
			select cp.commit_id, cp.committed_at
			from commit_changed_paths cp
			where %s and cp.commit_id like $%d`, where, prefixArg)
	default:
		args = []any{refName}
		prefixArg = len(args) + 1
		sourceSQL = fmt.Sprintf(`
			select cp.commit_id, cp.committed_at
			from commit_changed_paths cp
			where cp.target_ref = $1 and cp.commit_id like $%d`, prefixArg)
	}
	limitArg := prefixArg + 1
	args = append(args, idPrefix+"%", limit)
	query := `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select source.commit_id, max(source.committed_at) as committed_at
			from (` + sourceSQL + `) source
			group by source.commit_id
			order by max(source.committed_at) desc, source.commit_id desc
			limit $` + fmt.Sprint(limitArg) + `
		) hits
		join commits c on c.id = hits.commit_id
		where c.id like $` + fmt.Sprint(prefixArg) + `
		order by hits.committed_at desc, c.id desc
	`
	return query, args
}

func (s *RepositoryStore) ResolveCommitCandidates(ctx context.Context, filter storage.CommitResolveFilter) ([]*corev1.Commit, error) {
	refName := filter.RefName
	if refName == "" {
		refName = DefaultTargetRef
	}
	idPrefix := strings.TrimSpace(filter.IDPrefix)
	if idPrefix == "" {
		return nil, fmt.Errorf("%w: commit id prefix is required", ErrInvalid)
	}
	limit := filter.Limit
	if limit <= 0 || limit > 20 {
		limit = 2
	}
	prefixes := normalizeCommitPathPrefixes(filter.PathPrefixes)
	refs := normalizeHistoryEntityRefs(filter.EntityRefs)

	db := s.readDB()
	query, args := buildResolveCommitCandidatesQuery(dialectForDB(db), refName, prefixes, refs, filter.IncludePrefixesWithEntities, idPrefix, limit)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	commits := make([]*corev1.Commit, 0, limit)
	for rows.Next() {
		commit, _, err := scanCommitHitRow(rows)
		if err != nil {
			return nil, err
		}
		commits = append(commits, commit)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return commits, nil
}
