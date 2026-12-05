package treestore

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/sync/errgroup"
)

const (
	// MaxSubtreeDepth is the hard upper bound on BFS depth for ReadSubtree.
	MaxSubtreeDepth = 8
	// DefaultSubtreeMaxNodes is the default maximum number of directory nodes
	// returned by a single ReadSubtree call.
	DefaultSubtreeMaxNodes = 256
	// MaxSubtreeNodes is the hard upper bound on directory nodes returned by
	// a single ReadSubtree call.
	MaxSubtreeNodes = 1024
	// DefaultSubtreeMaxEntries is the default maximum total directory entries
	// across all nodes returned by a single ReadSubtree call.
	DefaultSubtreeMaxEntries = 10000
	// MaxSubtreeEntries is the hard upper bound on total entries returned by
	// a single ReadSubtree call.
	MaxSubtreeEntries = 50000
)

// ErrNotDirectory is returned by ReadSubtree when dirPath resolves to a
// non-directory entry (such as a file).
var ErrNotDirectory = errors.New("not a directory")

// SubtreeOptions bounds and filters a ReadSubtree traversal.
type SubtreeOptions struct {
	// MaxDepth controls BFS depth below dirPath (0 = dirPath only, 1 = dirPath
	// and its immediate child directories, etc.). Clamped to [0, MaxSubtreeDepth].
	MaxDepth int
	// MaxNodes caps the number of directory snapshots returned. Defaults to
	// DefaultSubtreeMaxNodes when <= 0 and is clamped to MaxSubtreeNodes.
	MaxNodes int
	// MaxEntries caps the total entries across all returned nodes. Defaults to
	// DefaultSubtreeMaxEntries when <= 0 and is clamped to MaxSubtreeEntries.
	MaxEntries int
	// ExcludeTreeIDs skips any directory whose tree ID is already present in
	// the set, avoiding decoding or descending into already-cached subtrees.
	ExcludeTreeIDs map[string]struct{}
	// PathFilter optionally restricts which repository paths are visible. When
	// set, entries where PathFilter(repoPath) returns false are omitted and
	// never descended into.
	PathFilter func(repoPath string) bool
}

// SubtreeNode is a single directory snapshot returned by ReadSubtree.
type SubtreeNode struct {
	Path      string
	TreeID    string
	Entries   []TreeEntry
	Truncated bool
}

// SubtreeResult holds the ordered BFS directory snapshots produced by ReadSubtree.
type SubtreeResult struct {
	Nodes     []SubtreeNode
	Truncated bool
}

type subtreeDir struct {
	path   string
	treeID string
}

// ReadSubtree resolves dirPath from rootTreeID and performs a deterministic,
// depth-bounded BFS up to opts.MaxDepth using the store's node cache and
// concurrent per-level loads. Chunked v2 Prolly-tree directories are streamed
// lazily chunk-by-chunk and stop immediately once MaxEntries is reached.
func (s *Store) ReadSubtree(ctx context.Context, rootTreeID, dirPath string, opts SubtreeOptions) (*SubtreeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	parts, err := splitPath(dirPath)
	if err != nil {
		return nil, err
	}

	maxDepth := opts.MaxDepth
	if maxDepth < 0 {
		maxDepth = 0
	}
	if maxDepth > MaxSubtreeDepth {
		maxDepth = MaxSubtreeDepth
	}
	maxNodes := opts.MaxNodes
	if maxNodes <= 0 {
		maxNodes = DefaultSubtreeMaxNodes
	}
	if maxNodes > MaxSubtreeNodes {
		maxNodes = MaxSubtreeNodes
	}
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultSubtreeMaxEntries
	}
	if maxEntries > MaxSubtreeEntries {
		maxEntries = MaxSubtreeEntries
	}

	startPath := "/"
	startTreeID := rootTreeID
	if startTreeID == "" {
		startTreeID = EmptyRootID()
	}
	if len(parts) > 0 {
		entry, err := s.entryAt(ctx, startTreeID, parts)
		if err != nil {
			return nil, err
		}
		if entry.Kind != "directory" {
			return nil, ErrNotDirectory
		}
		startPath = "/" + strings.Join(parts, "/")
		startTreeID = entry.TreeID
		if startTreeID == "" {
			startTreeID = EmptyRootID()
		}
	}

	if opts.PathFilter != nil && startPath != "/" && !opts.PathFilter(startPath) {
		return &SubtreeResult{}, nil
	}
	if isExcludedTreeID(opts.ExcludeTreeIDs, startTreeID) {
		return &SubtreeResult{}, nil
	}

	result := &SubtreeResult{}
	level := []subtreeDir{{path: startPath, treeID: startTreeID}}
	totalEntries := 0

	for depth := 0; depth <= maxDepth && len(level) > 0; depth++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remNodes := maxNodes - len(result.Nodes)
		if remNodes <= 0 {
			result.Truncated = true
			break
		}
		batch := level
		if len(batch) > remNodes {
			batch = level[:remNodes]
			result.Truncated = true
		}

		loaded := make([]Node, len(batch))
		if len(batch) == 1 {
			node, err := s.readSharedNode(ctx, batch[0].treeID)
			if err != nil {
				return nil, err
			}
			loaded[0] = node
		} else {
			ids := make([]string, len(batch))
			for i, d := range batch {
				ids[i] = d.treeID
			}
			s.prefetchTreeIDs(ctx, ids)

			group, groupCtx := errgroup.WithContext(ctx)
			group.SetLimit(treeListConcurrency)
			for i, d := range batch {
				i, d := i, d
				group.Go(func() error {
					node, err := s.readSharedNode(groupCtx, d.treeID)
					if err != nil {
						return err
					}
					loaded[i] = node
					return nil
				})
			}
			if err := group.Wait(); err != nil {
				return nil, err
			}
		}

		var nextLevel []subtreeDir
		budgetExhausted := false

		for i, d := range batch {
			node := loaded[i]
			prealloc := min(node.entryCount(), maxEntries-totalEntries)
			if prealloc < 0 {
				prealloc = 0
			}
			entries := make([]TreeEntry, 0, prealloc)
			var visibleRaw []Entry
			var childDirs []subtreeDir
			filtered := false
			nodeTruncated := false

			if node.isInternal() && node.totalEntries <= uint64(maxEntries-totalEntries) {
				// Prefetch chunk locations in 1 batch when the whole directory fits in budget.
				s.prefetchChunkPtrs(ctx, node.chunks)
			}

			_, walkErr := s.walkNodeEntries(ctx, node, func(entry Entry) (bool, error) {
				childPath := joinTreeChildPath(d.path, entry.Name)
				if opts.PathFilter != nil && !opts.PathFilter(childPath) {
					filtered = true
					return true, nil
				}
				if totalEntries >= maxEntries {
					nodeTruncated = true
					result.Truncated = true
					budgetExhausted = true
					return false, nil
				}
				entries = append(entries, treeEntryFromNodeEntry(childPath, entry))
				if opts.PathFilter != nil {
					visibleRaw = append(visibleRaw, entry)
				}
				totalEntries++

				if entry.Kind == "directory" && depth < maxDepth {
					childTreeID := entry.TreeID
					if childTreeID == "" {
						childTreeID = EmptyRootID()
					}
					if !isExcludedTreeID(opts.ExcludeTreeIDs, childTreeID) {
						childDirs = append(childDirs, subtreeDir{path: childPath, treeID: childTreeID})
					}
				}
				return true, nil
			})
			if walkErr != nil {
				return nil, walkErr
			}

			nodeTreeID := d.treeID
			if nodeTruncated {
				// Never advertise a complete content-addressed tree ID for a
				// partially populated directory snapshot.
				nodeTreeID = ""
			} else if filtered {
				// Recompute a projection-local tree ID from visible entries so
				// hidden siblings never influence the hash.
				nodeTreeID, _ = encodeTreeNodeAndID(visibleRaw)
				if isExcludedTreeID(opts.ExcludeTreeIDs, nodeTreeID) {
					continue
				}
			}

			result.Nodes = append(result.Nodes, SubtreeNode{
				Path:      d.path,
				TreeID:    nodeTreeID,
				Entries:   entries,
				Truncated: nodeTruncated,
			})
			if !nodeTruncated {
				nextLevel = append(nextLevel, childDirs...)
			}

			if totalEntries >= maxEntries {
				if i+1 < len(batch) || len(nextLevel) > 0 {
					result.Truncated = true
					budgetExhausted = true
				}
				if budgetExhausted {
					break
				}
			}
		}

		if budgetExhausted {
			break
		}
		level = nextLevel
	}

	return result, nil
}

func joinTreeChildPath(dirPath, name string) string {
	if dirPath == "/" {
		return "/" + name
	}
	return dirPath + "/" + name
}

func isExcludedTreeID(excluded map[string]struct{}, treeID string) bool {
	if len(excluded) == 0 || treeID == "" {
		return false
	}
	_, ok := excluded[treeID]
	return ok
}
