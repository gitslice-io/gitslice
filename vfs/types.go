package vfs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/core/diffutil"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/vfs/blame"
)

const (
	// DefaultRef is the default branch/ref name when callers omit CommitRequest.Ref.
	DefaultRef = "refs/main"
	// DefaultFileMode is the POSIX mode applied when an Edit leaves Mode unset.
	DefaultFileMode uint32 = 0o100644
	// DefaultMaxLandingRetries bounds optimistic CAS retries under parallel commits.
	DefaultMaxLandingRetries = 16
)

var (
	// ErrNotFound reports a missing ref, commit, or repository path.
	ErrNotFound = errors.New("not found")
	// ErrConflict reports an optimistic concurrency or 3-way merge conflict.
	ErrConflict = errors.New("conflict")
	// ErrInvalidPath reports an invalid repository path.
	ErrInvalidPath = errors.New("invalid path")
	// ErrScopeViolation reports a read or write outside a View's allowed prefixes.
	ErrScopeViolation = errors.New("path outside view scope")
	// ErrEmptyCommit reports a commit with no effective tree changes.
	ErrEmptyCommit = errors.New("commit produces no changes")
	// ErrNotDirectory reports a directory operation targeting a non-directory entry.
	ErrNotDirectory = treestore.ErrNotDirectory
)

// ChangeKind classifies a file change within a commit.
type ChangeKind string

const (
	ChangeAdded    ChangeKind = "added"
	ChangeModified ChangeKind = "modified"
	ChangeDeleted  ChangeKind = "deleted"
	ChangeMoved    ChangeKind = "moved"
	ChangeMkdir    ChangeKind = "mkdir"
)

// Ref points a mutable name (such as "refs/main") to an immutable Commit ID.
type Ref struct {
	Name      string
	CommitID  string
	Version   int64
	UpdatedAt time.Time
	UpdatedBy string
}

// Commit is an immutable snapshot in the versioned filesystem's history.
type Commit struct {
	ID           string
	ParentIDs    []string
	RootTreeID   string
	Author       string
	Message      string
	CreatedAt    time.Time
	ChangedPaths []string
}

// Edit describes a single file mutation in a CommitRequest.
//
// Callers may provide raw bytes in Content (which FS hashes and stores into
// objectstore) or a pre-stored ContentHash + Size. Set Delete=true to remove a
// path, or MoveFrom to rename/move an existing file (optionally modifying its
// contents in the same step).
type Edit struct {
	Path        string
	Content     []byte
	BlobID      string
	ContentHash string
	Size        int64
	Mode        uint32
	Delete      bool
	Mkdir       bool
	MoveFrom    string
}

// FileChange records one path-level mutation produced by a Commit.
type FileChange struct {
	Path           string
	PreviousPath   string
	Kind           ChangeKind
	OldContentHash string
	NewContentHash string
	OldMode        uint32
	NewMode        uint32
}

// CommitRequest specifies a candidate commit to land on Ref.
type CommitRequest struct {
	// Ref is the target ref to advance (defaults to DefaultRef).
	Ref string
	// BaseCommitID is the commit the edits were authored against. Leave empty
	// when creating the initial commit on a new ref or committing directly onto
	// the current head.
	BaseCommitID string
	// Edits are the file additions, modifications, deletions, or moves to apply.
	Edits []Edit
	// Author identifies the human or agent creating the commit.
	Author string
	// Message is the commit message.
	Message string
	// AutoMerge enables line-level 3-way merging (diffutil.Merge3) when another
	// commit modified the same file concurrently since BaseCommitID. Disjoint
	// paths always rebase automatically regardless of AutoMerge.
	AutoMerge bool
	// AllowedPrefixes, when non-empty, restricts every edit (including MoveFrom)
	// to paths within at least one listed prefix.
	AllowedPrefixes []string
	// MergeOptions optionally overrides FS-level merge hooks/limits for this commit.
	MergeOptions *MergeOptions
	// OnCommitTx runs inside TxStore.WithTx (when MetaStore implements TxStore)
	// after commit insertion and ref CAS, allowing database-backed servers to
	// update secondary tables (path heads, outbox, history indexes) in the same
	// SQL transaction. Returning an error rolls back the entire transaction;
	// returning ErrConflict without wrapping aborts/retries cleanly.
	OnCommitTx func(ctx context.Context, tx MetaTx, commit Commit, changes []FileChange) error
	// BeforeCommitTx runs inside TxStore.WithTx after locking the ref head and
	// verifying expectedCommitID, before inserting the commit or updating the
	// ref. Returning a non-nil error aborts and rolls back the transaction
	// without retrying (unless the error is ErrRetryableConflict).
	BeforeCommitTx func(ctx context.Context, tx MetaTx, headCommitID string, newRootTreeID string, changes []FileChange) error
}

// CommitResult reports the landed commit and whether optimistic parallel
// landing rebased or auto-merged concurrent changes.
type CommitResult struct {
	Commit      Commit
	Rebased     bool
	AutoMerged  bool
	MergedPaths []string
}

// Conflict describes a single path that could not be automatically merged
// during parallel landing.
type Conflict struct {
	Path   string
	Class  string
	Reason string
	Base   []byte
	Ours   []byte
	Theirs []byte
	Merged []byte
	Hunks  []diffutil.ConflictHunk
}

// ConflictError is returned when Commit encounters one or more unresolvable
// path conflicts. It wraps ErrConflict so errors.Is(err, vfs.ErrConflict) is true.
type ConflictError struct {
	Ref          string
	BaseCommitID string
	HeadCommitID string
	Conflicts    []Conflict
}

func (e *ConflictError) Error() string {
	paths := make([]string, 0, len(e.Conflicts))
	for _, c := range e.Conflicts {
		paths = append(paths, c.Path)
	}
	return fmt.Sprintf("conflict landing onto %s (%s): %s", e.Ref, e.HeadCommitID, strings.Join(paths, ", "))
}

func (e *ConflictError) Unwrap() error {
	return ErrConflict
}

// TreeDiff summarizes structural differences between two revisions.
type TreeDiff struct {
	OldCommitID string
	NewCommitID string
	Changed     []treestore.TreeEntry
	Removed     []string
	Changes     []FileChange
}

// LogQuery filters commits returned by FS.Log and MetaStore.ListCommits.
type LogQuery struct {
	// Ref specifies which ref to start walking from when StartCommitID is empty.
	Ref string
	// StartCommitID starts the walk at an explicit commit ID instead of Ref.
	StartCommitID string
	// Path filters to commits touching one canonical file or directory path.
	Path string
	// Prefixes filters to commits touching any path under at least one prefix.
	Prefixes []string
	// FollowMoves follows file renames backwards when Path is a single file.
	FollowMoves bool
	// Limit bounds the number of commits returned (defaults to 50).
	Limit int
	// Cursor resumes pagination from a previous CommitPage.NextCursor.
	Cursor string
}

// CommitPage is one paginated slice of commit history.
type CommitPage struct {
	Commits    []Commit
	NextCursor string
}

// Re-export treestore subtree types and blame types so callers can work with
// them directly from package vfs.
type (
	SubtreeOptions     = treestore.SubtreeOptions
	SubtreeNode        = treestore.SubtreeNode
	SubtreeResult      = treestore.SubtreeResult
	BlameCommit        = blame.CommitInfo
	BlameRange         = blame.Range
	BlameResult        = blame.Result
	BlameSnapshot      = blame.Snapshot
	BlameSnapshotStore = blame.SnapshotStore
)
