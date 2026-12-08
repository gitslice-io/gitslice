package storage

import "context"

// BlameSnapshot is the blame of one version of a file: the version the file
// had right after CommitID changed it (design/27_blame.md). Owners holds, for
// each line, the commit that last changed it. A blame of a later version is
// this snapshot carried through one diff per later change, so snapshots make
// repeat blames cost a diff or two instead of a walk through the history.
type BlameSnapshot struct {
	CommitID    string
	Path        string
	ContentHash string
	// Truncated: the history walk that produced it stopped before the file's
	// first commit, so its oldest owner may be where the walk ended.
	Truncated bool
	Owners    []string
}

// BlameStore keeps blame snapshots. They are derived data: deleting them
// costs only a slower next blame.
type BlameStore interface {
	// BlameSnapshots returns the stored snapshots of the given commits, by
	// commit id and then path.
	BlameSnapshots(ctx context.Context, commitIDs []string) (map[string]map[string]*BlameSnapshot, error)
	// PutBlameSnapshot stores a snapshot; storing one that exists is a no-op.
	PutBlameSnapshot(ctx context.Context, snapshot BlameSnapshot) error
}

// PathBlameStore optionally extends BlameStore with path-filtered batch reads
// and direct single-snapshot lookups so blame walks avoid fetching unrelated
// files' offloaded snapshots from object storage.
type PathBlameStore interface {
	BlameStore
	// BlameSnapshotsForPaths returns stored snapshots for commitIDs restricted
	// to the given paths (falling back to all paths if paths is empty).
	BlameSnapshotsForPaths(ctx context.Context, commitIDs, paths []string) (map[string]map[string]*BlameSnapshot, error)
	// BlameSnapshot returns the stored snapshot for a single (commitID, path)
	// pair, or (nil, nil) if none exists.
	BlameSnapshot(ctx context.Context, commitID, path string) (*BlameSnapshot, error)
}

// EntityFileChangeReader optionally extends RepositoryStore with entity-scoped
// file change reads so blame walks on repos with large multi-file commits only
// read history rows belonging to the tracked file (including across renames).
type EntityFileChangeReader interface {
	FileChangesForEntities(ctx context.Context, refName string, commitIDs []string, entities []HistoryEntityRef) ([]FileChange, error)
	EntityPathsForEntities(ctx context.Context, refName string, entities []HistoryEntityRef) ([]string, error)
}
