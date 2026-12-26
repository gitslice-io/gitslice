package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const maxCommitWalkSteps = 1000000

func loadCommitWithFirstParent(ctx context.Context, q dbtx, commitID string) (*corev1.Commit, string, error) {
	var (
		commit        corev1.Commit
		parentJSON    []byte
		changedJSON   []byte
		firstParentID sql.NullString
		createdAt     time.Time
	)
	err := q.QueryRowContext(ctx, `
		select id, parent_ids, first_parent_id, root_tree_id, coalesce(author_subject_id, ''),
		       message, created_at, changed_paths
		from commits
		where id = $1
	`, commitID).Scan(
		&commit.Id, &parentJSON, &firstParentID, &commit.RootTreeId,
		&commit.Author, &commit.Message, &createdAt, &changedJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrNotFound
	}
	if err != nil {
		return nil, "", err
	}
	commit.CreatedAt = formatTime(createdAt)
	if err := decodeJSON(parentJSON, &commit.ParentIds); err != nil {
		return nil, "", err
	}
	if err := decodeJSON(changedJSON, &commit.ChangedPaths); err != nil {
		return nil, "", err
	}
	nextID := firstParentID.String
	if nextID == "" && len(commit.ParentIds) > 0 {
		nextID = commit.ParentIds[0]
	}
	return &commit, nextID, nil
}

func loadFirstParentID(ctx context.Context, q dbtx, commitID string) (string, bool, error) {
	var (
		firstParentID sql.NullString
		parentJSON    []byte
	)
	err := q.QueryRowContext(ctx, `
		select first_parent_id, parent_ids
		from commits
		where id = $1
	`, commitID).Scan(&firstParentID, &parentJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if firstParentID.Valid && firstParentID.String != "" {
		return firstParentID.String, true, nil
	}
	var parentIDs []string
	if err := decodeJSON(parentJSON, &parentIDs); err != nil {
		return "", false, err
	}
	if len(parentIDs) > 0 {
		return parentIDs[0], true, nil
	}
	return "", true, nil
}

func (s *RepositoryStore) ListCommitPage(ctx context.Context, refName string, limit int, pageToken string) (*CommitListPage, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	limit = normalizeCommitListLimit(limit)
	cursor, err := decodeCommitPageToken(pageToken)
	if err != nil {
		return nil, err
	}
	// Read the ref head and commit chain from the same pool (readDB) so a
	// freshly published primary head that has not yet replicated to a read
	// replica cannot cause ErrNotFound while walking its commits.
	db := s.readDB()
	ref, err := s.getRefFrom(ctx, db, refName)
	if err != nil {
		return nil, err
	}
	if ref.CommitId == "" {
		if cursor != nil {
			return nil, fmt.Errorf("%w: page token is not in ref history", ErrInvalid)
		}
		return &CommitListPage{Commits: []*corev1.Commit{}}, nil
	}

	commits := make([]*corev1.Commit, 0, limit+1)
	seen := map[string]bool{}
	startID := ref.CommitId

	if cursor != nil {
		curr := ref.CommitId
		foundCursor := false
		var afterCursor string
		for steps := 0; steps < maxCommitWalkSteps && curr != ""; steps++ {
			if seen[curr] {
				break
			}
			seen[curr] = true
			nextID, exists, err := loadFirstParentID(ctx, db, curr)
			if err != nil {
				return nil, err
			}
			if !exists {
				break
			}
			if curr == cursor.CommitID {
				foundCursor = true
				afterCursor = nextID
				break
			}
			curr = nextID
		}
		if !foundCursor {
			return nil, fmt.Errorf("%w: page token is not in ref history", ErrInvalid)
		}
		startID = afterCursor
		seen = map[string]bool{cursor.CommitID: true}
	}

	curr := startID
	for len(commits) < limit+1 && curr != "" {
		if seen[curr] {
			break
		}
		seen[curr] = true
		commit, nextID, err := loadCommitWithFirstParent(ctx, db, curr)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			return nil, err
		}
		commits = append(commits, commit)
		curr = nextID
	}
	if cursor == nil && len(commits) == 0 {
		return nil, ErrNotFound
	}

	nextToken := ""
	if len(commits) > limit {
		var err error
		nextToken, err = commitPageTokenForCommit(commits[limit-1])
		if err != nil {
			return nil, err
		}
		commits = commits[:limit]
	}
	return &CommitListPage{Commits: commits, NextPageToken: nextToken}, nil
}

func buildListCommitPageByPathPrefixesQuery(refName string, prefixes []string, cursor *storage.CommitPageCursor, limit int) (string, []any, error) {
	where, args := commitPathPrefixWhere(refName, prefixes)
	innerCursorWhere := ""
	outerCursorWhere := ""
	if cursor != nil {
		committedAt, err := cursor.CommittedAtTime()
		if err != nil {
			return "", nil, err
		}
		committedAtArg := len(args) + 1
		commitIDArg := len(args) + 2
		// Push the inclusive timestamp bound inside GROUP BY so the database
		// can range-prune newer rows on (target_ref, path, committed_at DESC),
		// while preserving exact (committed_at, commit_id) tie-breaking outside.
		innerCursorWhere = fmt.Sprintf(" and cp.committed_at <= $%d", committedAtArg)
		outerCursorWhere = fmt.Sprintf("where grouped.committed_at < $%d or (grouped.committed_at = $%d and grouped.commit_id < $%d)", committedAtArg, committedAtArg, commitIDArg)
		args = append(args, committedAt, cursor.CommitID)
	}
	args = append(args, limit+1)
	query := `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select grouped.commit_id, grouped.committed_at
			from (
				select cp.commit_id, max(cp.committed_at) as committed_at
				from commit_changed_paths cp
				where ` + where + innerCursorWhere + `
				group by cp.commit_id
			) grouped
			` + outerCursorWhere + `
			order by grouped.committed_at desc, grouped.commit_id desc
			limit $` + fmt.Sprint(len(args)) + `
		) hits
		join commits c on c.id = hits.commit_id
		order by hits.committed_at desc, c.id desc
	`
	return query, args, nil
}

func (s *RepositoryStore) ListCommitPageByPathPrefixes(ctx context.Context, refName string, prefixes []string, limit int, pageToken string) (*CommitListPage, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	limit = normalizeCommitListLimit(limit)
	cursor, err := decodeCommitPageToken(pageToken)
	if err != nil {
		return nil, err
	}
	prefixes = normalizeCommitPathPrefixes(prefixes)
	if len(prefixes) == 0 {
		return s.ListCommitPage(ctx, refName, limit, pageToken)
	}
	query, args, err := buildListCommitPageByPathPrefixesQuery(refName, prefixes, cursor, limit)
	if err != nil {
		return nil, err
	}
	return s.queryCommitHitPage(ctx, query, args, limit)
}

func (s *RepositoryStore) queryCommitHitPage(ctx context.Context, query string, args []any, limit int) (*CommitListPage, error) {
	rows, err := s.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type commitHit struct {
		commit      *corev1.Commit
		committedAt time.Time
	}
	hits := make([]commitHit, 0, limit+1)
	for rows.Next() {
		commit, committedAt, err := scanCommitHitRow(rows)
		if err != nil {
			return nil, err
		}
		hits = append(hits, commitHit{commit: commit, committedAt: committedAt})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	nextToken := ""
	if len(hits) > limit {
		var err error
		nextToken, err = encodeCommitPageToken(hits[limit-1].commit.Id, hits[limit-1].committedAt)
		if err != nil {
			return nil, err
		}
		hits = hits[:limit]
	}
	commits := make([]*corev1.Commit, 0, len(hits))
	for _, hit := range hits {
		commits = append(commits, hit.commit)
	}
	return &CommitListPage{Commits: commits, NextPageToken: nextToken}, nil
}

// ListCommitChain walks the first-parent chain of refName inside one read-only
// snapshot transaction, so the head and the commits come from a consistent
// snapshot. It reads only commit rows (written in the publish transaction),
// never the derived path indexes, which may lag the ref.
func (s *RepositoryStore) ListCommitChain(ctx context.Context, refName, stopCommitID string, prefixes []string) (*storage.CommitChain, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	prefixes = normalizeCommitPathPrefixes(prefixes)
	chain, err := s.listCommitChainFrom(ctx, s.readDB(), refName, stopCommitID, prefixes)
	if s.readPool != nil && s.readPool != s.db {
		if errors.Is(err, ErrNotFound) || (err == nil && stopCommitID != "" && !chain.FoundStop) {
			return s.listCommitChainFrom(ctx, s.db, refName, stopCommitID, prefixes)
		}
	}
	return chain, err
}

func (s *RepositoryStore) listCommitChainFrom(ctx context.Context, db *sql.DB, refName, stopCommitID string, prefixes []string) (*storage.CommitChain, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !isMySQLDB(db)})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var headID string
	err = tx.QueryRowContext(ctx, `select commit_id from refs where name = $1`, refName).Scan(&headID)
	if errors.Is(err, sql.ErrNoRows) || headID == "" {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	chain := &storage.CommitChain{}
	var touching []*corev1.Commit
	if !isMySQLDB(db) {
		rows, err := tx.QueryContext(ctx, `
			with recursive chain(id, first_parent_id, depth) as (
				select id, coalesce(nullif(first_parent_id, ''), parent_ids->>0, ''), 0
				from commits
				where id = $1
				union all
				select c.id, coalesce(nullif(c.first_parent_id, ''), c.parent_ids->>0, ''), ch.depth + 1
				from chain ch
				join commits c on c.id = ch.first_parent_id
				where ch.first_parent_id <> ''
				  and ($2 = '' or ch.id <> $2)
				  and ch.depth + 1 < $3
			)
			select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
			       c.message, c.created_at, c.changed_paths
			from chain ch
			join commits c on c.id = ch.id
			order by ch.depth asc
		`, headID, stopCommitID, maxCommitWalkSteps)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		step := 0
		for rows.Next() {
			var (
				commit      corev1.Commit
				parentJSON  []byte
				changedJSON []byte
				createdAt   time.Time
			)
			if err := rows.Scan(
				&commit.Id, &parentJSON, &commit.RootTreeId,
				&commit.Author, &commit.Message, &createdAt, &changedJSON,
			); err != nil {
				return nil, err
			}
			if step == 0 {
				chain.HeadCommitID = commit.Id
			}
			step++
			if stopCommitID != "" && commit.Id == stopCommitID {
				chain.FoundStop = true
				break
			}
			if err := decodeJSON(changedJSON, &commit.ChangedPaths); err != nil {
				return nil, err
			}
			if !commitTouchesPrefixes(commit.ChangedPaths, prefixes) {
				continue
			}
			commit.CreatedAt = formatTime(createdAt)
			if err := decodeJSON(parentJSON, &commit.ParentIds); err != nil {
				return nil, err
			}
			touching = append(touching, &commit)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		seen := map[string]bool{}
		curr := headID
		for steps := 0; steps < maxCommitWalkSteps && curr != ""; steps++ {
			if seen[curr] {
				break
			}
			seen[curr] = true
			commit, nextID, err := loadCommitWithFirstParent(ctx, tx, curr)
			if errors.Is(err, ErrNotFound) {
				break
			}
			if err != nil {
				return nil, err
			}
			if steps == 0 {
				chain.HeadCommitID = commit.Id
			}
			if stopCommitID != "" && commit.Id == stopCommitID {
				chain.FoundStop = true
				break
			}
			if commitTouchesPrefixes(commit.ChangedPaths, prefixes) {
				touching = append(touching, commit)
			}
			curr = nextID
		}
	}
	if chain.HeadCommitID == "" {
		return nil, ErrNotFound
	}
	slices.Reverse(touching)
	chain.Commits = touching
	return chain, nil
}

func (s *RepositoryStore) CommitAncestry(ctx context.Context, startCommitID string, limit int) ([]string, error) {
	if limit <= 0 {
		limit = 1 << 30
	}
	out, err := commitAncestryFrom(ctx, s.readDB(), startCommitID, limit)
	if errors.Is(err, ErrNotFound) && s.readPool != nil && s.readPool != s.db {
		return commitAncestryFrom(ctx, s.db, startCommitID, limit)
	}
	return out, err
}

func commitAncestryFrom(ctx context.Context, q dbtx, startCommitID string, limit int) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	curr := startCommitID
	for len(out) < limit && curr != "" {
		if seen[curr] {
			break
		}
		seen[curr] = true
		nextID, exists, err := loadFirstParentID(ctx, q, curr)
		if err != nil {
			return nil, err
		}
		if !exists {
			break
		}
		out = append(out, curr)
		curr = nextID
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

// commitTouchesPrefixes reports whether any changed path lies inside a prefix
// or is an ancestor directory of one (for example an account root change).
func commitTouchesPrefixes(changed, prefixes []string) bool {
	for _, p := range changed {
		for _, prefix := range prefixes {
			if prefix == "/" || p == prefix ||
				strings.HasPrefix(p, prefix+"/") || strings.HasPrefix(prefix, p+"/") {
				return true
			}
		}
	}
	return false
}

func buildListCommitPageByEntityRefsQuery(d sqldb.Dialect, refName string, refs []HistoryEntityRef, cursor *storage.CommitPageCursor, limit int) (string, []any, error) {
	where, args := commitEntityRefWhere(d, refName, refs)
	innerCursorWhere := ""
	outerCursorWhere := ""
	if cursor != nil {
		committedAt, err := cursor.CommittedAtTime()
		if err != nil {
			return "", nil, err
		}
		committedAtArg := len(args) + 1
		commitIDArg := len(args) + 2
		// Push the inclusive timestamp bound inside GROUP BY so the database
		// can use (target_ref, account_id, entity_id, committed_at DESC) early,
		// while preserving exact (committed_at, commit_id) tie-breaking outside.
		innerCursorWhere = fmt.Sprintf(" and ce.committed_at <= $%d", committedAtArg)
		outerCursorWhere = fmt.Sprintf("where grouped.committed_at < $%d or (grouped.committed_at = $%d and grouped.commit_id < $%d)", committedAtArg, committedAtArg, commitIDArg)
		args = append(args, committedAt, cursor.CommitID)
	}
	args = append(args, limit+1)
	query := `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select grouped.commit_id, grouped.committed_at
			from (
				select ce.commit_id, max(ce.committed_at) as committed_at
				from commit_entity_changes ce
				where ` + where + innerCursorWhere + `
				group by ce.commit_id
			) grouped
			` + outerCursorWhere + `
			order by grouped.committed_at desc, grouped.commit_id desc
			limit $` + fmt.Sprint(len(args)) + `
		) hits
		join commits c on c.id = hits.commit_id
		order by hits.committed_at desc, c.id desc
	`
	return query, args, nil
}

func (s *RepositoryStore) ListCommitPageByEntityRefs(ctx context.Context, refName string, refs []HistoryEntityRef, limit int, pageToken string) (*CommitListPage, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	limit = normalizeCommitListLimit(limit)
	cursor, err := decodeCommitPageToken(pageToken)
	if err != nil {
		return nil, err
	}
	refs = normalizeHistoryEntityRefs(refs)
	if len(refs) == 0 {
		return &CommitListPage{}, nil
	}
	query, args, err := buildListCommitPageByEntityRefsQuery(dialectForDB(s.readDB()), refName, refs, cursor, limit)
	if err != nil {
		return nil, err
	}
	return s.queryCommitHitPage(ctx, query, args, limit)
}

func buildListCommitPageByEntityRefsOrPathPrefixesQuery(d sqldb.Dialect, refName string, refs []HistoryEntityRef, prefixes []string, cursor *storage.CommitPageCursor, limit int) (string, []any, error) {
	entityWhere, args := commitEntityRefWhere(d, refName, refs)
	pathWhere, pathArgs := commitPathPrefixWhere(refName, prefixes)
	pathOffset := len(args)
	pathWhere = shiftPostgresPlaceholders(pathWhere, pathOffset)
	args = append(args, pathArgs...)
	innerEntityCursorWhere := ""
	innerPathCursorWhere := ""
	outerCursorWhere := ""
	if cursor != nil {
		committedAt, err := cursor.CommittedAtTime()
		if err != nil {
			return "", nil, err
		}
		committedAtArg := len(args) + 1
		commitIDArg := len(args) + 2
		// Push the inclusive timestamp bound into both UNION ALL inputs before
		// GROUP BY, keeping exact (committed_at, commit_id) tie-breaking outside.
		innerEntityCursorWhere = fmt.Sprintf(" and ce.committed_at <= $%d", committedAtArg)
		innerPathCursorWhere = fmt.Sprintf(" and cp.committed_at <= $%d", committedAtArg)
		outerCursorWhere = fmt.Sprintf("where grouped.committed_at < $%d or (grouped.committed_at = $%d and grouped.commit_id < $%d)", committedAtArg, committedAtArg, commitIDArg)
		args = append(args, committedAt, cursor.CommitID)
	}
	args = append(args, limit+1)
	query := `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select grouped.commit_id, grouped.committed_at
			from (
				select source.commit_id, max(source.committed_at) as committed_at
				from (
					select ce.commit_id, ce.committed_at
					from commit_entity_changes ce
					where ` + entityWhere + innerEntityCursorWhere + `
					union all
					select cp.commit_id, cp.committed_at
					from commit_changed_paths cp
					where ` + pathWhere + innerPathCursorWhere + `
				) source
				group by source.commit_id
			) grouped
			` + outerCursorWhere + `
			order by grouped.committed_at desc, grouped.commit_id desc
			limit $` + fmt.Sprint(len(args)) + `
		) hits
		join commits c on c.id = hits.commit_id
		order by hits.committed_at desc, c.id desc
	`
	return query, args, nil
}

func (s *RepositoryStore) ListCommitPageByEntityRefsOrPathPrefixes(ctx context.Context, refName string, refs []HistoryEntityRef, prefixes []string, limit int, pageToken string) (*CommitListPage, error) {
	if refName == "" {
		refName = DefaultTargetRef
	}
	refs = normalizeHistoryEntityRefs(refs)
	prefixes = normalizeCommitPathPrefixes(prefixes)
	if len(refs) == 0 {
		return s.ListCommitPageByPathPrefixes(ctx, refName, prefixes, limit, pageToken)
	}
	if len(prefixes) == 0 {
		return s.ListCommitPageByEntityRefs(ctx, refName, refs, limit, pageToken)
	}
	limit = normalizeCommitListLimit(limit)
	cursor, err := decodeCommitPageToken(pageToken)
	if err != nil {
		return nil, err
	}
	query, args, err := buildListCommitPageByEntityRefsOrPathPrefixesQuery(dialectForDB(s.readDB()), refName, refs, prefixes, cursor, limit)
	if err != nil {
		return nil, err
	}
	return s.queryCommitHitPage(ctx, query, args, limit)
}
