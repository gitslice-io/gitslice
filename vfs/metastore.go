package vfs

import "context"

// MetaStore is the minimal metadata persistence contract required by FS.
//
// Implementations can be backed by memory (vfs/memory), PostgreSQL, SQLite,
// FoundationDB, or any transactional store capable of atomic CompareAndSwapRef.
type MetaStore interface {
	// GetRef returns the current state of name, or ErrNotFound if it does not exist.
	GetRef(ctx context.Context, name string) (Ref, error)
	// CompareAndSwapRef atomically updates name from expectedCommitID ("" for a
	// brand-new ref) to next. Returns ErrConflict if the current ref head does
	// not match expectedCommitID.
	CompareAndSwapRef(ctx context.Context, name, expectedCommitID string, next Ref) error
	// PutCommit durably records an immutable Commit and its path-level FileChanges.
	PutCommit(ctx context.Context, commit Commit, changes []FileChange) error
	// GetCommit loads a single commit by ID, or returns ErrNotFound.
	GetCommit(ctx context.Context, id string) (Commit, error)
	// GetCommits loads commits for the given IDs; missing IDs may be omitted.
	GetCommits(ctx context.Context, ids []string) (map[string]Commit, error)
	// FileChanges returns the recorded FileChanges for commitID.
	FileChanges(ctx context.Context, commitID string) ([]FileChange, error)
}
