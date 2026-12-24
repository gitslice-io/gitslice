package mcpserver

import (
	"context"
	"path"
	"sort"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

	"gitslice.io/gitslice/contracts/model"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	mcpReadTreesServerMaxDepth = 8
	mcpReadTreesMaxRPCs        = 64
	mcpBoundedReadConcurrency  = 8
)

func (b *Backend) resolveCommit(ctx context.Context, sliceRef *corev1.SliceRef, commit string) (string, error) {
	commit = strings.TrimSpace(commit)
	if commit != "" {
		return commit, nil
	}
	return b.head(ctx, sliceRef)
}

func resolveSliceRoots(s Slice, rawPath string) ([]string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if strings.ContainsRune(trimmed, 0) {
		return nil, newUserError("invalid_path", "path must not contain NUL bytes", "")
	}
	if trimmed == "" {
		if len(s.Included) == 0 {
			return []string{"/"}, nil
		}
		seen := make(map[string]struct{}, len(s.Included))
		roots := make([]string, 0, len(s.Included))
		for _, p := range s.Included {
			clean := cleanRepoPath(p)
			if _, ok := seen[clean]; ok {
				continue
			}
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
		sort.Strings(roots)
		return roots, nil
	}

	resolved, err := s.RepoPath(trimmed)
	if err != nil {
		return nil, err
	}
	resolved = cleanRepoPath(resolved)

	// Reject relative path-traversal attempts (e.g. "../../etc/passwd") that escape
	// the slice's included folder, and reject absolute paths outside the slice.
	if !strings.HasPrefix(trimmed, "/") {
		if len(s.Included) == 1 && !repoPathContains(cleanRepoPath(s.Included[0]), resolved) {
			return nil, newUserError("path_outside_slice", "path escapes slice folder: "+trimmed, "Use a path inside "+model.FormatDepotPath(cleanRepoPath(s.Included[0]))+".")
		}
	} else if len(s.Included) > 0 && !repoPathVisibleInSlice(s.Included, resolved) {
		return nil, newUserError("path_outside_slice", "path "+model.FormatDepotPath(resolved)+" is outside slice included paths", "Use a path inside "+strings.Join(model.FormatDepotPaths(s.Included), " or ")+".")
	}
	return []string{resolved}, nil
}

func cleanRepoPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func repoPathContains(prefix, target string) bool {
	prefix = cleanRepoPath(prefix)
	target = cleanRepoPath(target)
	if prefix == "/" {
		return true
	}
	return target == prefix || strings.HasPrefix(target, prefix+"/")
}

func repoPathVisibleInSlice(included []string, target string) bool {
	for _, prefix := range included {
		if repoPathContains(prefix, target) || repoPathContains(target, prefix) {
			return true
		}
	}
	return false
}

func relativeToRoot(root, target string) string {
	root = cleanRepoPath(root)
	target = cleanRepoPath(target)
	if target == root {
		return ""
	}
	if root == "/" {
		return strings.TrimPrefix(target, "/")
	}
	return strings.TrimPrefix(strings.TrimPrefix(target, root), "/")
}

func relativeDepth(root, target string) int {
	rel := relativeToRoot(root, target)
	if rel == "" {
		return 0
	}
	return strings.Count(rel, "/") + 1
}

type treeWalkOptions struct {
	maxDepth        int // < 0 means unlimited (up to safety cap); 0 means root directory only
	maxDirs         int // max directory snapshots to visit
	skipDir         func(relPath string) bool
	allowSingleFile bool
}

type treeWalkResult struct {
	commitID    string
	snapshots   []*corev1.TreeSnapshot
	truncated   bool
	deeperDirs  int
	singleFile  bool
	dirsSkipped int
}

// walkTrees traverses root at exact commit using RepositoryService.ReadTrees
// in a depth- and node-bounded BFS, falling back to ListDirectory if an older
// server returns Unimplemented for ReadTrees.
func (b *Backend) walkTrees(ctx context.Context, s Slice, commit, root string, opts treeWalkOptions) (*treeWalkResult, error) {
	root = cleanRepoPath(root)
	maxDirs := opts.maxDirs
	if maxDirs <= 0 {
		maxDirs = 512
	}
	type queueItem struct {
		path  string
		depth int
	}

	visited := make(map[string]*corev1.TreeSnapshot)
	enqueued := map[string]bool{root: true}
	queue := []queueItem{{path: root, depth: 0}}
	res := &treeWalkResult{commitID: commit}
	rpcs := 0
	useListFallback := false

	for len(queue) > 0 {
		if len(visited) >= maxDirs || rpcs >= mcpReadTreesMaxRPCs {
			res.truncated = true
			break
		}
		cur := queue[0]
		queue = queue[1:]
		if _, done := visited[cur.path]; done {
			continue
		}

		reqDepth := mcpReadTreesServerMaxDepth
		if opts.maxDepth >= 0 {
			rem := opts.maxDepth - cur.depth
			if rem < 0 {
				continue
			}
			if rem < reqDepth {
				reqDepth = rem
			}
		}
		remNodes := maxDirs - len(visited)
		if remNodes <= 0 {
			res.truncated = true
			break
		}
		if remNodes > 256 {
			remNodes = 256
		}

		rpcs++
		var snaps []*corev1.TreeSnapshot
		var callTruncated bool

		if !useListFallback {
			resp, err := b.repo().ReadTrees(b.ctx(ctx), &corev1.ReadTreesRequest{
				Slice:    s.Ref,
				CommitId: commit,
				Path:     cur.path,
				MaxDepth: int32(reqDepth),
				MaxNodes: int32(remNodes),
			})
			if err != nil {
				st := grpcstatus.Code(err)
				if st == codes.Unimplemented {
					useListFallback = true
				} else if opts.allowSingleFile && cur.path == root && (st == codes.FailedPrecondition || st == codes.InvalidArgument || strings.Contains(strings.ToLower(err.Error()), "not a directory")) {
					res.singleFile = true
					return res, nil
				} else {
					return nil, err
				}
			} else {
				if resp.GetCommitId() != "" && res.commitID == "" {
					res.commitID = resp.GetCommitId()
				}
				snaps = resp.GetTrees()
				callTruncated = resp.GetTruncated()
			}
		}

		if useListFallback {
			entries, trunc, err := b.list(ctx, s, commit, cur.path, false, mcpListMaxEntries)
			if err != nil {
				if opts.allowSingleFile && cur.path == root && (grpcstatus.Code(err) == codes.FailedPrecondition || strings.Contains(strings.ToLower(err.Error()), "not a directory")) {
					res.singleFile = true
					return res, nil
				}
				return nil, err
			}
			snaps = []*corev1.TreeSnapshot{{
				Path:      cur.path,
				Entries:   entries,
				Truncated: trunc,
			}}
			callTruncated = trunc
		}

		batchPaths := make(map[string]bool, len(snaps))
		for _, snap := range snaps {
			if snap == nil {
				continue
			}
			sp := cleanRepoPath(snap.GetPath())
			batchPaths[sp] = true
			if sp != root && opts.skipDir != nil && opts.skipDir(relativeToRoot(root, sp)) {
				res.dirsSkipped++
				continue
			}
			if opts.maxDepth >= 0 && relativeDepth(root, sp) > opts.maxDepth {
				res.deeperDirs++
				continue
			}
			if _, exists := visited[sp]; exists {
				continue
			}
			if len(visited) >= maxDirs {
				res.truncated = true
				continue
			}
			visited[sp] = snap
		}

		// Enqueue any child directories that were not expanded in this batch
		// (e.g. deeper than server max_depth or deferred by max_nodes) while
		// honoring maxDepth and skipDir.
		for _, snap := range snaps {
			if snap == nil {
				continue
			}
			sp := cleanRepoPath(snap.GetPath())
			if _, kept := visited[sp]; !kept {
				continue
			}
			if snap.GetTruncated() {
				res.truncated = true
			}
			snapDepth := relativeDepth(root, sp)
			for _, entry := range snap.GetEntries() {
				if entry.GetKind() != corev1.EntryKind_ENTRY_KIND_DIRECTORY {
					continue
				}
				childPath := cleanRepoPath(entry.GetPath())
				childDepth := snapDepth + 1
				if opts.maxDepth >= 0 && childDepth > opts.maxDepth {
					res.deeperDirs++
					continue
				}
				if opts.skipDir != nil && opts.skipDir(relativeToRoot(root, childPath)) {
					res.dirsSkipped++
					continue
				}
				if _, seen := visited[childPath]; seen || batchPaths[childPath] || enqueued[childPath] {
					continue
				}
				enqueued[childPath] = true
				queue = append(queue, queueItem{path: childPath, depth: childDepth})
			}
		}

		if callTruncated && len(queue) == 0 && len(visited) >= maxDirs {
			res.truncated = true
		}
	}

	if len(queue) > 0 {
		res.truncated = true
	}

	paths := make([]string, 0, len(visited))
	for p := range visited {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	res.snapshots = make([]*corev1.TreeSnapshot, 0, len(paths))
	for _, p := range paths {
		res.snapshots = append(res.snapshots, visited[p])
	}
	return res, nil
}

// fetchFilesBounded reads a batch of files at the exact commit using either
// PrefetchToCache/object cache (which uses bounded concurrency in hosted /mcp
// and batched ReadFiles in gs mcp) or bounded-concurrency FetchSingle fallback.
func (b *Backend) fetchFilesBounded(ctx context.Context, s Slice, commit string, entries []*corev1.TreeEntry) (map[string][]byte, error) {
	if len(entries) == 0 {
		return map[string][]byte{}, nil
	}
	if b.deps.PrefetchToCache != nil {
		return b.Contents(ctx, s, commit, entries)
	}
	if b.deps.FetchSingle == nil {
		return nil, newUserError("file_reader_unavailable", "file reading is not configured for this MCP backend", "")
	}
	out := make(map[string][]byte, len(entries))
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(mcpBoundedReadConcurrency)
	for _, entry := range entries {
		e := entry
		g.Go(func() error {
			data, ok, err := b.deps.FetchSingle(b.ctx(gctx), s.Ref, commit, e.GetPath())
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			mu.Lock()
			out[e.GetPath()] = data
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}
