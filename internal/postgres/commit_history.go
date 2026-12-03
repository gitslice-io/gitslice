package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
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
	ref, err := s.GetRef(ctx, refName)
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
			nextID, exists, err := loadFirstParentID(ctx, s.db, curr)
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
		commit, nextID, err := loadCommitWithFirstParent(ctx, s.db, curr)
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
	where, args := commitPathPrefixWhere(refName, prefixes)
	cursorWhere := ""
	if cursor != nil {
		committedAt, err := cursor.CommittedAtTime()
		if err != nil {
			return nil, err
		}
		committedAtArg := len(args) + 1
		commitIDArg := len(args) + 2
		cursorWhere = fmt.Sprintf("where hits.committed_at < $%d or (hits.committed_at = $%d and hits.commit_id < $%d)", committedAtArg, committedAtArg, commitIDArg)
		args = append(args, committedAt, cursor.CommitID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select cp.commit_id, max(cp.committed_at) as committed_at
			from commit_changed_paths cp
			where `+where+`
			group by cp.commit_id
		) hits
		join commits c on c.id = hits.commit_id
		`+cursorWhere+`
		order by hits.committed_at desc, c.id desc
		limit $`+fmt.Sprint(len(args))+`
	`, args...)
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
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: !isMySQLDB(s.db)})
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
	seen := map[string]bool{}
	var out []string
	curr := startCommitID
	for len(out) < limit && curr != "" {
		if seen[curr] {
			break
		}
		seen[curr] = true
		nextID, exists, err := loadFirstParentID(ctx, s.db, curr)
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
	where, args := commitEntityRefWhere(dialectForDB(s.db), refName, refs)
	cursorWhere := ""
	if cursor != nil {
		committedAt, err := cursor.CommittedAtTime()
		if err != nil {
			return nil, err
		}
		committedAtArg := len(args) + 1
		commitIDArg := len(args) + 2
		cursorWhere = fmt.Sprintf("where hits.committed_at < $%d or (hits.committed_at = $%d and hits.commit_id < $%d)", committedAtArg, committedAtArg, commitIDArg)
		args = append(args, committedAt, cursor.CommitID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select ce.commit_id, max(ce.committed_at) as committed_at
			from commit_entity_changes ce
			where `+where+`
			group by ce.commit_id
		) hits
		join commits c on c.id = hits.commit_id
		`+cursorWhere+`
		order by hits.committed_at desc, c.id desc
		limit $`+fmt.Sprint(len(args))+`
	`, args...)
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
	entityWhere, args := commitEntityRefWhere(dialectForDB(s.db), refName, refs)
	pathWhere, pathArgs := commitPathPrefixWhere(refName, prefixes)
	pathOffset := len(args)
	pathWhere = shiftPostgresPlaceholders(pathWhere, pathOffset)
	args = append(args, pathArgs...)
	cursorWhere := ""
	if cursor != nil {
		committedAt, err := cursor.CommittedAtTime()
		if err != nil {
			return nil, err
		}
		committedAtArg := len(args) + 1
		commitIDArg := len(args) + 2
		cursorWhere = fmt.Sprintf("where hits.committed_at < $%d or (hits.committed_at = $%d and hits.commit_id < $%d)", committedAtArg, committedAtArg, commitIDArg)
		args = append(args, committedAt, cursor.CommitID)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, `
		select c.id, c.parent_ids, c.root_tree_id, coalesce(c.author_subject_id, ''),
		       c.message, c.created_at, c.changed_paths, hits.committed_at
		from (
			select source.commit_id, max(source.committed_at) as committed_at
			from (
				select ce.commit_id, ce.committed_at
				from commit_entity_changes ce
				where `+entityWhere+`
				union all
				select cp.commit_id, cp.committed_at
				from commit_changed_paths cp
				where `+pathWhere+`
			) source
			group by source.commit_id
		) hits
		join commits c on c.id = hits.commit_id
		`+cursorWhere+`
		order by hits.committed_at desc, c.id desc
		limit $`+fmt.Sprint(len(args))+`
	`, args...)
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
