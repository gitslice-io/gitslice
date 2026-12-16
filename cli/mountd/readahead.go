package mountd

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/client/lazyfs"
)

const (
	readAheadTrigger          = 6
	readAheadJitter           = 64
	readAheadFirstWindow      = 32
	readAheadMaxWindow        = 1024
	readAheadMaxFile          = 1 << 20
	readAheadMaxBytes         = 32 << 20
	readAheadMaxWorkersPerPID = 2
	readAheadMaxWorkers       = 4
	readAheadMaxPIDs          = 64
)

type pidWalk struct {
	pid      uint32
	last     int
	start    int
	lo, hi   int
	run      int
	aheadLo  int
	aheadHi  int
	window   int
	inflight int
	prev     *pidWalk
	next     *pidWalk
}

func (w *pidWalk) restart(i int) {
	w.last, w.start, w.lo, w.hi, w.run = i, i, i, i, 0
	w.aheadLo, w.aheadHi, w.window = i, i, readAheadFirstWindow
}

type readAhead struct {
	active    atomic.Bool
	missEpoch atomic.Uint64
	wg        sync.WaitGroup

	mu              sync.Mutex
	manifest        *lazyfs.Manifest
	order           []string
	index           map[string]int
	maxPIDs         int
	byPID           map[uint32]*pidWalk
	head            *pidWalk // most recently used
	tail            *pidWalk // least recently used
	inflightWorkers int
	warmEpoch       uint64
}

func (a *readAhead) reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.manifest, a.order, a.index = nil, nil, nil
	a.warmEpoch = 0
	a.clearWalksLocked()
	a.active.Store(false)
}

func (a *readAhead) clearWalksLocked() {
	a.byPID = nil
	a.head = nil
	a.tail = nil
}

func (a *readAhead) pidLimitLocked() int {
	if a.maxPIDs > 0 {
		return a.maxPIDs
	}
	return readAheadMaxPIDs
}

func (a *readAhead) moveToFrontLocked(w *pidWalk) {
	if a.head == w {
		return
	}
	if w.prev != nil {
		w.prev.next = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	}
	if a.tail == w {
		a.tail = w.prev
	}
	w.prev = nil
	w.next = a.head
	if a.head != nil {
		a.head.prev = w
	} else {
		a.tail = w
	}
	a.head = w
}

func (a *readAhead) getOrCreatePIDLocked(pid uint32) *pidWalk {
	if a.byPID == nil {
		a.byPID = make(map[uint32]*pidWalk)
	}
	if w, ok := a.byPID[pid]; ok {
		a.moveToFrontLocked(w)
		return w
	}
	limit := a.pidLimitLocked()
	for len(a.byPID) >= limit && a.tail != nil {
		victim := a.tail
		delete(a.byPID, victim.pid)
		a.tail = victim.prev
		if a.tail != nil {
			a.tail.next = nil
		} else {
			a.head = nil
		}
		victim.prev, victim.next = nil, nil
	}
	w := &pidWalk{pid: pid}
	w.restart(-1)
	a.byPID[pid] = w
	w.next = a.head
	if a.head != nil {
		a.head.prev = w
	} else {
		a.tail = w
	}
	a.head = w
	return w
}

func (a *readAhead) trackedPIDCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.byPID)
}

// WalkOrder lists the base's files as a depth-first walk of sorted directories.
// On lazy-tree manifests this returns nil so callers never trigger a full-repo
// ListDir/ReadTrees crawl.
func WalkOrder(m *lazyfs.Manifest) []lazyfs.BaseEntry {
	if m == nil || IsLazyManifest(m) {
		return nil
	}
	var out []lazyfs.BaseEntry
	var walk func(dir string)
	walk = func(dir string) {
		for _, name := range m.Children(dir) {
			child := joinGlobalPath(dir, name)
			entry, ok := m.Lookup(child)
			if !ok {
				continue
			}
			if entry.Kind == lazyfs.KindDir {
				walk(child)
			} else if entry.Kind == lazyfs.KindFile {
				out = append(out, entry)
			}
		}
	}
	walk("/")
	return out
}

func walkOrderPaths(m *lazyfs.Manifest) []string {
	if m == nil || IsLazyManifest(m) {
		return nil
	}
	var out []string
	var walk func(dir string)
	walk = func(dir string) {
		for _, name := range m.Children(dir) {
			child := joinGlobalPath(dir, name)
			entry, ok := m.Lookup(child)
			if !ok {
				continue
			}
			if entry.Kind == lazyfs.KindDir {
				walk(child)
			} else if entry.Kind == lazyfs.KindFile {
				out = append(out, entry.Path)
			}
		}
	}
	walk("/")
	return out
}

func (f *Fetcher) observeRead(pid uint32, p string) {
	if f.readAheadOff {
		return
	}
	f.mu.Lock()
	manifest := f.manifest
	f.mu.Unlock()
	if manifest == nil || IsLazyManifest(manifest) {
		return
	}
	a := &f.ahead
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.index == nil || a.manifest != manifest {
		a.manifest = manifest
		a.order = walkOrderPaths(manifest)
		a.index = make(map[string]int, len(a.order))
		for i, path := range a.order {
			a.index[path] = i
		}
		a.clearWalksLocked()
	}
	i, ok := a.index[p]
	if !ok {
		return
	}
	w := a.getOrCreatePIDLocked(pid)
	if i == w.last {
		return
	}
	if w.start < 0 || i < w.lo-readAheadJitter || i > w.hi+readAheadJitter {
		w.restart(i)
		return
	}
	w.last = i
	w.lo, w.hi = min(w.lo, i), max(w.hi, i)
	w.run++
	if w.run < readAheadTrigger || w.inflight >= readAheadMaxWorkersPerPID || a.inflightWorkers >= readAheadMaxWorkers {
		return
	}
	var paths []string
	if w.hi-w.start >= w.start-w.lo {
		if w.aheadHi >= w.hi+w.window/2 {
			return
		}
		from, to := max(w.aheadHi, w.hi)+1, min(w.hi+w.window, len(a.order)-1)
		if from > to {
			return
		}
		paths = make([]string, to-from+1)
		copy(paths, a.order[from:to+1])
		w.aheadHi = to
	} else {
		if w.aheadLo <= w.lo-w.window/2 {
			return
		}
		from, to := min(w.aheadLo, w.lo)-1, max(w.lo-w.window, 0)
		if from < to {
			return
		}
		paths = make([]string, 0, from-to+1)
		for j := from; j >= to; j-- {
			paths = append(paths, a.order[j])
		}
		w.aheadLo = to
	}
	w.window = min(w.window*2, readAheadMaxWindow)
	w.inflight++
	a.inflightWorkers++
	epoch := a.missEpoch.Load()
	a.wg.Add(1)
	go f.readAheadFetch(manifest, w, paths, epoch)
}

// WaitReadAhead blocks until all in-flight read-ahead worker goroutines exit.
func (f *Fetcher) WaitReadAhead() {
	f.ahead.wg.Wait()
}

func (f *Fetcher) readAheadFetch(manifest *lazyfs.Manifest, w *pidWalk, paths []string, epoch uint64) {
	defer f.ahead.wg.Done()
	defer func() {
		f.ahead.mu.Lock()
		if w != nil && w.inflight > 0 {
			w.inflight--
		}
		f.ahead.inflightWorkers--
		if f.ahead.inflightWorkers == 0 && f.ahead.warmEpoch != 0 && f.ahead.warmEpoch == f.ahead.missEpoch.Load() {
			f.ahead.active.Store(false)
		}
		f.ahead.mu.Unlock()
	}()
	type job struct {
		batch []lazyfs.BaseEntry
		call  *fetchCall
	}
	f.mu.Lock()
	if time.Until(f.downUntil) > 0 || f.manifest != manifest {
		f.mu.Unlock()
		return
	}
	commitID := f.commitID
	if f.bgSem == nil {
		f.bgSem = make(chan struct{}, FetchConcurrency)
	}
	bgSem := f.bgSem
	f.mu.Unlock()

	seen := make(map[string]bool, len(paths))
	uncached := make([]lazyfs.BaseEntry, 0, len(paths))
	for _, p := range paths {
		entry, ok := manifest.Lookup(p)
		if !ok || entry.Kind != lazyfs.KindFile || entry.Size > readAheadMaxFile || seen[entry.ContentHash] {
			continue
		}
		seen[entry.ContentHash] = true
		if f.cache.Exists(entry.ContentHash) {
			continue
		}
		uncached = append(uncached, entry)
	}
	if len(uncached) == 0 {
		f.ahead.mu.Lock()
		if f.ahead.missEpoch.Load() == epoch {
			f.ahead.warmEpoch = epoch
		}
		f.ahead.mu.Unlock()
		return
	}

	f.mu.Lock()
	if time.Until(f.downUntil) > 0 || f.commitID != commitID {
		f.mu.Unlock()
		return
	}
	if f.inflight == nil {
		f.inflight = map[string]*fetchCall{}
	}
	var jobs []job
	var cur []lazyfs.BaseEntry
	var curBytes, total int64
	flush := func() {
		if len(cur) == 0 {
			return
		}
		call := &fetchCall{done: make(chan struct{})}
		for _, entry := range cur {
			f.inflight[entry.ContentHash] = call
		}
		jobs = append(jobs, job{cur, call})
		cur, curBytes = nil, 0
	}
	for _, entry := range uncached {
		if f.inflight[entry.ContentHash] != nil || f.completed[entry.ContentHash] {
			continue
		}
		if total+entry.Size > readAheadMaxBytes {
			break
		}
		if len(cur) >= BatchMaxFiles || curBytes+entry.Size > BatchMaxBytes {
			flush()
		}
		cur = append(cur, entry)
		curBytes += entry.Size
		total += entry.Size
	}
	flush()
	f.mu.Unlock()

	var wg sync.WaitGroup
	for _, j := range jobs {
		wg.Add(1)
		bgSem <- struct{}{}
		go func(j job) {
			defer wg.Done()
			defer func() { <-bgSem }()
			_, _, _ = f.runBatch(context.Background(), commitID, j.batch, j.call, nil)
		}(j)
	}
	wg.Wait()
}
