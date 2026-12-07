package treestore

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"

	"gitslice.io/gitslice/core/objectid"
)

var ErrNotFound = errors.New("not found")

// TreeFormat selects the node encoding produced by tree mutations.
// Readers always auto-detect v1 JSON vs v2 binary regardless of TreeFormat.
type TreeFormat string

const (
	// TreeFormatAuto writes legacy gitslice.tree.v1 JSON for directories with
	// <= MaxFlatLeafEntries entries and chunked binary gitslice.tree.v2
	// Prolly-tree nodes for wider directories.
	TreeFormatAuto TreeFormat = "auto"
	// TreeFormatV1 forces legacy gitslice.tree.v1 JSON for all directories.
	TreeFormatV1 TreeFormat = "v1"
	// TreeFormatV2 writes compact binary gitslice.tree.v2 nodes for all
	// non-empty directories (flat leaf <= MaxFlatLeafEntries, chunked internal
	// > MaxFlatLeafEntries).
	TreeFormatV2 TreeFormat = "v2"
)

const (
	treeVersionV1 = "gitslice.tree.v1"
	treeVersionV2 = "gitslice.tree.v2"

	// DefaultMaxFlatLeafEntries is the entry count threshold above which
	// directories automatically split into chunked binary gitslice.tree.v2
	// Prolly-tree nodes in auto and v2 modes.
	DefaultMaxFlatLeafEntries = 1024
	// DefaultMinChunkEntries is the minimum target entries per Prolly-tree chunk
	// (except possibly the trailing chunk of a level).
	DefaultMinChunkEntries = 256
	// DefaultTargetChunkEntries is the mean target entries per Prolly-tree chunk.
	DefaultTargetChunkEntries = 512
	// DefaultMaxChunkEntries is the hard maximum entries per Prolly-tree chunk.
	DefaultMaxChunkEntries = 1024
)

// Options configures a treestore.Store.
type Options struct {
	TreeFormat         TreeFormat
	MaxFlatLeafEntries int
	MinChunkEntries    int
	TargetChunkEntries int
	MaxChunkEntries    int
	Uncached           bool
}

type treeConfig struct {
	treeFormat         TreeFormat
	maxFlatLeafEntries int
	minChunkEntries    int
	targetChunkEntries int
	maxChunkEntries    int
	boundaryDenom      uint64
}

func normalizeOptions(opts Options) treeConfig {
	format := TreeFormat(strings.ToLower(strings.TrimSpace(string(opts.TreeFormat))))
	switch format {
	case "", TreeFormatAuto:
		format = TreeFormatAuto
	case TreeFormatV1, TreeFormatV2:
	default:
		format = TreeFormatAuto
	}

	maxFlat := opts.MaxFlatLeafEntries
	if maxFlat <= 0 {
		maxFlat = DefaultMaxFlatLeafEntries
	}
	if maxFlat < 2 {
		maxFlat = 2
	}

	maxChunk := opts.MaxChunkEntries
	if maxChunk <= 0 {
		if opts.MaxFlatLeafEntries > 0 {
			maxChunk = maxFlat
		} else {
			maxChunk = DefaultMaxChunkEntries
		}
	}
	if maxChunk > maxFlat {
		maxChunk = maxFlat
	}
	if maxChunk < 2 {
		maxChunk = 2
	}

	targetChunk := opts.TargetChunkEntries
	if targetChunk <= 0 {
		if opts.MaxChunkEntries > 0 || opts.MaxFlatLeafEntries > 0 {
			targetChunk = max(maxChunk/2, 2)
		} else {
			targetChunk = DefaultTargetChunkEntries
		}
	}

	minChunk := opts.MinChunkEntries
	if minChunk <= 0 {
		if opts.MaxChunkEntries > 0 || opts.MaxFlatLeafEntries > 0 {
			minChunk = max(maxChunk/4, 1)
		} else {
			minChunk = DefaultMinChunkEntries
		}
	}

	if minChunk < 1 {
		minChunk = 1
	}
	if minChunk > maxChunk {
		minChunk = maxChunk
	}
	if targetChunk < minChunk {
		targetChunk = minChunk
	}
	if targetChunk > maxChunk {
		targetChunk = maxChunk
	}
	denom := targetChunk - minChunk
	if denom <= 0 {
		denom = 1
	}
	return treeConfig{
		treeFormat:         format,
		maxFlatLeafEntries: maxFlat,
		minChunkEntries:    minChunk,
		targetChunkEntries: targetChunk,
		maxChunkEntries:    maxChunk,
		boundaryDenom:      uint64(denom),
	}
}

var defaultTreeConfig = normalizeOptions(Options{})

type ObjectStore interface {
	Put(context.Context, string, io.Reader) error
	Get(context.Context, string, int64, int64) (io.ReadCloser, error)
}

type Store struct {
	objects ObjectStore
	cfg     treeConfig
	// nodes keeps decoded nodes for readers and flushed writers.
	nodes *nodeCache
	// staged holds decoded/written nodes within an in-progress buffered edit
	// batch before flush commits them to objects and nodes.
	staged map[string]Node
}

func (s *Store) config() treeConfig {
	if s == nil || s.cfg.maxFlatLeafEntries <= 0 {
		return defaultTreeConfig
	}
	return s.cfg
}

// Objects returns the underlying object store backing this tree store.
func (s *Store) Objects() ObjectStore {
	if s == nil {
		return nil
	}
	return s.objects
}

type FileEntry struct {
	Path        string
	BlobID      string
	ContentHash string
	Mode        uint32
	Size        int64
}

type TreeEntry struct {
	Path        string
	Name        string
	Kind        string
	Mode        uint32
	TreeID      string
	BlobID      string
	ContentHash string
	Size        int64
}

type FileEdit struct {
	Op      string
	Path    string
	OldPath string
	File    *FileEntry
}

// ChunkPtr references one sorted range chunk inside a v2 internal Prolly-tree node.
type ChunkPtr struct {
	MinName     string
	MaxName     string
	ChunkTreeID string
	EntryCount  uint64
}

type Node struct {
	Version string  `json:"version"`
	Entries []Entry `json:"entries"`

	// Internal gitslice.tree.v2 Prolly-tree metadata (omitted from v1 JSON).
	nodeKind     uint8      `json:"-"`
	height       uint8      `json:"-"`
	totalEntries uint64     `json:"-"`
	chunks       []ChunkPtr `json:"-"`
}

func (n Node) isInternal() bool {
	return n.nodeKind == nodeKindInternal
}

func (n Node) entryCount() int {
	if n.isInternal() {
		return int(n.totalEntries)
	}
	return len(n.Entries)
}

func (n Node) cacheCost() int {
	if n.isInternal() {
		return len(n.chunks) + 1
	}
	return len(n.Entries) + 1
}

func (n Node) walkChildTreeIDs(fn func(childID string)) {
	if n.isInternal() {
		for _, ch := range n.chunks {
			fn(ch.ChunkTreeID)
		}
		return
	}
	for _, entry := range n.Entries {
		if entry.Kind == "directory" {
			fn(entry.TreeID)
		}
	}
}

type Entry struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Mode        uint32 `json:"mode,omitempty"`
	TreeID      string `json:"tree_id,omitempty"`
	BlobID      string `json:"blob_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
	Size        int64  `json:"size,omitempty"`
}

func New(objects ObjectStore) *Store {
	return NewWithOptions(objects, Options{})
}

// NewWithOptions constructs a treestore.Store configured with opts.
func NewWithOptions(objects ObjectStore, opts Options) *Store {
	var cache *nodeCache
	if !opts.Uncached {
		cache = newNodeCache(nodeCacheEntries)
	}
	return &Store{
		objects: objects,
		cfg:     normalizeOptions(opts),
		nodes:   cache,
	}
}

// NewUncached is New without the decoded-node cache, for callers that must
// see every node read (tests that count them).
func NewUncached(objects ObjectStore) *Store {
	return NewWithOptions(objects, Options{Uncached: true})
}

func Key(treeID string) string {
	hash := strings.TrimPrefix(treeID, "sha256:")
	if len(hash) >= 4 {
		return filepath.ToSlash(filepath.Join("trees", "sha256", hash[:2], hash[2:4], hash+".json"))
	}
	return filepath.ToSlash(filepath.Join("trees", "sha256", hash+".json"))
}

func EmptyRootID() string {
	return objectid.EmptyTreeID()
}

func (s *Store) EnsureEmptyRoot(ctx context.Context) error {
	_, err := s.writeV1Node(ctx, nil)
	return err
}
