package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/vfs"
)

type RepositoryStore struct {
	db           *sql.DB
	readPool     *sql.DB
	trees        *treestore.Store
	vfs          *vfs.FS
	leases       storage.LeaseCoordinator
	globalFreeze *globalRefFreezeState
}

// SetLeaseCoordinator overrides the LeaseCoordinator used by direct ref writers
// such as EnsureDirectories.
func (s *RepositoryStore) SetLeaseCoordinator(coord storage.LeaseCoordinator) {
	s.leases = coord
}

func (s *RepositoryStore) readDB() *sql.DB {
	if s.readPool != nil {
		return s.readPool
	}
	return s.db
}

type CommitListPage = storage.CommitListPage

type HistoryEntityRef = storage.HistoryEntityRef

type CurrentPathEntity = storage.CurrentPathEntity

func (s *RepositoryStore) GetRef(ctx context.Context, name string) (*corev1.Ref, error) {
	return s.getRefFrom(ctx, s.db, name)
}

func (s *RepositoryStore) getRefFrom(ctx context.Context, q dbtx, name string) (*corev1.Ref, error) {
	var ref corev1.Ref
	var updatedAt time.Time
	err := q.QueryRowContext(ctx, `
		select name, commit_id, updated_at, coalesce(updated_by, '')
		from refs
		where name = $1
	`, name).Scan(&ref.Name, &ref.CommitId, &updatedAt, &ref.UpdatedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	ref.UpdatedAt = formatTime(updatedAt)
	return &ref, nil
}

func (s *RepositoryStore) GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error) {
	commit, err := getCommitFrom(ctx, s.readDB(), commitID)
	if errors.Is(err, ErrNotFound) && s.readPool != nil && s.readPool != s.db {
		return getCommitFrom(ctx, s.db, commitID)
	}
	return commit, err
}

func getCommitFrom(ctx context.Context, q dbtx, commitID string) (*corev1.Commit, error) {
	var commit corev1.Commit
	var parentJSON, changedJSON []byte
	var createdAt time.Time
	err := q.QueryRowContext(ctx, `
		select id, parent_ids, root_tree_id, coalesce(author_subject_id, ''),
		       message, created_at, changed_paths
		from commits
		where id = $1
	`, commitID).Scan(&commit.Id, &parentJSON, &commit.RootTreeId, &commit.Author, &commit.Message, &createdAt, &changedJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	commit.CreatedAt = formatTime(createdAt)
	if err := decodeJSON(parentJSON, &commit.ParentIds); err != nil {
		return nil, err
	}
	if err := decodeJSON(changedJSON, &commit.ChangedPaths); err != nil {
		return nil, err
	}
	return &commit, nil
}

// GetCommits reads many commits in one query.
func (s *RepositoryStore) GetCommits(ctx context.Context, commitIDs []string) (map[string]*corev1.Commit, error) {
	out := map[string]*corev1.Commit{}
	if len(commitIDs) == 0 {
		return out, nil
	}
	uniqueIDs := uniqueStringsPreservingOrder(commitIDs)
	if err := getCommitsFrom(ctx, s.readDB(), uniqueIDs, out); err != nil {
		return nil, err
	}
	if s.readPool != nil && s.readPool != s.db && len(out) < len(uniqueIDs) {
		missing := make([]string, 0, len(uniqueIDs)-len(out))
		for _, id := range uniqueIDs {
			if _, ok := out[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) > 0 {
			if err := getCommitsFrom(ctx, s.db, missing, out); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

func uniqueStringsPreservingOrder(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func getCommitsFrom(ctx context.Context, q dbtx, commitIDs []string, out map[string]*corev1.Commit) error {
	return sqldb.ChunkSlice(commitIDs, 1000, func(chunk []string) error {
		inSQL, args := inClauseStrings(1, chunk)
		rows, err := q.QueryContext(ctx, `
			select id, parent_ids, root_tree_id, coalesce(author_subject_id, ''),
			       message, created_at, changed_paths
			from commits
			where id in (`+inSQL+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var commit corev1.Commit
			var parentJSON, changedJSON []byte
			var createdAt time.Time
			if err := rows.Scan(&commit.Id, &parentJSON, &commit.RootTreeId, &commit.Author, &commit.Message, &createdAt, &changedJSON); err != nil {
				return err
			}
			commit.CreatedAt = formatTime(createdAt)
			if err := decodeJSON(parentJSON, &commit.ParentIds); err != nil {
				return err
			}
			if err := decodeJSON(changedJSON, &commit.ChangedPaths); err != nil {
				return err
			}
			out[commit.Id] = &commit
		}
		return rows.Err()
	})
}

func (s *RepositoryStore) GetFile(ctx context.Context, commitID, p string) (*FileEntry, error) {
	if entry, handled, err := s.getFileFromMaterializedHead(ctx, "", commitID, p); handled {
		return entry, err
	}
	rootTreeID, err := s.rootTreeIDForCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	return s.getFileFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) RootTreeForCommit(ctx context.Context, commitID string) (string, error) {
	return s.rootTreeIDForCommit(ctx, commitID)
}

func (s *RepositoryStore) HasCommitWithRootTree(ctx context.Context, rootTreeID string) (bool, error) {
	if rootTreeID == "" {
		return false, nil
	}
	exists, err := hasCommitWithRootTreeFrom(ctx, s.readDB(), rootTreeID)
	if err != nil || exists {
		return exists, err
	}
	if s.readPool != nil && s.readPool != s.db {
		return hasCommitWithRootTreeFrom(ctx, s.db, rootTreeID)
	}
	return false, nil
}

func hasCommitWithRootTreeFrom(ctx context.Context, q dbtx, rootTreeID string) (bool, error) {
	var exists bool
	err := q.QueryRowContext(ctx, `
		select exists(select 1 from commits where root_tree_id = $1)
	`, rootTreeID).Scan(&exists)
	return exists, err
}

func (s *RepositoryStore) GetFileAtTree(ctx context.Context, rootTreeID, p string) (*FileEntry, error) {
	return s.getFileFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) GetEntryAtTree(ctx context.Context, rootTreeID, p string) (*TreeEntry, error) {
	return s.getEntryFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) ListDirectoryAtTree(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error) {
	return s.listDirectoryFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) ListTreeAtTree(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error) {
	if s.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	entries, err := s.vfs.AtTree(rootTreeID).ListTree(ctx, p)
	if err != nil {
		return nil, mapVFSError(err, p)
	}
	out := make([]TreeEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, treeEntryFromTree(entry))
	}
	return out, nil
}

func (s *RepositoryStore) WalkTreeAtTree(ctx context.Context, rootTreeID, prefix, afterPath string, visit func(TreeEntry) (bool, error)) error {
	if s.vfs == nil {
		return fmt.Errorf("tree store is not configured")
	}
	err := s.vfs.AtTree(rootTreeID).WalkTree(ctx, prefix, afterPath, func(entry treestore.TreeEntry) (bool, error) {
		return visit(treeEntryFromTree(entry))
	})
	return mapVFSError(err, prefix)
}

func (s *RepositoryStore) ReadSubtreeAtTree(ctx context.Context, rootTreeID, p string, opts storage.SubtreeOptions) (*storage.SubtreeResult, error) {
	if s.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	res, err := s.vfs.AtTree(rootTreeID).ReadSubtree(ctx, p, vfs.SubtreeOptions{
		MaxDepth:       opts.MaxDepth,
		MaxNodes:       opts.MaxNodes,
		MaxEntries:     opts.MaxEntries,
		ExcludeTreeIDs: opts.ExcludeTreeIDs,
		PathFilter:     opts.PathFilter,
	})
	if err != nil {
		return nil, mapVFSError(err, p)
	}
	out := &storage.SubtreeResult{
		Nodes:     make([]storage.SubtreeNode, len(res.Nodes)),
		Truncated: res.Truncated,
	}
	for i, n := range res.Nodes {
		entries := make([]TreeEntry, len(n.Entries))
		for j, e := range n.Entries {
			entries[j] = treeEntryFromTree(e)
		}
		out.Nodes[i] = storage.SubtreeNode{
			Path:      n.Path,
			TreeID:    n.TreeID,
			Entries:   entries,
			Truncated: n.Truncated,
		}
	}
	return out, nil
}

func (s *RepositoryStore) DiffTreeAtTree(ctx context.Context, oldRootTreeID, newRootTreeID, p string) ([]TreeEntry, []string, error) {
	if s.vfs == nil {
		return nil, nil, fmt.Errorf("tree store is not configured")
	}
	oldRoot := s.vfs.AtTree(oldRootTreeID).RootTreeID()
	newRoot := s.vfs.AtTree(newRootTreeID).RootTreeID()
	if oldRoot == newRoot {
		return nil, nil, nil
	}
	changed, removed, ok, err := s.vfs.Trees().DiffTree(ctx, oldRoot, newRoot, p)
	if err != nil {
		return nil, nil, mapVFSError(err, p)
	}
	if !ok {
		prev, err := s.ListTreeAtTree(ctx, oldRoot, p)
		if err != nil {
			return nil, nil, err
		}
		next, err := s.ListTreeAtTree(ctx, newRoot, p)
		if err != nil {
			return nil, nil, err
		}
		out, gone := storage.DiffTreeListings(prev, next)
		return out, gone, nil
	}
	out := make([]TreeEntry, 0, len(changed))
	for _, entry := range changed {
		out = append(out, treeEntryFromTree(entry))
	}
	return out, removed, nil
}

func (s *RepositoryStore) GetEntry(ctx context.Context, commitID, p string) (*TreeEntry, error) {
	if entry, handled, err := s.getEntryFromMaterializedHead(ctx, "", commitID, p); handled {
		return entry, err
	}
	rootTreeID, err := s.rootTreeIDForCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	return s.getEntryFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) ListDirectory(ctx context.Context, commitID, p string) ([]TreeEntry, error) {
	rootTreeID, err := s.rootTreeIDForCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	return s.listDirectoryFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) ListFiles(ctx context.Context, commitID, prefix string) ([]FileEntry, error) {
	rootTreeID, err := s.rootTreeIDForCommit(ctx, commitID)
	if err != nil {
		return nil, err
	}
	return s.listFilesFromTree(ctx, rootTreeID, prefix)
}

// FileChanges reads the history index's file rows for the given commits.
func (s *RepositoryStore) FileChanges(ctx context.Context, refName string, commitIDs []string) ([]storage.FileChange, error) {
	if len(commitIDs) == 0 {
		return nil, nil
	}
	var out []storage.FileChange
	err := sqldb.ChunkSlice(commitIDs, 1000, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{refName}, inArgs...)
		rows, err := s.readDB().QueryContext(ctx, `
			select commit_id, path, coalesce(old_path, ''), change_kind, coalesce(content_hash, '')
			from commit_entity_changes
			where target_ref = $1 and commit_id in (`+inSQL+`) and kind = 'file'
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var change storage.FileChange
			if err := rows.Scan(&change.CommitID, &change.Path, &change.OldPath, &change.ChangeKind, &change.ContentHash); err != nil {
				return err
			}
			out = append(out, change)
		}
		return rows.Err()
	})
	return out, err
}

// FileChangesForEntities reads commit_entity_changes rows restricted to the
// given commits and history entities so blame walks avoid reading unrelated
// file changes in large multi-file commits while still following renames.
func (s *RepositoryStore) FileChangesForEntities(ctx context.Context, refName string, commitIDs []string, entities []storage.HistoryEntityRef) ([]storage.FileChange, error) {
	if len(commitIDs) == 0 {
		return nil, nil
	}
	if len(entities) == 0 {
		return s.FileChanges(ctx, refName, commitIDs)
	}
	var out []storage.FileChange
	err := sqldb.ChunkSlice(commitIDs, 500, func(chunk []string) error {
		inSQL, inArgs := inClauseStrings(2, chunk)
		args := append([]any{refName}, inArgs...)
		entityClauses := make([]string, 0, len(entities))
		for _, e := range entities {
			p1 := len(args) + 1
			p2 := len(args) + 2
			if e.BeforeCommittedAt != nil {
				p3 := len(args) + 3
				entityClauses = append(entityClauses, fmt.Sprintf("(account_id = $%d and entity_id = $%d and committed_at < $%d)", p1, p2, p3))
				args = append(args, e.AccountID, e.EntityID, e.BeforeCommittedAt.UTC())
			} else {
				entityClauses = append(entityClauses, fmt.Sprintf("(account_id = $%d and entity_id = $%d)", p1, p2))
				args = append(args, e.AccountID, e.EntityID)
			}
		}
		rows, err := s.readDB().QueryContext(ctx, `
			select commit_id, path, coalesce(old_path, ''), change_kind, coalesce(content_hash, '')
			from commit_entity_changes
			where target_ref = $1
			  and commit_id in (`+inSQL+`)
			  and kind = 'file'
			  and (`+strings.Join(entityClauses, " or ")+`)
		`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var change storage.FileChange
			if err := rows.Scan(&change.CommitID, &change.Path, &change.OldPath, &change.ChangeKind, &change.ContentHash); err != nil {
				return err
			}
			out = append(out, change)
		}
		return rows.Err()
	})
	return out, err
}

// EntityPathsForEntities returns every distinct path (including old_path across
// moves) recorded for entities on refName so path-scoped blame snapshot queries
// stay accurate across file renames.
func (s *RepositoryStore) EntityPathsForEntities(ctx context.Context, refName string, entities []storage.HistoryEntityRef) ([]string, error) {
	if len(entities) == 0 {
		return nil, nil
	}
	args := []any{refName}
	entityClauses := make([]string, 0, len(entities))
	for _, e := range entities {
		p1 := len(args) + 1
		p2 := len(args) + 2
		if e.BeforeCommittedAt != nil {
			p3 := len(args) + 3
			entityClauses = append(entityClauses, fmt.Sprintf("(account_id = $%d and entity_id = $%d and committed_at < $%d)", p1, p2, p3))
			args = append(args, e.AccountID, e.EntityID, e.BeforeCommittedAt.UTC())
		} else {
			entityClauses = append(entityClauses, fmt.Sprintf("(account_id = $%d and entity_id = $%d)", p1, p2))
			args = append(args, e.AccountID, e.EntityID)
		}
	}
	rows, err := s.readDB().QueryContext(ctx, `
		select distinct path, coalesce(old_path, '')
		from commit_entity_changes
		where target_ref = $1
		  and kind = 'file'
		  and (`+strings.Join(entityClauses, " or ")+`)
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for rows.Next() {
		var p, oldP string
		if err := rows.Scan(&p, &oldP); err != nil {
			return nil, err
		}
		add(p)
		add(oldP)
	}
	return out, rows.Err()
}
