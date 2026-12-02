package mountd

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/lazyfs"
)

const (
	readAheadTrigger     = 6
	readAheadJitter      = 64
	readAheadFirstWindow = 32
	readAheadMaxWindow   = 1024
	readAheadMaxFile     = 1 << 20
	readAheadMaxBytes    = 32 << 20
	readAheadMaxWorkers  = 2
)

type readAhead struct {
	active    atomic.Bool
	missEpoch atomic.Uint64

	mu              sync.Mutex
	manifest        *lazyfs.Manifest
	order           []string
	index           map[string]int
	last            int
	start           int
	lo, hi          int
	run             int
	aheadLo         int
	aheadHi         int
	window          int
	inflightWorkers int
	warmEpoch       uint64
}

func (a *readAhead) reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.manifest, a.order, a.index = nil, nil, nil
	a.warmEpoch = 0
	a.restart(-1)
	a.active.Store(false)
}

func (a *readAhead) restart(i int) {
	a.last, a.start, a.lo, a.hi, a.run = i, i, i, i, 0
	a.aheadLo, a.aheadHi, a.window = i, i, readAheadFirstWindow
}

// WalkOrder lists the base's files as a depth-first walk of sorted directories.
func WalkOrder(m *lazyfs.Manifest) []lazyfs.BaseEntry {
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

func (f *Fetcher) observeRead(p string) {
	if f.readAheadOff {
		return
	}
	f.mu.Lock()
	manifest := f.manifest
	f.mu.Unlock()
	if manifest == nil {
		return
	}
	a := &f.ahead
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.window == 0 {
		a.restart(-1)
	}
	if a.index == nil || a.manifest != manifest {
		a.manifest = manifest
		a.order = walkOrderPaths(manifest)
		a.index = make(map[string]int, len(a.order))
		for i, path := range a.order {
			a.index[path] = i
		}
		a.restart(-1)
	}
	i, ok := a.index[p]
	if !ok || i == a.last {
		return
	}
	if a.start < 0 || i < a.lo-readAheadJitter || i > a.hi+readAheadJitter {
		a.restart(i)
		return
	}
	a.last = i
	a.lo, a.hi = min(a.lo, i), max(a.hi, i)
	a.run++
	if a.run < readAheadTrigger || a.inflightWorkers >= readAheadMaxWorkers {
		return
	}
	var paths []string
	if a.hi-a.start >= a.start-a.lo {
		if a.aheadHi >= a.hi+a.window/2 {
			return
		}
		from, to := max(a.aheadHi, a.hi)+1, min(a.hi+a.window, len(a.order)-1)
		if from > to {
			return
		}
		paths = make([]string, to-from+1)
		copy(paths, a.order[from:to+1])
		a.aheadHi = to
	} else {
		if a.aheadLo <= a.lo-a.window/2 {
			return
		}
		from, to := min(a.aheadLo, a.lo)-1, max(a.lo-a.window, 0)
		if from < to {
			return
		}
		paths = make([]string, 0, from-to+1)
		for j := from; j >= to; j-- {
			paths = append(paths, a.order[j])
		}
		a.aheadLo = to
	}
	a.window = min(a.window*2, readAheadMaxWindow)
	a.inflightWorkers++
	epoch := a.missEpoch.Load()
	go f.readAheadFetch(manifest, paths, epoch)
}

func (f *Fetcher) readAheadFetch(manifest *lazyfs.Manifest, paths []string, epoch uint64) {
	defer func() {
		f.ahead.mu.Lock()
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
