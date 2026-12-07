package vfs

import "context"

// MetaStore is the minimal metadata persistence contract required by FS.
//
// Implementations can be backed by memory (vfs/memory), PostgreSQL, MySQL,
// SQLite, FoundationDB, or any transactional store capable of atomic
// CompareAndSwapRef. Backends that support multi-statement database
// transactions should also implement TxStore so Commit writes the commit row,
// advances the ref, and executes optional caller hooks in a single transaction.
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

// MetaTx is a transactional metadata handle passed to TxStore.WithTx callbacks.
// All mutations made through MetaTx commit or roll back atomically together.
type MetaTx interface {
	// GetRef reads (and in SQL backends may row-lock) the current state of name.
	GetRef(ctx context.Context, name string) (Ref, error)
	// PutCommit records commit and its path-level changes inside the transaction.
	PutCommit(ctx context.Context, commit Commit, changes []FileChange) error
	// CompareAndSwapRef updates name from expectedCommitID to next inside the
	// transaction, returning ErrConflict if the head has moved.
	CompareAndSwapRef(ctx context.Context, name, expectedCommitID string, next Ref) error
}

// TxStore is an optional extension to MetaStore implemented by database-backed
// and transactional in-memory stores. When MetaStore implements TxStore, FS
// executes ref verification, commit insertion, ref advancement, and any
// CommitRequest.OnCommitTx hook inside a single atomic transaction.
type TxStore interface {
	WithTx(ctx context.Context, fn func(ctx context.Context, tx MetaTx) error) error
}
