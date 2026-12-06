package commitgraph

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrInvalidCommit indicates an empty or malformed commit hash.
	ErrInvalidCommit = errors.New("commitgraph: invalid commit hash")
	// ErrUnknownParent indicates a commit references a parent not present in the graph.
	ErrUnknownParent = errors.New("commitgraph: unknown parent commit")
	// ErrCycle indicates a commit graph cycle (such as a self-parent or mutual cycle).
	ErrCycle = errors.New("commitgraph: cycle detected")
	// ErrConflictingParents indicates an attempt to re-add a known commit with
	// a different parent list than originally recorded.
	ErrConflictingParents = errors.New("commitgraph: commit already exists with different parents")
	// ErrCorruptSnapshot indicates an invalid or corrupted serialized snapshot.
	ErrCorruptSnapshot = errors.New("commitgraph: corrupt snapshot")
)

// Segment represents a contiguous, single-parent run of commits [Low, High]
// (inclusive). For every commit ID x in (Low, High], its sole parent is x-1.
// Parents lists the parent IDs of Low in original parent order (first parent at
// index 0); every parent ID is strictly less than Low.
type Segment struct {
	Low     uint64   `json:"low"`
	High    uint64   `json:"high"`
	Parents []uint64 `json:"parents,omitempty"`
}

// CommitNode describes a commit and its parent hashes for batch insertion.
type CommitNode struct {
	Hash    string
	Parents []string
}

// IdDag is a Mononoke-inspired segmented changelog mapping commit hashes to
// compact monotonic uint64 IDs grouped into contiguous linear segments.
//
// All methods are safe for concurrent use: reads acquire a shared RLock while
// incremental updates acquire an exclusive Lock.
type IdDag struct {
	mu       sync.RWMutex
	hashToID map[string]uint64
	idToHash []string
	segments []Segment
}

// New creates an empty IdDag.
func New() *IdDag {
	return &IdDag{
		hashToID: make(map[string]uint64),
	}
}

// Len returns the total number of commits stored in the graph.
func (g *IdDag) Len() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.idToHash)
}

// SegmentCount returns the number of contiguous segments in the graph.
func (g *IdDag) SegmentCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.segments)
}

// Segments returns a defensive copy of all segments in ascending ID order.
func (g *IdDag) Segments() []Segment {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]Segment, len(g.segments))
	for i, seg := range g.segments {
		out[i] = Segment{
			Low:     seg.Low,
			High:    seg.High,
			Parents: append([]uint64(nil), seg.Parents...),
		}
	}
	return out
}

// HasCommit reports whether hash is present in the graph.
func (g *IdDag) HasCommit(hash string) bool {
	hash = strings.TrimSpace(hash)
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.hashToID[hash]
	return ok
}

// ID returns the compact numeric ID for hash.
func (g *IdDag) ID(hash string) (uint64, bool) {
	hash = strings.TrimSpace(hash)
	g.mu.RLock()
	defer g.mu.RUnlock()
	id, ok := g.hashToID[hash]
	return id, ok
}

// Hash returns the commit hash assigned to id.
func (g *IdDag) Hash(id uint64) (string, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if id >= uint64(len(g.idToHash)) {
		return "", false
	}
	return g.idToHash[id], true
}

// Parents returns the parent hashes of hash in original parent order.
// The second return value is false if hash is not present in the graph.
func (g *IdDag) Parents(hash string) ([]string, bool) {
	hash = strings.TrimSpace(hash)
	g.mu.RLock()
	defer g.mu.RUnlock()
	id, ok := g.hashToID[hash]
	if !ok {
		return nil, false
	}
	return g.parentsByIDLocked(id)
}

func (g *IdDag) parentsByIDLocked(id uint64) ([]string, bool) {
	segIdx := g.segmentIndexLocked(id)
	if segIdx < 0 {
		return nil, false
	}
	seg := &g.segments[segIdx]
	if id > seg.Low {
		return []string{g.idToHash[id-1]}, true
	}
	if len(seg.Parents) == 0 {
		return nil, true
	}
	out := make([]string, len(seg.Parents))
	for i, pid := range seg.Parents {
		out[i] = g.idToHash[pid]
	}
	return out, true
}

// AddCommit inserts a single commit in topological order (all parents must
// already exist in the graph). Duplicate inserts of an already-known commit
// hash are idempotent and return nil.
//
// Contiguous single-parent commits whose parent is the current highest ID in
// the trailing segment are merged automatically into that segment.
func (g *IdDag) AddCommit(hash string, parents []string) error {
	hash = strings.TrimSpace(hash)
	if hash == "" {
		return ErrInvalidCommit
	}
	cleanedParents, err := sanitizeParents(hash, parents)
	if err != nil {
		return err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	return g.addCommitLocked(hash, cleanedParents)
}

func sanitizeParents(hash string, parents []string) ([]string, error) {
	if len(parents) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(parents))
	for _, p := range parents {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if p == hash {
			return nil, fmt.Errorf("%w: commit %s lists itself as parent", ErrCycle, hash)
		}
		dup := false
		for _, prev := range out {
			if prev == p {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, p)
		}
	}
	return out, nil
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (g *IdDag) addCommitLocked(hash string, parents []string) error {
	if existingID, exists := g.hashToID[hash]; exists {
		existingParents, _ := g.parentsByIDLocked(existingID)
		if !equalStringSlices(existingParents, parents) {
			return fmt.Errorf("%w: %s (have %v, got %v)", ErrConflictingParents, hash, existingParents, parents)
		}
		return nil
	}
	var parentIDs []uint64
	if len(parents) > 0 {
		parentIDs = make([]uint64, len(parents))
		for i, p := range parents {
			pid, ok := g.hashToID[p]
			if !ok {
				return fmt.Errorf("%w: %s (parent of %s)", ErrUnknownParent, p, hash)
			}
			parentIDs[i] = pid
		}
	}

	id := uint64(len(g.idToHash))
	g.idToHash = append(g.idToHash, hash)
	g.hashToID[hash] = id

	// Coalesce contiguous single-parent chains into the trailing segment.
	if len(parentIDs) == 1 && len(g.segments) > 0 {
		last := &g.segments[len(g.segments)-1]
		if parentIDs[0] == last.High {
			last.High = id
			return nil
		}
	}
	g.segments = append(g.segments, Segment{
		Low:     id,
		High:    id,
		Parents: parentIDs,
	})
	return nil
}

// AddBatch topologically sorts and inserts a batch of commits atomically using
// master-first ordering (first-parent spines receive contiguous IDs before side
// branches). Any commits already present in the graph are skipped. If the batch
// contains a cycle or references an unknown external parent, the graph is left
// unmodified and an error is returned.
func (g *IdDag) AddBatch(nodes []CommitNode) error {
	if len(nodes) == 0 {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	pending := make(map[string][]string, len(nodes))
	orderHints := make([]string, 0, len(nodes))
	hasChild := make(map[string]bool, len(nodes))

	for _, n := range nodes {
		h := strings.TrimSpace(n.Hash)
		if h == "" {
			return ErrInvalidCommit
		}
		parents, err := sanitizeParents(h, n.Parents)
		if err != nil {
			return err
		}
		if existingID, exists := g.hashToID[h]; exists {
			existingParents, _ := g.parentsByIDLocked(existingID)
			if !equalStringSlices(existingParents, parents) {
				return fmt.Errorf("%w: %s (have %v, got %v)", ErrConflictingParents, h, existingParents, parents)
			}
			continue
		}
		if prevParents, dup := pending[h]; dup {
			if !equalStringSlices(prevParents, parents) {
				return fmt.Errorf("%w: %s (batch conflict %v vs %v)", ErrConflictingParents, h, prevParents, parents)
			}
			continue
		}
		pending[h] = parents
		orderHints = append(orderHints, h)
	}
	if len(pending) == 0 {
		return nil
	}

	// Validate all parent references exist either in the existing graph or the batch.
	for h, parents := range pending {
		for _, p := range parents {
			if _, ok := g.hashToID[p]; ok {
				continue
			}
			if _, ok := pending[p]; ok {
				hasChild[p] = true
				continue
			}
			return fmt.Errorf("%w: %s (parent of %s)", ErrUnknownParent, p, h)
		}
	}

	// Start DFS from tips (nodes without in-batch children) so first-parent
	// spines are emitted contiguously in master-first order.
	roots := make([]string, 0, len(orderHints))
	for _, h := range orderHints {
		if !hasChild[h] {
			roots = append(roots, h)
		}
	}
	// If every node has an in-batch child there must be a cycle; include all
	// orderHints so the DFS detects and reports ErrCycle.
	if len(roots) == 0 {
		roots = orderHints
	} else if len(roots) < len(orderHints) {
		// Also include remaining nodes in case of a disconnected cycle component.
		roots = append(roots, orderHints...)
	}

	const (
		stateUnvisited = 0
		stateVisiting  = 1
		stateVisited   = 2
	)
	state := make(map[string]uint8, len(pending))
	ordered := make([]string, 0, len(pending))

	type frame struct {
		hash string
		idx  int
	}
	var stack []frame

	for _, start := range roots {
		if state[start] != stateUnvisited {
			continue
		}
		state[start] = stateVisiting
		stack = append(stack, frame{hash: start, idx: 0})
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			parents := pending[top.hash]
			if top.idx < len(parents) {
				p := parents[top.idx]
				top.idx++
				if _, exists := g.hashToID[p]; exists {
					continue
				}
				switch state[p] {
				case stateVisiting:
					return fmt.Errorf("%w: involves %s -> %s", ErrCycle, top.hash, p)
				case stateUnvisited:
					state[p] = stateVisiting
					stack = append(stack, frame{hash: p, idx: 0})
				}
				continue
			}
			state[top.hash] = stateVisited
			ordered = append(ordered, top.hash)
			stack = stack[:len(stack)-1]
		}
	}

	for _, h := range ordered {
		if err := g.addCommitLocked(h, pending[h]); err != nil {
			return err
		}
	}
	return nil
}

// IsAncestor reports whether ancestor is an ancestor of (or equal to)
// descendant. The second return value is true if both commits are known in the
// graph; callers should fall back to storage when known is false.
func (g *IdDag) IsAncestor(ancestor, descendant string) (isAnc bool, known bool) {
	ancestor = strings.TrimSpace(ancestor)
	descendant = strings.TrimSpace(descendant)
	g.mu.RLock()
	defer g.mu.RUnlock()

	ancID, okA := g.hashToID[ancestor]
	descID, okD := g.hashToID[descendant]
	if !okA || !okD {
		return false, false
	}
	return g.isAncestorLocked(ancID, descID), true
}

func (g *IdDag) isAncestorLocked(ancID, descID uint64) bool {
	if ancID == descID {
		return true
	}
	// Topological invariant: every ancestor has strictly smaller ID.
	if ancID > descID {
		return false
	}
	ancSeg := g.segmentIndexLocked(ancID)
	descSeg := g.segmentIndexLocked(descID)
	if ancSeg < 0 || descSeg < 0 {
		return false
	}
	if ancSeg == descSeg {
		return true
	}

	visited := make(map[int]struct{})
	stack := []int{descSeg}
	visited[descSeg] = struct{}{}

	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, p := range g.segments[cur].Parents {
			if p < ancID {
				continue
			}
			if p == ancID {
				return true
			}
			pSeg := g.segmentIndexLocked(p)
			if pSeg == ancSeg {
				// p >= ancID and both lie in ancSeg, which is linear.
				return true
			}
			if pSeg > ancSeg {
				if _, seen := visited[pSeg]; !seen {
					visited[pSeg] = struct{}{}
					stack = append(stack, pSeg)
				}
			}
		}
	}
	return false
}

// MergeBase returns a lowest common ancestor (merge base) of commits a and b.
// It returns ("", false) if either commit is unknown in the graph or if a and b
// share no common ancestor (disconnected roots).
//
// In criss-cross merges with multiple maximal LCAs, MergeBase deterministically
// returns the highest-ID maximal LCA. Use MergeBases to retrieve all maximal
// LCAs and distinguish unknown commits from disconnected roots.
func (g *IdDag) MergeBase(a, b string) (string, bool) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	g.mu.RLock()
	defer g.mu.RUnlock()

	idA, okA := g.hashToID[a]
	idB, okB := g.hashToID[b]
	if !okA || !okB {
		return "", false
	}
	if idA == idB {
		return g.idToHash[idA], true
	}
	segA := g.segmentIndexLocked(idA)
	segB := g.segmentIndexLocked(idB)
	if segA == segB {
		if idA < idB {
			return g.idToHash[idA], true
		}
		return g.idToHash[idB], true
	}

	reachA := g.ancestorSegmentsLocked(idA)
	reachB := g.ancestorSegmentsLocked(idB)
	small, large := reachA, reachB
	if len(reachB) < len(reachA) {
		small, large = reachB, reachA
	}

	var bestID uint64
	found := false
	for segIdx, maxSmall := range small {
		maxLarge, ok := large[segIdx]
		if !ok {
			continue
		}
		cand := maxSmall
		if maxLarge < cand {
			cand = maxLarge
		}
		if !found || cand > bestID {
			bestID = cand
			found = true
		}
	}
	if !found {
		return "", false
	}
	return g.idToHash[bestID], true
}

// MergeBases returns all maximal lowest common ancestors of a and b, ordered by
// descending commit ID. The second return value is false if either a or b is
// not present in the graph; an empty slice with known=true indicates that both
// commits are known but belong to disconnected roots.
func (g *IdDag) MergeBases(a, b string) (bases []string, known bool) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	g.mu.RLock()
	defer g.mu.RUnlock()

	idA, okA := g.hashToID[a]
	idB, okB := g.hashToID[b]
	if !okA || !okB {
		return nil, false
	}
	if idA == idB {
		return []string{g.idToHash[idA]}, true
	}
	segA := g.segmentIndexLocked(idA)
	segB := g.segmentIndexLocked(idB)
	if segA == segB {
		if idA < idB {
			return []string{g.idToHash[idA]}, true
		}
		return []string{g.idToHash[idB]}, true
	}

	reachA := g.ancestorSegmentsLocked(idA)
	reachB := g.ancestorSegmentsLocked(idB)
	small, large := reachA, reachB
	if len(reachB) < len(reachA) {
		small, large = reachB, reachA
	}

	common := make(map[int]uint64)
	for segIdx, maxSmall := range small {
		if maxLarge, ok := large[segIdx]; ok {
			cand := maxSmall
			if maxLarge < cand {
				cand = maxLarge
			}
			common[segIdx] = cand
		}
	}
	if len(common) == 0 {
		return []string{}, true
	}

	// Any commit reachable via Parents of a common segment is strictly an
	// ancestor of that common segment's Low (and therefore of common[s]).
	dominated := make(map[int]uint64)
	pushed := make(map[int]struct{})
	var stack []int
	for segIdx := range common {
		for _, p := range g.segments[segIdx].Parents {
			pSeg := g.segmentIndexLocked(p)
			if pSeg < 0 {
				continue
			}
			if cur, exists := dominated[pSeg]; !exists || p > cur {
				dominated[pSeg] = p
			}
			if _, seen := pushed[pSeg]; !seen {
				pushed[pSeg] = struct{}{}
				stack = append(stack, pSeg)
			}
		}
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, p := range g.segments[cur].Parents {
			pSeg := g.segmentIndexLocked(p)
			if pSeg < 0 {
				continue
			}
			if prev, exists := dominated[pSeg]; !exists || p > prev {
				dominated[pSeg] = p
			}
			if _, seen := pushed[pSeg]; !seen {
				pushed[pSeg] = struct{}{}
				stack = append(stack, pSeg)
			}
		}
	}

	var maxIDs []uint64
	for segIdx, cand := range common {
		if dom, ok := dominated[segIdx]; ok && cand <= dom {
			continue
		}
		maxIDs = append(maxIDs, cand)
	}
	sort.Slice(maxIDs, func(i, j int) bool { return maxIDs[i] > maxIDs[j] })
	out := make([]string, len(maxIDs))
	for i, id := range maxIDs {
		out[i] = g.idToHash[id]
	}
	return out, true
}

// Ancestors returns commits reachable from head (starting with head itself) in
// reverse-topological order (children before parents). If limit > 0, at most
// limit commits are returned; if limit <= 0, all ancestors are returned.
// The second return value is false if head is not present in the graph.
func (g *IdDag) Ancestors(head string, limit int) ([]string, bool) {
	head = strings.TrimSpace(head)
	g.mu.RLock()
	defer g.mu.RUnlock()

	headID, ok := g.hashToID[head]
	if !ok {
		return nil, false
	}
	return g.ancestorsLocked(headID, limit), true
}

func (g *IdDag) ancestorsLocked(headID uint64, limit int) []string {
	if limit == 1 {
		return []string{g.idToHash[headID]}
	}
	reach := g.ancestorSegmentsLocked(headID)
	segIdxs := make([]int, 0, len(reach))
	for segIdx := range reach {
		segIdxs = append(segIdxs, segIdx)
	}
	sort.Slice(segIdxs, func(i, j int) bool { return segIdxs[i] > segIdxs[j] })

	var out []string
	if limit > 0 {
		out = make([]string, 0, limit)
	}
	for _, segIdx := range segIdxs {
		hi := reach[segIdx]
		lo := g.segments[segIdx].Low
		for id := hi; ; id-- {
			out = append(out, g.idToHash[id])
			if limit > 0 && len(out) >= limit {
				return out
			}
			if id == lo {
				break
			}
		}
	}
	return out
}

// FirstParentAncestors walks the first-parent chain starting from head
// (inclusive), returning up to limit commits (all if limit <= 0). This matches
// SQL first_parent_id history traversal without map allocations.
func (g *IdDag) FirstParentAncestors(head string, limit int) ([]string, bool) {
	head = strings.TrimSpace(head)
	g.mu.RLock()
	defer g.mu.RUnlock()

	id, ok := g.hashToID[head]
	if !ok {
		return nil, false
	}
	var out []string
	if limit > 0 {
		out = make([]string, 0, limit)
	}
	for {
		segIdx := g.segmentIndexLocked(id)
		if segIdx < 0 {
			break
		}
		seg := &g.segments[segIdx]
		for cur := id; ; cur-- {
			out = append(out, g.idToHash[cur])
			if limit > 0 && len(out) >= limit {
				return out, true
			}
			if cur == seg.Low {
				break
			}
		}
		if len(seg.Parents) == 0 {
			break
		}
		id = seg.Parents[0]
	}
	return out, true
}

// FirstParentAfter checks whether cursor lies on the first-parent chain of
// head and, if so, returns cursor's first parent (or "" if cursor is the root).
// Runs in O(segments) with zero heap allocations. The third return value is
// false if either head or cursor is not present in the graph.
func (g *IdDag) FirstParentAfter(head, cursor string) (next string, inChain bool, known bool) {
	head = strings.TrimSpace(head)
	cursor = strings.TrimSpace(cursor)
	g.mu.RLock()
	defer g.mu.RUnlock()

	curID, okH := g.hashToID[head]
	cursorID, okC := g.hashToID[cursor]
	if !okH || !okC {
		return "", false, false
	}
	for {
		if curID < cursorID {
			return "", false, true
		}
		segIdx := g.segmentIndexLocked(curID)
		if segIdx < 0 {
			return "", false, true
		}
		seg := &g.segments[segIdx]
		if cursorID >= seg.Low && cursorID <= curID {
			if cursorID > seg.Low {
				return g.idToHash[cursorID-1], true, true
			}
			if len(seg.Parents) > 0 {
				return g.idToHash[seg.Parents[0]], true, true
			}
			return "", true, true
		}
		if len(seg.Parents) == 0 {
			return "", false, true
		}
		curID = seg.Parents[0]
	}
}

// Range returns all commits reachable from to excluding all commits reachable
// from from (equivalent to Git's from..to), in reverse-topological order.
// When from is empty, all ancestors of to are returned.
// The second return value is false if to (or non-empty from) is not in the graph.
func (g *IdDag) Range(from, to string) ([]string, bool) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	g.mu.RLock()
	defer g.mu.RUnlock()

	toID, okTo := g.hashToID[to]
	if !okTo {
		return nil, false
	}
	if from == "" {
		return g.ancestorsLocked(toID, 0), true
	}
	fromID, okFrom := g.hashToID[from]
	if !okFrom {
		return nil, false
	}
	if fromID == toID {
		return []string{}, true
	}

	reachTo := g.ancestorSegmentsLocked(toID)
	reachFrom := g.ancestorSegmentsLocked(fromID)

	segIdxs := make([]int, 0, len(reachTo))
	for segIdx := range reachTo {
		segIdxs = append(segIdxs, segIdx)
	}
	sort.Slice(segIdxs, func(i, j int) bool { return segIdxs[i] > segIdxs[j] })

	out := make([]string, 0)
	for _, segIdx := range segIdxs {
		hi := reachTo[segIdx]
		lo := g.segments[segIdx].Low
		if fromMax, ok := reachFrom[segIdx]; ok {
			if fromMax >= hi {
				continue
			}
			lo = fromMax + 1
		}
		for id := hi; ; id-- {
			out = append(out, g.idToHash[id])
			if id == lo {
				break
			}
		}
	}
	return out, true
}

// ancestorSegmentsLocked returns, for every segment reachable from startID, the
// maximum commit ID within that segment reachable from startID. Every commit in
// [segments[s].Low, reach[s]] is reachable from startID.
func (g *IdDag) ancestorSegmentsLocked(startID uint64) map[int]uint64 {
	startSeg := g.segmentIndexLocked(startID)
	if startSeg < 0 {
		return nil
	}
	reach := map[int]uint64{startSeg: startID}
	stack := []int{startSeg}

	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, p := range g.segments[cur].Parents {
			pSeg := g.segmentIndexLocked(p)
			if pSeg < 0 {
				continue
			}
			if prev, exists := reach[pSeg]; exists {
				if p > prev {
					reach[pSeg] = p
				}
				continue
			}
			reach[pSeg] = p
			stack = append(stack, pSeg)
		}
	}
	return reach
}

func (g *IdDag) segmentIndexLocked(id uint64) int {
	lo, hi := 0, len(g.segments)-1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		seg := &g.segments[mid]
		if id < seg.Low {
			hi = mid - 1
		} else if id > seg.High {
			lo = mid + 1
		} else {
			return mid
		}
	}
	return -1
}
