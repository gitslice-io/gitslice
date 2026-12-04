package nfsfs

import (
	"crypto/rand"
	"encoding/binary"
	"path"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

const (
	// fhWireLen is the fixed byte length of our opaque NFSv3 filehandles
	// (epoch uint64 + id uint64 + gen uint64 = 24 bytes <= FHSIZE3=64).
	fhWireLen = 24

	rootHandleID uint64 = 1
	gsHandleID   uint64 = 2
	firstAllocID uint64 = 3
)

type handleKind uint8

const (
	handleRepo handleKind = iota + 1
	handleGs
)

type fhEntry struct {
	id        uint64
	gen       uint64
	kind      handleKind
	path      string // repo path ("/", "/a/b") or gs relPath ("", "workspace.json")
	entryKind lazyfs.Kind
	dirVerf   uint64
	bumpTime  time.Time
	mtimeSet  *time.Time
	exclVerf  [nfs3CreateVerfSize]byte
	hasExcl   bool
}

// fhSnapshot is an immutable value copy of an fhEntry safe to use outside mu.
type fhSnapshot struct {
	id        uint64
	gen       uint64
	kind      handleKind
	path      string
	entryKind lazyfs.Kind
	dirVerf   uint64
	bumpTime  time.Time
	mtimeSet  time.Time
	hasMtime  bool
	exclVerf  [nfs3CreateVerfSize]byte
	hasExcl   bool
}

func (e *fhEntry) snapshot() fhSnapshot {
	snap := fhSnapshot{
		id:        e.id,
		gen:       e.gen,
		kind:      e.kind,
		path:      e.path,
		entryKind: e.entryKind,
		dirVerf:   e.dirVerf,
		bumpTime:  e.bumpTime,
		exclVerf:  e.exclVerf,
		hasExcl:   e.hasExcl,
	}
	if e.mtimeSet != nil {
		snap.mtimeSet = *e.mtimeSet
		snap.hasMtime = true
	}
	return snap
}

func (snap fhSnapshot) cookieVerfBytes() [nfs3CookieVerfSize]byte {
	var b [nfs3CookieVerfSize]byte
	binary.BigEndian.PutUint64(b[:], snap.dirVerf)
	return b
}

// handleTable maintains bidirectional mappings between opaque NFSv3
// filehandles and repository or .gs passthrough paths, along with monotonic
// directory verifiers and invalidation timestamp floors.
type handleTable struct {
	epoch uint64

	mu         sync.RWMutex
	nextID     uint64
	nextGen    uint64
	nextVerf   uint64
	lastBump   time.Time
	invalFloor time.Time
	byID       map[uint64]*fhEntry
	repoByPath map[string]uint64
	gsByPath   map[string]uint64
}

func newHandleTable(hasGs bool, started time.Time) *handleTable {
	var ep [8]byte
	if _, err := rand.Read(ep[:]); err != nil {
		binary.BigEndian.PutUint64(ep[:], uint64(started.UnixNano()))
	}
	epoch := binary.BigEndian.Uint64(ep[:])
	if epoch == 0 {
		epoch = 1
	}

	ht := &handleTable{
		epoch:      epoch,
		nextID:     firstAllocID,
		nextGen:    1,
		nextVerf:   1,
		lastBump:   started.UTC(),
		byID:       make(map[uint64]*fhEntry, 64),
		repoByPath: make(map[string]uint64, 64),
		gsByPath:   make(map[string]uint64, 16),
	}

	root := &fhEntry{
		id:        rootHandleID,
		gen:       ht.allocGenLocked(),
		kind:      handleRepo,
		path:      "/",
		entryKind: lazyfs.KindDir,
		dirVerf:   ht.allocVerfLocked(),
	}
	ht.byID[root.id] = root
	ht.repoByPath["/"] = root.id

	if hasGs {
		gs := &fhEntry{
			id:        gsHandleID,
			gen:       ht.allocGenLocked(),
			kind:      handleGs,
			path:      "",
			entryKind: lazyfs.KindDir,
			dirVerf:   ht.allocVerfLocked(),
		}
		ht.byID[gs.id] = gs
		ht.gsByPath[""] = gs.id
	}

	return ht
}

func (ht *handleTable) allocGenLocked() uint64 {
	g := ht.nextGen
	ht.nextGen++
	return g
}

func (ht *handleTable) allocVerfLocked() uint64 {
	v := ht.nextVerf
	ht.nextVerf++
	return v
}

func (ht *handleTable) nextBumpLocked() time.Time {
	now := time.Now().UTC()
	minNext := ht.lastBump.Add(time.Microsecond)
	if !now.After(ht.lastBump) || now.Before(minNext) {
		now = minNext
	}
	ht.lastBump = now
	return now
}

func (ht *handleTable) encode(snap fhSnapshot) []byte {
	b := make([]byte, fhWireLen)
	binary.BigEndian.PutUint64(b[0:8], ht.epoch)
	binary.BigEndian.PutUint64(b[8:16], snap.id)
	binary.BigEndian.PutUint64(b[16:24], snap.gen)
	return b
}

func (ht *handleTable) rootFH() []byte {
	ht.mu.RLock()
	snap := ht.byID[rootHandleID].snapshot()
	ht.mu.RUnlock()
	return ht.encode(snap)
}

func (ht *handleTable) resolve(fh []byte) (fhSnapshot, bool) {
	if len(fh) != fhWireLen {
		return fhSnapshot{}, false
	}
	if binary.BigEndian.Uint64(fh[0:8]) != ht.epoch {
		return fhSnapshot{}, false
	}
	id := binary.BigEndian.Uint64(fh[8:16])
	gen := binary.BigEndian.Uint64(fh[16:24])

	ht.mu.RLock()
	e, ok := ht.byID[id]
	if !ok || e.gen != gen {
		ht.mu.RUnlock()
		return fhSnapshot{}, false
	}
	snap := e.snapshot()
	ht.mu.RUnlock()
	return snap, true
}

func (ht *handleTable) getByID(id uint64) (fhSnapshot, bool) {
	ht.mu.RLock()
	e, ok := ht.byID[id]
	if !ok {
		ht.mu.RUnlock()
		return fhSnapshot{}, false
	}
	snap := e.snapshot()
	ht.mu.RUnlock()
	return snap, true
}

func (ht *handleTable) ensureRepo(p string, kind lazyfs.Kind) fhSnapshot {
	p = normalizeRepoPath(p)
	ht.mu.Lock()
	defer ht.mu.Unlock()

	if id, ok := ht.repoByPath[p]; ok {
		if e, ok := ht.byID[id]; ok {
			if e.entryKind == kind || id == rootHandleID {
				return e.snapshot()
			}
			// Entry changed kind (e.g., file replaced by dir): invalidate old handle.
			delete(ht.byID, id)
		}
		delete(ht.repoByPath, p)
	}

	id := ht.nextID
	ht.nextID++
	e := &fhEntry{
		id:        id,
		gen:       ht.allocGenLocked(),
		kind:      handleRepo,
		path:      p,
		entryKind: kind,
		bumpTime:  ht.invalFloor,
	}
	if kind == lazyfs.KindDir {
		e.dirVerf = ht.allocVerfLocked()
	}
	ht.byID[id] = e
	ht.repoByPath[p] = id
	return e.snapshot()
}

func (ht *handleTable) ensureGs(rel string, kind lazyfs.Kind) fhSnapshot {
	rel = normalizeGsRel(rel)
	ht.mu.Lock()
	defer ht.mu.Unlock()

	if id, ok := ht.gsByPath[rel]; ok {
		if e, ok := ht.byID[id]; ok {
			if e.entryKind == kind || id == gsHandleID {
				return e.snapshot()
			}
			delete(ht.byID, id)
		}
		delete(ht.gsByPath, rel)
	}

	id := ht.nextID
	ht.nextID++
	e := &fhEntry{
		id:        id,
		gen:       ht.allocGenLocked(),
		kind:      handleGs,
		path:      rel,
		entryKind: kind,
	}
	if kind == lazyfs.KindDir {
		e.dirVerf = ht.allocVerfLocked()
	}
	ht.byID[id] = e
	ht.gsByPath[rel] = id
	return e.snapshot()
}

func (ht *handleTable) evictByID(id uint64) {
	if id == rootHandleID || id == gsHandleID {
		return
	}
	ht.mu.Lock()
	defer ht.mu.Unlock()
	e, ok := ht.byID[id]
	if !ok {
		return
	}
	delete(ht.byID, id)
	if e.kind == handleRepo {
		if cur, ok := ht.repoByPath[e.path]; ok && cur == id {
			delete(ht.repoByPath, e.path)
		}
	} else {
		if cur, ok := ht.gsByPath[e.path]; ok && cur == id {
			delete(ht.gsByPath, e.path)
		}
	}
}

func (ht *handleTable) evictRepo(p string) {
	p = normalizeRepoPath(p)
	if p == "/" {
		return
	}
	prefix := p + "/"
	ht.mu.Lock()
	defer ht.mu.Unlock()
	for k, id := range ht.repoByPath {
		if k == p || strings.HasPrefix(k, prefix) {
			if id == rootHandleID {
				continue
			}
			delete(ht.repoByPath, k)
			delete(ht.byID, id)
		}
	}
}

func (ht *handleTable) evictGs(rel string) {
	rel = normalizeGsRel(rel)
	if rel == "" {
		return
	}
	prefix := rel + "/"
	ht.mu.Lock()
	defer ht.mu.Unlock()
	for k, id := range ht.gsByPath {
		if k == rel || strings.HasPrefix(k, prefix) {
			if id == gsHandleID {
				continue
			}
			delete(ht.gsByPath, k)
			delete(ht.byID, id)
		}
	}
}

func (ht *handleTable) renameRepo(oldPath, newPath string) {
	oldPath = normalizeRepoPath(oldPath)
	newPath = normalizeRepoPath(newPath)
	ht.mu.Lock()
	defer ht.mu.Unlock()

	now := ht.nextBumpLocked()
	if oldPath == newPath {
		if id, ok := ht.repoByPath[oldPath]; ok {
			if e := ht.byID[id]; e != nil {
				e.bumpTime = now
			}
		}
		return
	}

	// Evict any overwritten destination handle (and its subtree).
	newPrefix := newPath + "/"
	for k, id := range ht.repoByPath {
		if k == newPath || strings.HasPrefix(k, newPrefix) {
			if id == rootHandleID {
				continue
			}
			delete(ht.repoByPath, k)
			delete(ht.byID, id)
		}
	}

	// Collect and relocate oldPath and all tracked descendants, preserving handleIDs.
	oldPrefix := oldPath + "/"
	type move struct {
		oldKey string
		newKey string
		id     uint64
	}
	var moves []move
	for k, id := range ht.repoByPath {
		if k == oldPath {
			moves = append(moves, move{oldKey: k, newKey: newPath, id: id})
		} else if strings.HasPrefix(k, oldPrefix) {
			moves = append(moves, move{oldKey: k, newKey: newPath + k[len(oldPath):], id: id})
		}
	}
	for _, m := range moves {
		delete(ht.repoByPath, m.oldKey)
	}
	for _, m := range moves {
		if e := ht.byID[m.id]; e != nil {
			e.path = m.newKey
			e.bumpTime = now
			ht.repoByPath[m.newKey] = m.id
		}
	}

	ht.touchRepoDirLocked(parentRepoPath(oldPath), now)
	ht.touchRepoDirLocked(parentRepoPath(newPath), now)
}

func (ht *handleTable) renameGs(oldRel, newRel string) {
	oldRel = normalizeGsRel(oldRel)
	newRel = normalizeGsRel(newRel)
	ht.mu.Lock()
	defer ht.mu.Unlock()

	now := ht.nextBumpLocked()
	if oldRel == newRel {
		if id, ok := ht.gsByPath[oldRel]; ok {
			if e := ht.byID[id]; e != nil {
				e.bumpTime = now
			}
		}
		return
	}

	newPrefix := newRel + "/"
	for k, id := range ht.gsByPath {
		if k == newRel || strings.HasPrefix(k, newPrefix) {
			if id == gsHandleID {
				continue
			}
			delete(ht.gsByPath, k)
			delete(ht.byID, id)
		}
	}

	oldPrefix := oldRel + "/"
	type move struct {
		oldKey string
		newKey string
		id     uint64
	}
	var moves []move
	for k, id := range ht.gsByPath {
		if k == oldRel {
			moves = append(moves, move{oldKey: k, newKey: newRel, id: id})
		} else if strings.HasPrefix(k, oldPrefix) {
			moves = append(moves, move{oldKey: k, newKey: newRel + k[len(oldRel):], id: id})
		}
	}
	for _, m := range moves {
		delete(ht.gsByPath, m.oldKey)
	}
	for _, m := range moves {
		if e := ht.byID[m.id]; e != nil {
			e.path = m.newKey
			e.bumpTime = now
			ht.gsByPath[m.newKey] = m.id
		}
	}

	ht.touchGsDirLocked(gsParent(oldRel), now)
	ht.touchGsDirLocked(gsParent(newRel), now)
}

func (ht *handleTable) touchRepoDirLocked(dirPath string, now time.Time) {
	if id, ok := ht.repoByPath[dirPath]; ok {
		if e := ht.byID[id]; e != nil {
			e.bumpTime = now
			e.mtimeSet = nil
			e.dirVerf = ht.allocVerfLocked()
		}
	}
}

func (ht *handleTable) touchGsDirLocked(dirRel string, now time.Time) {
	if id, ok := ht.gsByPath[dirRel]; ok {
		if e := ht.byID[id]; e != nil {
			e.bumpTime = now
			e.mtimeSet = nil
			e.dirVerf = ht.allocVerfLocked()
		}
	}
}

func (ht *handleTable) touchDir(kind handleKind, p string) {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	now := ht.nextBumpLocked()
	if kind == handleRepo {
		ht.touchRepoDirLocked(normalizeRepoPath(p), now)
	} else {
		ht.touchGsDirLocked(normalizeGsRel(p), now)
	}
}

func (ht *handleTable) touchEntry(id uint64, clearMtime bool) {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	now := ht.nextBumpLocked()
	if e := ht.byID[id]; e != nil {
		e.bumpTime = now
		if clearMtime {
			e.mtimeSet = nil
		}
	}
}

// touchServerTime advances an entry's server-assigned mtime/ctime monotonically
// using nextBumpLocked so SET_TO_SERVER_TIME never steps backward behind lastBump.
func (ht *handleTable) touchServerTime(id uint64) time.Time {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	now := ht.nextBumpLocked()
	if e := ht.byID[id]; e != nil {
		e.bumpTime = now
		e.mtimeSet = &now
	}
	return now
}

func (ht *handleTable) setMtime(id uint64, t time.Time) {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	now := ht.nextBumpLocked()
	if e := ht.byID[id]; e != nil {
		tc := t.UTC()
		e.mtimeSet = &tc
		e.bumpTime = now
	}
}

func (ht *handleTable) setExclVerf(id uint64, verf [nfs3CreateVerfSize]byte) {
	ht.mu.Lock()
	defer ht.mu.Unlock()
	if e := ht.byID[id]; e != nil {
		e.exclVerf = verf
		e.hasExcl = true
	}
}

func (ht *handleTable) matchesExclVerf(kind handleKind, p string, verf [nfs3CreateVerfSize]byte) (fhSnapshot, bool) {
	ht.mu.RLock()
	defer ht.mu.RUnlock()
	var id uint64
	var ok bool
	if kind == handleRepo {
		id, ok = ht.repoByPath[normalizeRepoPath(p)]
	} else {
		id, ok = ht.gsByPath[normalizeGsRel(p)]
	}
	if !ok {
		return fhSnapshot{}, false
	}
	e := ht.byID[id]
	if e == nil || !e.hasExcl || e.exclVerf != verf {
		return fhSnapshot{}, false
	}
	return e.snapshot(), true
}

// invalidateRepo bumps ctime/mtime floors and directory cookieverf tokens for
// all affected repository paths (and evicts handles whose backing entry
// vanished, changed kind, or is a symlink whose target may have changed),
// without ever invalidating /.gs passthrough handles. statFn is invoked
// outside ht.mu; candidates capture (path, id, gen) so a concurrent
// unlink+recreate cannot cause ABA eviction of the new handle. It returns the
// deduplicated repository paths that were actively tracked (plus nearest
// tracked ancestor directories) so the local OS NFS client cache can be
// flushed immediately.
func (ht *handleTable) invalidateRepo(paths []string, statFn func(string) (lazyfs.Kind, bool)) []string {
	if len(paths) == 0 {
		return nil
	}
	norm := make([]string, 0, len(paths))
	fullRoot := false
	for _, raw := range paths {
		p := normalizeRepoPath(raw)
		if p == "/" {
			fullRoot = true
		}
		norm = append(norm, p)
	}

	type repoCandidate struct {
		path string
		id   uint64
		gen  uint64
	}

	// Collect candidate tracked repo entries (path, id, gen) under read lock.
	ht.mu.RLock()
	var candidates []repoCandidate
	if fullRoot {
		candidates = make([]repoCandidate, 0, len(ht.repoByPath))
		for p, id := range ht.repoByPath {
			if p == "/" || id == rootHandleID {
				continue
			}
			if e := ht.byID[id]; e != nil {
				candidates = append(candidates, repoCandidate{path: p, id: id, gen: e.gen})
			}
		}
	} else {
		seen := make(map[string]struct{}, len(norm)*2)
		for _, p := range norm {
			prefix := p + "/"
			for tracked, id := range ht.repoByPath {
				if tracked == "/" || id == rootHandleID {
					continue
				}
				if tracked == p || strings.HasPrefix(tracked, prefix) {
					if _, dup := seen[tracked]; !dup {
						seen[tracked] = struct{}{}
						if e := ht.byID[id]; e != nil {
							candidates = append(candidates, repoCandidate{path: tracked, id: id, gen: e.gen})
						}
					}
				}
			}
		}
	}
	ht.mu.RUnlock()

	// Stat candidates outside ht.mu to keep lock ordering clean.
	type statRes struct {
		kind   lazyfs.Kind
		exists bool
	}
	results := make(map[string]statRes, len(candidates))
	if statFn != nil {
		for _, c := range candidates {
			k, ok := statFn(c.path)
			results[c.path] = statRes{kind: k, exists: ok}
		}
	}

	ht.mu.Lock()
	defer ht.mu.Unlock()
	now := ht.nextBumpLocked()

	affectedSet := make(map[string]struct{}, len(candidates)+len(norm)+1)
	addAffected := func(p string) {
		affectedSet[p] = struct{}{}
	}

	if fullRoot {
		ht.invalFloor = now
		ht.touchRepoDirLocked("/", now)
		addAffected("/")
	}

	for _, c := range candidates {
		id, ok := ht.repoByPath[c.path]
		if !ok || id != c.id || id == rootHandleID {
			continue
		}
		e := ht.byID[id]
		if e == nil || e.gen != c.gen {
			continue
		}
		addAffected(c.path)
		if statFn != nil {
			res := results[c.path]
			if !res.exists || res.kind != e.entryKind || e.entryKind == lazyfs.KindSymlink {
				delete(ht.repoByPath, c.path)
				delete(ht.byID, id)
				continue
			}
		}
		e.bumpTime = now
		e.mtimeSet = nil
		if e.entryKind == lazyfs.KindDir {
			e.dirVerf = ht.allocVerfLocked()
		}
	}

	if !fullRoot {
		for _, p := range norm {
			// Walk up to the nearest tracked ancestor directory (always hitting
			// "/" at the top) so newly created subtrees also invalidate cached
			// parent directory listings and negative namecache entries.
			for anc := parentRepoPath(p); ; anc = parentRepoPath(anc) {
				if _, ok := ht.repoByPath[anc]; ok {
					ht.touchRepoDirLocked(anc, now)
					addAffected(anc)
					break
				}
				if anc == "/" {
					break
				}
			}
			if id, ok := ht.repoByPath[p]; ok {
				if e := ht.byID[id]; e != nil && e.entryKind == lazyfs.KindDir {
					ht.touchRepoDirLocked(p, now)
					addAffected(p)
				}
			}
		}
	}

	affected := make([]string, 0, len(affectedSet))
	for p := range affectedSet {
		affected = append(affected, p)
	}
	return affected
}

func normalizeRepoPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || p == "/" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	clean := path.Clean(p)
	if clean == "." {
		return "/"
	}
	return clean
}

func parentRepoPath(p string) string {
	if p == "" || p == "/" {
		return "/"
	}
	return path.Dir(p)
}

func childRepoPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

func normalizeGsRel(rel string) string {
	rel = strings.Trim(rel, "/")
	if rel == "." {
		return ""
	}
	return rel
}

func gsJoin(parentRel, name string) string {
	if parentRel == "" {
		return name
	}
	return parentRel + "/" + name
}

func gsParent(rel string) string {
	rel = normalizeGsRel(rel)
	if rel == "" {
		return ""
	}
	idx := strings.LastIndexByte(rel, '/')
	if idx < 0 {
		return ""
	}
	return rel[:idx]
}
