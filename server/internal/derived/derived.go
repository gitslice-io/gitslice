// Package derived implements a pure, versioned derived data framework
// inspired by Meta's Mononoke Derived Data architecture.
//
// Every derived artifact is a deterministic function of immutable commit and
// Merkle tree objects, keyed by (commit_id, name, version) (and by
// (tree_id, name, version) for incremental subtree reuse) and persisted
// immutably in ObjectStore as zstd-compressed JSON.
package derived

import (
	"context"
	"errors"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

var (
	// ErrUnknownDeriver is returned when requesting a deriver name that has not
	// been registered on a Manager.
	ErrUnknownDeriver = errors.New("derived: unknown deriver")
	// ErrInvalidName is returned when a deriver name violates key safety rules.
	ErrInvalidName = errors.New("derived: invalid deriver name")
	// ErrInvalidVersion is returned when a deriver version is <= 0.
	ErrInvalidVersion = errors.New("derived: invalid deriver version")
	// ErrInvalidID is returned when a commit, tree, or skeleton ID is not a
	// canonical "sha256:<64-lowercase-hex>" identifier.
	ErrInvalidID = errors.New("derived: invalid sha256 object id")
	// ErrNotDirectory is returned when a directory-only query targets a non-directory path.
	ErrNotDirectory = errors.New("derived: path is not a directory")
	// ErrMaxDepthExceeded is returned when a tree exceeds the maximum supported depth.
	ErrMaxDepthExceeded = errors.New("derived: maximum tree depth exceeded")
	// ErrCycleDetected is returned when a corrupted tree references an ancestor tree ID.
	ErrCycleDetected = errors.New("derived: tree cycle detected")
)

// CommitStore provides read-only commit metadata lookup for derivation.
// storage.RepositoryStore satisfies this interface.
type CommitStore interface {
	GetCommit(ctx context.Context, commitID string) (*corev1.Commit, error)
}

// Deriver computes a deterministic, immutable derived artifact for a commit.
// Implementations must be pure functions of the commit's tree (and optionally
// already-derived artifacts of parent commits or content-addressed subtrees).
type Deriver interface {
	// Name returns the unique identifier of this derived data type
	// (e.g. "fsnodes", "skeleton_manifests"). Must match ^[a-z0-9][a-z0-9_-]{0,63}$.
	Name() string
	// Version returns the positive schema/algorithm version (>= 1). Bumping
	// Version isolates new artifacts into a separate ObjectStore prefix and
	// cache namespace without invalidating or overwriting prior versions.
	Version() int
	// Derive computes the derived artifact for commit using env.
	Derive(ctx context.Context, env *Env, commit *corev1.Commit) (any, error)
	// Encode serializes a derived value to deterministic JSON bytes.
	Encode(value any) ([]byte, error)
	// Decode deserializes JSON bytes produced by Encode back into a value.
	Decode(data []byte) (any, error)
}

// TreeDeriver is an optional extension implemented by derivers that decompose
// derivation into content-addressed per-tree_id artifacts for O(changed dirs)
// incremental reuse across commits.
type TreeDeriver interface {
	Deriver
	// DeriveTree computes the derived artifact for a single Merkle tree node.
	DeriveTree(ctx context.Context, env *Env, treeID string) (any, error)
	// EncodeTree serializes a per-tree derived artifact to deterministic JSON.
	EncodeTree(value any) ([]byte, error)
	// DecodeTree deserializes a per-tree derived artifact from JSON.
	DecodeTree(data []byte) (any, error)
}

// Cloner is an optional interface implemented by derivers whose returned
// artifacts contain slices, maps, or pointers so Manager can return defensive
// copies from its in-memory LRU cache.
type Cloner interface {
	Clone(value any) any
}

// TreeCloner is an optional interface for cloning cached per-tree artifacts.
type TreeCloner interface {
	CloneTree(value any) any
}

// Stats reports cumulative cache and derivation counters for a Manager.
type Stats struct {
	CommitCacheHits        int64
	CommitObjectHits       int64
	CommitDerivations      int64
	TreeCacheHits          int64
	TreeObjectHits         int64
	TreeDerivations        int64
	SkeletonNodeCacheHits  int64
	SkeletonNodeObjectHits int64
}

// DefaultDeriverNames returns the names of the lightweight tree-metadata
// production derivers run eagerly by indexworker on landed commits.
// SymbolsName remains registered in NewDefaultManager for lazy slice-subtree
// queries rather than eager global-root AST derivation (stateless searchshard
// handles global code/symbol/reference indexing).
func DefaultDeriverNames() []string {
	return []string{FsnodesName, SkeletonManifestsName}
}
