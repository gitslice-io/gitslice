package lazyfs

import (
	"hash/fnv"
	"sort"
	"sync"
)

const (
	// RootIno is the fixed inode number of the workspace root "/".
	RootIno uint64 = 1

	// Monotonic allocated inodes occupy [2, baseInoBit-1].
	// Deterministic base inodes occupy [baseInoBit, (1<<63)-1].
	// Keeping all lazyfs inodes strictly below 1<<63 leaves [1<<63, MaxUint64]
	// untouched for FUSE bridges (such as go-fuse's automaticIno for /.gs).
	baseInoBit  uint64 = 1 << 62
	baseInoMask uint64 = baseInoBit - 1
)

// baseHashFunc maps a clean base path to a deterministic 62-bit inode number
// in [baseInoBit, (1<<63)-1]. Tests may temporarily replace it to exercise
// collision fallback.
var baseHashFunc = defaultBaseInoHash

func defaultBaseInoHash(p string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	return baseInoBit | (h.Sum64() & baseInoMask)
}

// InodeTable tracks monotonic 64-bit inode numbers (Ino) and per-path
// generation numbers (Gen) across base and local layers.
//
// Ino numbers for new local entries are monotonically allocated starting at 2
// (root is 1) and persisted via nextIno in local/index. Untouched base entries
// receive collision-safe deterministic Inos in [1<<62, (1<<63)-1] (falling back
// to monotonic allocation on any collision with a local entry, moved subtree,
// or hash peer) and keep that same Ino if materialized or renamed.
type InodeTable struct {
	mu         sync.RWMutex
	nextIno    uint64
	rootGen    uint64
	localByIno map[uint64]string // active non-whiteout local entry Ino -> path
	baseByPath map[string]uint64 // cached live base path -> Ino
	baseByIno  map[uint64]string // reverse of baseByPath
	pathGen    map[string]uint64 // path -> current generation (>= 1 when present)
}

func newInodeTable() *InodeTable {
	return &InodeTable{
		nextIno:    2,
		rootGen:    1,
		localByIno: map[uint64]string{},
		baseByPath: map[string]uint64{},
		baseByIno:  map[uint64]string{},
		pathGen:    map[string]uint64{},
	}
}

// NextIno returns the next monotonic inode number to persist in journal records.
func (t *InodeTable) NextIno() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.nextIno < 2 {
		return 2
	}
	return t.nextIno
}

func (t *InodeTable) advanceNextIno(minNext uint64) {
	if minNext < 2 || minNext >= baseInoBit {
		return
	}
	t.mu.Lock()
	if minNext > t.nextIno {
		t.nextIno = minNext
	}
	t.mu.Unlock()
}

func (t *InodeTable) rootGenNow() uint64 {
	t.mu.RLock()
	g := t.rootGen
	t.mu.RUnlock()
	if g == 0 {
		return 1
	}
	return g
}

func (t *InodeTable) bumpRootGen() {
	t.mu.Lock()
	if t.rootGen == 0 {
		t.rootGen = 1
	}
	t.rootGen++
	t.mu.Unlock()
}

func (t *InodeTable) allocNextLocked() uint64 {
	for {
		if t.nextIno < 2 || t.nextIno >= baseInoBit {
			t.nextIno = 2
		}
		ino := t.nextIno
		t.nextIno++
		if _, used := t.localByIno[ino]; used {
			continue
		}
		if _, used := t.baseByIno[ino]; used {
			continue
		}
		return ino
	}
}

// allocIno allocates a fresh monotonic inode number for a newly created entry.
func (t *InodeTable) allocIno() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.allocNextLocked()
}

// genForNewPath returns the generation to assign to a newly created entry at p.
// If p was previously unlinked/removed/restored, pathGen[p] already holds the
// bumped generation; otherwise it starts at 1.
func (t *InodeTable) genForNewPath(p string) uint64 {
	t.mu.RLock()
	g := t.pathGen[p]
	t.mu.RUnlock()
	if g == 0 {
		return 1
	}
	return g
}

// genForBase returns the current generation of a base entry at p.
func (t *InodeTable) genForBase(p string) uint64 {
	t.mu.RLock()
	g := t.pathGen[p]
	t.mu.RUnlock()
	if g == 0 {
		return 1
	}
	return g
}

// bumpGen increments the generation of p above both its recorded pathGen and
// prevGen, returning the new generation.
func (t *InodeTable) bumpGen(p string, prevGen uint64) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.pathGen[p]
	if prevGen > cur {
		cur = prevGen
	}
	if cur == 0 {
		cur = 1
	}
	next := cur + 1
	t.pathGen[p] = next
	return next
}

// ensurePathGen raises pathGen[p] to at least g.
func (t *InodeTable) ensurePathGen(p string, g uint64) {
	if g <= 1 {
		return
	}
	t.mu.Lock()
	if g > t.pathGen[p] {
		t.pathGen[p] = g
	}
	t.mu.Unlock()
}

// baseIno resolves or lazily assigns a collision-safe inode number for a base
// entry visible at livePath backed by originPath in the base manifest.
func (t *InodeTable) baseIno(livePath, originPath string, originClaimedElsewhere bool) uint64 {
	t.mu.RLock()
	if ino, ok := t.baseByPath[livePath]; ok {
		t.mu.RUnlock()
		return ino
	}
	t.mu.RUnlock()

	t.mu.Lock()
	defer t.mu.Unlock()
	return t.baseInoLocked(livePath, originPath, originClaimedElsewhere)
}

func (t *InodeTable) baseInoLocked(livePath, originPath string, originClaimedElsewhere bool) uint64 {
	if ino, ok := t.baseByPath[livePath]; ok {
		return ino
	}
	candidate := baseHashFunc(originPath)
	collision := originClaimedElsewhere
	if !collision {
		if owner, used := t.localByIno[candidate]; used && owner != livePath {
			collision = true
		}
	}
	if !collision {
		if owner, used := t.baseByIno[candidate]; used && owner != livePath {
			collision = true
		}
	}
	ino := candidate
	if collision {
		ino = t.allocNextLocked()
	}
	t.baseByPath[livePath] = ino
	t.baseByIno[ino] = livePath
	return ino
}

// baseInoAndGen returns both the Ino and Gen for a base entry in minimal locking.
func (t *InodeTable) baseInoAndGen(livePath, originPath string, originClaimedElsewhere bool) (uint64, uint64) {
	t.mu.RLock()
	if ino, ok := t.baseByPath[livePath]; ok {
		g := t.pathGen[livePath]
		t.mu.RUnlock()
		if g == 0 {
			g = 1
		}
		return ino, g
	}
	t.mu.RUnlock()

	t.mu.Lock()
	ino := t.baseInoLocked(livePath, originPath, originClaimedElsewhere)
	g := t.pathGen[livePath]
	t.mu.Unlock()
	if g == 0 {
		g = 1
	}
	return ino, g
}

// fillBaseDirEntries populates Ino and Gen on a slice of base-only DirEntries
// in a single RLock (upgrading once to Lock only if any entries are uncached).
func (t *InodeTable) fillBaseDirEntries(dir, baseDir string, out []DirEntry, hasConflict func(livePath, originPath string) bool) {
	if len(out) == 0 {
		return
	}
	var misses []int
	t.mu.RLock()
	for i := range out {
		livePath := joinPath(dir, out[i].Name)
		if ino, ok := t.baseByPath[livePath]; ok {
			out[i].Ino = ino
			g := t.pathGen[livePath]
			if g == 0 {
				g = 1
			}
			out[i].Gen = g
		} else {
			misses = append(misses, i)
		}
	}
	t.mu.RUnlock()
	if len(misses) == 0 {
		return
	}
	t.mu.Lock()
	for _, i := range misses {
		livePath := joinPath(dir, out[i].Name)
		originPath := joinPath(baseDir, out[i].Name)
		conflict := false
		if hasConflict != nil {
			conflict = hasConflict(livePath, originPath)
		}
		out[i].Ino = t.baseInoLocked(livePath, originPath, conflict)
		g := t.pathGen[livePath]
		if g == 0 {
			g = 1
		}
		out[i].Gen = g
	}
	t.mu.Unlock()
}

// syncLocalEntry keeps localByIno, baseByPath, and nextIno consistent with a
// change to f.entries[p]. Called under f.mu.Lock() inside setLocked.
func (t *InodeTable) syncLocalEntry(p string, oldEntry, newEntry *localEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if oldEntry != nil && oldEntry.Kind != entryWhiteout && oldEntry.Ino > 0 {
		if owner, ok := t.localByIno[oldEntry.Ino]; ok && owner == p {
			delete(t.localByIno, oldEntry.Ino)
		}
	}
	if newEntry != nil {
		// Any local entry (including whiteout) supersedes any cached baseIno at p.
		if oldBaseIno, ok := t.baseByPath[p]; ok {
			delete(t.baseByPath, p)
			if owner, ok := t.baseByIno[oldBaseIno]; ok && owner == p {
				delete(t.baseByIno, oldBaseIno)
			}
		}
		if newEntry.Kind == entryWhiteout {
			if newEntry.Gen > t.pathGen[p] {
				t.pathGen[p] = newEntry.Gen
			}
			return
		}
		if newEntry.Ino > 0 {
			t.localByIno[newEntry.Ino] = p
			if newEntry.Ino < baseInoBit && newEntry.Ino >= t.nextIno {
				t.nextIno = newEntry.Ino + 1
			}
		}
		if newEntry.Gen > t.pathGen[p] {
			t.pathGen[p] = newEntry.Gen
		}
	}
}

// resetLocal rebuilds localByIno from a full entries map (used by FS.reset).
// Existing pathGen and nextIno are preserved monotonically.
func (t *InodeTable) resetLocal(entries map[string]*localEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.localByIno = make(map[uint64]string, len(entries))
	for p, entry := range entries {
		if entry == nil {
			continue
		}
		if oldBaseIno, ok := t.baseByPath[p]; ok {
			delete(t.baseByPath, p)
			if owner, ok := t.baseByIno[oldBaseIno]; ok && owner == p {
				delete(t.baseByIno, oldBaseIno)
			}
		}
		if entry.Kind == entryWhiteout {
			if entry.Gen > t.pathGen[p] {
				t.pathGen[p] = entry.Gen
			}
			continue
		}
		if entry.Ino > 0 {
			t.localByIno[entry.Ino] = p
			if entry.Ino < baseInoBit && entry.Ino >= t.nextIno {
				t.nextIno = entry.Ino + 1
			}
		}
		if entry.Gen > t.pathGen[p] {
			t.pathGen[p] = entry.Gen
		}
	}
}

// finalizeReplay backfills deterministic monotonic Ino/Gen on any entries
// replayed from a legacy local/index that lacked Ino/Gen fields. It reports
// whether any entry was backfilled so Open can persist a snapshot immediately
// and prevent backfilled Ino numbers from drifting across future remounts.
func (t *InodeTable) finalizeReplay(entries map[string]*localEntry) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	var legacy []string
	backfilled := false
	for p, entry := range entries {
		if entry == nil || entry.Kind == entryWhiteout {
			continue
		}
		if entry.Gen == 0 {
			entry.Gen = 1
			backfilled = true
		}
		if entry.Ino == 0 {
			legacy = append(legacy, p)
			backfilled = true
		} else {
			t.localByIno[entry.Ino] = p
			if entry.Ino < baseInoBit && entry.Ino >= t.nextIno {
				t.nextIno = entry.Ino + 1
			}
		}
	}
	if len(legacy) == 0 {
		return backfilled
	}
	sort.Strings(legacy)
	for _, p := range legacy {
		entry := entries[p]
		ino := t.allocNextLocked()
		entry.Ino = ino
		t.localByIno[ino] = p
	}
	return true
}

// dropBasePath clears any cached base inode mapping at p.
func (t *InodeTable) dropBasePath(p string) {
	t.mu.Lock()
	if ino, ok := t.baseByPath[p]; ok {
		delete(t.baseByPath, p)
		if owner, ok := t.baseByIno[ino]; ok && owner == p {
			delete(t.baseByIno, ino)
		}
	}
	t.mu.Unlock()
}

// dropBaseSubtree clears any cached base inode mappings at or under p.
func (t *InodeTable) dropBaseSubtree(p string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if p == "/" {
		t.baseByPath = map[string]uint64{}
		t.baseByIno = map[uint64]string{}
		return
	}
	for q, ino := range t.baseByPath {
		if q == p || isUnder(q, p) {
			delete(t.baseByPath, q)
			if owner, ok := t.baseByIno[ino]; ok && owner == q {
				delete(t.baseByIno, ino)
			}
		}
	}
}

// transferBaseSubtree moves cached base inode mappings from oldPath/* to
// newPath/* during a directory Rename, clearing any overwritten entries at
// newPath/* so renamed base descendants keep their exact Ino.
func (t *InodeTable) transferBaseSubtree(oldPath, newPath string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	// First drop anything overwritten at or under newPath.
	for q, ino := range t.baseByPath {
		if q == newPath || isUnder(q, newPath) {
			delete(t.baseByPath, q)
			if owner, ok := t.baseByIno[ino]; ok && owner == q {
				delete(t.baseByIno, ino)
			}
		}
	}
	// Collect cached descendants strictly under oldPath (oldPath itself is now
	// a local entry at newPath in localByIno).
	type movedItem struct {
		dst string
		ino uint64
	}
	var moved []movedItem
	for q, ino := range t.baseByPath {
		if q == oldPath {
			delete(t.baseByPath, q)
			if owner, ok := t.baseByIno[ino]; ok && owner == q {
				delete(t.baseByIno, ino)
			}
			continue
		}
		if isUnder(q, oldPath) {
			delete(t.baseByPath, q)
			if owner, ok := t.baseByIno[ino]; ok && owner == q {
				delete(t.baseByIno, ino)
			}
			dst := newPath + q[len(oldPath):]
			moved = append(moved, movedItem{dst: dst, ino: ino})
		}
	}
	for _, m := range moved {
		// Only re-register if not already superseded by a local entry.
		if _, isLocal := t.localByIno[m.ino]; isLocal {
			continue
		}
		t.baseByPath[m.dst] = m.ino
		t.baseByIno[m.ino] = m.dst
	}
}
