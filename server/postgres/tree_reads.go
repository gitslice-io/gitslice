package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

func (s *RepositoryStore) rootTreeIDForCommit(ctx context.Context, commitID string) (string, error) {
	rootTreeID, err := rootTreeIDForCommitFrom(ctx, s.readDB(), commitID)
	if errors.Is(err, ErrNotFound) && s.readPool != nil && s.readPool != s.db {
		return rootTreeIDForCommitFrom(ctx, s.db, commitID)
	}
	return rootTreeID, err
}

func rootTreeIDForCommitFrom(ctx context.Context, q dbtx, commitID string) (string, error) {
	var rootTreeID string
	err := q.QueryRowContext(ctx, `
		select root_tree_id
		from commits
		where id = $1
	`, commitID).Scan(&rootTreeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return rootTreeID, err
}

func rootTreeIDForCommitTx(ctx context.Context, tx *sql.Tx, commitID string) (string, error) {
	var rootTreeID string
	err := tx.QueryRowContext(ctx, `
		select root_tree_id
		from commits
		where id = $1
	`, commitID).Scan(&rootTreeID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return rootTreeID, err
}

func (s *RepositoryStore) getEntryAtCommitTx(ctx context.Context, tx *sql.Tx, commitID, p string) (*TreeEntry, error) {
	rootTreeID, err := rootTreeIDForCommitTx(ctx, tx, commitID)
	if err != nil {
		return nil, err
	}
	return s.getEntryFromTree(ctx, rootTreeID, p)
}

func (s *RepositoryStore) getFileFromTree(ctx context.Context, rootTreeID, p string) (*FileEntry, error) {
	if s.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	entry, err := s.vfs.AtTree(rootTreeID).GetFile(ctx, p)
	if err != nil {
		return nil, mapVFSError(err, p)
	}
	file := fileEntryFromTree(*entry)
	return &file, nil
}

func (s *RepositoryStore) getEntryFromTree(ctx context.Context, rootTreeID, p string) (*TreeEntry, error) {
	if s.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	entry, err := s.vfs.AtTree(rootTreeID).Stat(ctx, p)
	if err != nil {
		return nil, mapVFSError(err, p)
	}
	out := treeEntryFromTree(*entry)
	return &out, nil
}

func (s *RepositoryStore) listDirectoryFromTree(ctx context.Context, rootTreeID, p string) ([]TreeEntry, error) {
	if s.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	entries, err := s.vfs.AtTree(rootTreeID).ListDir(ctx, p)
	if err != nil {
		return nil, mapVFSError(err, p)
	}
	out := make([]TreeEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, treeEntryFromTree(entry))
	}
	return out, nil
}

func (s *RepositoryStore) listFilesFromTree(ctx context.Context, rootTreeID, prefix string) ([]FileEntry, error) {
	if s.vfs == nil {
		return nil, fmt.Errorf("tree store is not configured")
	}
	files, err := s.vfs.AtTree(rootTreeID).ListFiles(ctx, prefix)
	if err != nil {
		return nil, mapVFSError(err, prefix)
	}
	out := make([]FileEntry, 0, len(files))
	for _, file := range files {
		out = append(out, fileEntryFromTree(file))
	}
	return out, nil
}
