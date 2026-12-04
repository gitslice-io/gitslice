//go:build linux || darwin

package fusefs

import (
	"path"
	"sort"
	"sync"
	"time"

	gofs "github.com/hanwen/go-fuse/v2/fs"
	"gitslice.io/gitslice/client/lazyfs"
)

const (
	maxPathGenEntries    = 65536
	maxSubtreeGenEntries = 4096
	orphanGracePeriod    = 10 * time.Second
)

// inoFor resolves the stable inode number for p, preferring lazyfs's persistent
// 64-bit Attr.Ino when present.
func (m *mount) inoFor(p string, attr lazyfs.Attr) uint64 {
	if attr.Ino != 0 {
		return attr.Ino
	}
	return inodeFor(p)
}

func (m *mount) nextGen() uint64 {
	for {
		cur := m.genSeq.Load()
		next := cur + 1
		if cur == 0 {
			next = 2 // 1 is the initial baseline generation
		}
		if m.genSeq.CompareAndSwap(cur, next) {
			return next
		}
	}
}

func (m *mount) baseRootGen() uint64 {
	g := m.rootGen.Load()
	if g == 0 {
		return 1
	}
	return g
}

// genFor returns the current generation number for p (always >= 1), combining
// fusefs's in-memory invalidation/mutation generations with lazyfs's persistent
// Attr.Gen so bumps on either layer advance StableAttr.Gen monotonically.
func (m *mount) genFor(p string, attr lazyfs.Attr) uint64 {
	var g uint64 = 1
	if m != nil {
		norm := normalizeInvalPath(p)
		g = m.baseRootGen()

		m.genMu.RLock()
		if v := m.pathGen[norm]; v > g {
			g = v
		}
		if len(m.subtreeGen) > 0 {
			cur := norm
			for {
				if v := m.subtreeGen[cur]; v > g {
					g = v
				}
				if cur == "/" || cur == "" {
					break
				}
				cur = path.Dir(cur)
			}
		}
		m.genMu.RUnlock()
	}
	if attr.Gen > 1 {
		g += attr.Gen - 1
	}
	return g
}

// bumpGen advances the generation for a single path (e.g. on Unlink or Rmdir).
func (m *mount) bumpGen(p string) uint64 {
	if m == nil {
		return 1
	}
	norm := normalizeInvalPath(p)
	if norm == "/" {
		return m.bumpSubtreeGen("/")
	}
	next := m.nextGen()
	m.genMu.Lock()
	if len(m.pathGen) >= maxPathGenEntries {
		m.rootGen.Store(next)
		clear(m.pathGen)
		clear(m.subtreeGen)
		m.genMu.Unlock()
		return next
	}
	if m.pathGen == nil {
		m.pathGen = make(map[string]uint64, 64)
	}
	m.pathGen[norm] = next
	m.genMu.Unlock()
	return next
}

// bumpSubtreeGen advances the generation for p and every path underneath it
// (e.g. on Rename or Invalidate).
func (m *mount) bumpSubtreeGen(p string) uint64 {
	if m == nil {
		return 1
	}
	norm := normalizeInvalPath(p)
	next := m.nextGen()
	m.genMu.Lock()
	if norm == "/" || len(m.subtreeGen) >= maxSubtreeGenEntries {
		m.rootGen.Store(next)
		clear(m.pathGen)
		clear(m.subtreeGen)
		m.genMu.Unlock()
		return next
	}
	if m.subtreeGen == nil {
		m.subtreeGen = make(map[string]uint64, 16)
	}
	m.subtreeGen[norm] = next
	if m.pathGen != nil {
		if _, exists := m.pathGen[norm]; exists {
			m.pathGen[norm] = next
		}
	}
	m.genMu.Unlock()
	return next
}

func (m *mount) snapshotGen() (rootGen, genSeq uint64, pathGen, subtreeGen map[string]uint64) {
	if m == nil {
		return 1, 1, nil, nil
	}
	m.genMu.RLock()
	rootGen = m.baseRootGen()
	genSeq = m.genSeq.Load()
	if genSeq < rootGen {
		genSeq = rootGen
	}
	if len(m.pathGen) > 0 {
		pathGen = make(map[string]uint64, len(m.pathGen))
		for k, v := range m.pathGen {
			pathGen[k] = v
		}
	}
	if len(m.subtreeGen) > 0 {
		subtreeGen = make(map[string]uint64, len(m.subtreeGen))
		for k, v := range m.subtreeGen {
			subtreeGen[k] = v
		}
	}
	m.genMu.RUnlock()
	return rootGen, genSeq, pathGen, subtreeGen
}

func (m *mount) restoreGen(rootGen, genSeq uint64, pathGen, subtreeGen map[string]uint64) {
	if m == nil {
		return
	}
	if rootGen == 0 {
		rootGen = 1
	}
	if genSeq < rootGen {
		genSeq = rootGen
	}
	m.genMu.Lock()
	m.rootGen.Store(rootGen)
	m.genSeq.Store(genSeq)
	if len(pathGen) > 0 {
		m.pathGen = make(map[string]uint64, len(pathGen))
		for k, v := range pathGen {
			m.pathGen[k] = v
		}
	}
	if len(subtreeGen) > 0 {
		m.subtreeGen = make(map[string]uint64, len(subtreeGen))
		for k, v := range subtreeGen {
			m.subtreeGen[k] = v
		}
	}
	m.genMu.Unlock()
}

// inodeTracker accounts for live FUSE node instances from OnAdd until OnForget
// and selects cold entries for eviction when active inodes exceed a budget.
type inodeTracker struct {
	mu    sync.Mutex
	nodes map[*node]struct{}
}

func newInodeTracker() *inodeTracker {
	return &inodeTracker{
		nodes: make(map[*node]struct{}, 64),
	}
}

func (t *inodeTracker) add(n *node) {
	if t == nil || n == nil {
		return
	}
	now := time.Now().UnixNano()
	n.addedAt.Store(now)
	n.lastAccess.Store(now)
	t.mu.Lock()
	if t.nodes == nil {
		t.nodes = make(map[*node]struct{}, 64)
	}
	t.nodes[n] = struct{}{}
	t.mu.Unlock()
}

func (t *inodeTracker) forget(n *node) {
	if t == nil || n == nil {
		return
	}
	t.mu.Lock()
	delete(t.nodes, n)
	t.mu.Unlock()
}

func (t *inodeTracker) snapshotNodes() []*node {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	list := make([]*node, 0, len(t.nodes))
	for n := range t.nodes {
		list = append(list, n)
	}
	t.mu.Unlock()
	return list
}

// sweepOrphans drops any nodes created by a racing Lookup that lost go-fuse's
// registerNew race (and therefore never received a kernel reference or
// OnForget). Checks run outside t.mu to preserve strict lock ordering.
func (t *inodeTracker) sweepOrphans(list []*node) []*node {
	if t == nil || len(list) == 0 {
		return list
	}
	cutoff := time.Now().Add(-orphanGracePeriod).UnixNano()
	var orphans []*node
	live := list[:0]
	for _, n := range list {
		if !n.IsRoot() && n.addedAt.Load() < cutoff && n.Forgotten() {
			orphans = append(orphans, n)
			continue
		}
		live = append(live, n)
	}
	if len(orphans) > 0 {
		t.mu.Lock()
		for _, n := range orphans {
			delete(t.nodes, n)
		}
		t.mu.Unlock()
	}
	return live
}

func (t *inodeTracker) count() int {
	if t == nil {
		return 0
	}
	list := t.sweepOrphans(t.snapshotNodes())
	return len(list)
}

type pruneCandidate struct {
	parent      *gofs.Inode
	name        string
	lastAccess  int64
	hasChildren bool
	depth       int
}

func inodeDepth(in *gofs.Inode) int {
	depth := 0
	cur := in
	for cur != nil && !cur.IsRoot() && depth < 128 {
		_, parent := cur.Parent()
		if parent == nil {
			break
		}
		depth++
		cur = parent
	}
	return depth
}

func (t *inodeTracker) pruneCandidates(maxInodes int) []evictTarget {
	if t == nil || maxInodes <= 0 {
		return nil
	}
	list := t.sweepOrphans(t.snapshotNodes())
	if len(list) <= maxInodes {
		return nil
	}
	excess := len(list) - maxInodes

	candidates := make([]pruneCandidate, 0, len(list))
	for _, n := range list {
		if n.IsRoot() {
			continue
		}
		name, parent := n.Parent()
		if parent == nil || name == "" {
			continue
		}
		if parent.IsRoot() && name == gsName {
			continue
		}
		hasChildren := len(n.Children()) > 0
		candidates = append(candidates, pruneCandidate{
			parent:      parent,
			name:        name,
			lastAccess:  n.lastAccess.Load(),
			hasChildren: hasChildren,
			depth:       inodeDepth(n.EmbeddedInode()),
		})
	}
	if len(candidates) == 0 {
		return nil
	}

	// Evict cold leaf/childless entries first (oldest access first), then cold
	// directories deepest-first so children can be forgotten ahead of parents.
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if a.hasChildren != b.hasChildren {
			return !a.hasChildren
		}
		if a.hasChildren && a.depth != b.depth {
			return a.depth > b.depth
		}
		if a.lastAccess != b.lastAccess {
			return a.lastAccess < b.lastAccess
		}
		if a.depth != b.depth {
			return a.depth > b.depth
		}
		return a.name < b.name
	})

	if len(candidates) > excess {
		candidates = candidates[:excess]
	}
	targets := make([]evictTarget, len(candidates))
	for i, c := range candidates {
		targets[i] = evictTarget{parent: c.parent, name: c.name}
	}
	return targets
}

// ActiveInodes returns the number of live kernel-referenced FUSE inodes
// currently tracked by this mount.
func (m *Mounted) ActiveInodes() int {
	if m == nil || m.m == nil {
		return 0
	}
	return m.m.inodes.count()
}

// PruneInodes enqueues asynchronous NotifyEntry evictions for cold, non-root,
// non-.gs entries when ActiveInodes exceeds maxInodes. It returns the number of
// evictions enqueued.
func (m *Mounted) PruneInodes(maxInodes int) int {
	if m == nil || m.m == nil || m.root == nil || maxInodes <= 0 {
		return 0
	}
	targets := m.m.inodes.pruneCandidates(maxInodes)
	if len(targets) == 0 {
		return 0
	}
	q := m.ensureInvalidator()
	if q == nil {
		return 0
	}
	return q.enqueueEvictions(targets)
}
