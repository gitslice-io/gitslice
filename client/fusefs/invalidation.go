//go:build linux || darwin

package fusefs

import (
	"context"
	"strings"
	"sync"

	gofs "github.com/hanwen/go-fuse/v2/fs"
)

const defaultMaxInvalQueue = 4096

type evictTarget struct {
	parent *gofs.Inode
	name   string
}

type flushWaiter struct {
	seq uint64
	ch  chan struct{}
}

// invalQueue processes kernel reverse-invalidation notifications asynchronously
// on a single dedicated goroutine so callers (and FUSE handlers holding
// filesystem locks) never block or deadlock on kernel VFS locks.
type invalQueue struct {
	m        *Mounted
	maxQueue int

	mu           sync.Mutex
	closed       bool
	fullRoot     bool
	pendingOrder []string
	pendingSet   map[string]struct{}
	evictOrder   []evictTarget
	evictSet     map[evictTarget]struct{}
	enqueuedSeq  uint64
	processedSeq uint64
	waiters      []flushWaiter

	wakeCh    chan struct{}
	stopCh    chan struct{}
	stoppedCh chan struct{}
	stopOnce  sync.Once
}

func newInvalQueue(m *Mounted, maxQueue int) *invalQueue {
	if maxQueue <= 0 {
		maxQueue = defaultMaxInvalQueue
	}
	q := &invalQueue{
		m:         m,
		maxQueue:  maxQueue,
		wakeCh:    make(chan struct{}, 1),
		stopCh:    make(chan struct{}),
		stoppedCh: make(chan struct{}),
	}
	go q.run()
	return q
}

func normalizeInvalPath(p string) string {
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		return "/"
	}
	return "/" + trimmed
}

func (q *invalQueue) enqueuePaths(paths ...string) {
	if len(paths) == 0 {
		return
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	changed := false
	for _, raw := range paths {
		p := normalizeInvalPath(raw)
		if p == "/" {
			q.fullRoot = true
			q.pendingOrder = nil
			q.pendingSet = nil
			q.evictOrder = nil
			q.evictSet = nil
			changed = true
			break
		}
		if q.fullRoot {
			continue
		}
		if q.pendingSet == nil {
			q.pendingSet = make(map[string]struct{}, 16)
		}
		if _, dup := q.pendingSet[p]; dup {
			continue
		}
		if len(q.pendingOrder) >= q.maxQueue {
			// Bounded queue overflow fallback: collapse into a single full root
			// invalidation so callers never block and memory stays bounded.
			q.fullRoot = true
			q.pendingOrder = nil
			q.pendingSet = nil
			q.evictOrder = nil
			q.evictSet = nil
			changed = true
			break
		}
		q.pendingSet[p] = struct{}{}
		q.pendingOrder = append(q.pendingOrder, p)
		changed = true
	}
	if changed {
		q.enqueuedSeq++
		q.signalLocked()
	}
	q.mu.Unlock()
}

func (q *invalQueue) enqueueEvictions(targets []evictTarget) int {
	if len(targets) == 0 {
		return 0
	}
	q.mu.Lock()
	if q.closed || q.fullRoot {
		q.mu.Unlock()
		return 0
	}
	if q.evictSet == nil {
		q.evictSet = make(map[evictTarget]struct{}, len(targets))
	}
	added := 0
	for _, t := range targets {
		if t.parent == nil || t.name == "" {
			continue
		}
		if _, dup := q.evictSet[t]; dup {
			continue
		}
		if len(q.evictOrder) >= q.maxQueue {
			break
		}
		q.evictSet[t] = struct{}{}
		q.evictOrder = append(q.evictOrder, t)
		added++
	}
	if added > 0 {
		q.enqueuedSeq++
		q.signalLocked()
	}
	q.mu.Unlock()
	return added
}

func (q *invalQueue) signalLocked() {
	select {
	case q.wakeCh <- struct{}{}:
	default:
	}
}

func (q *invalQueue) isStopped() bool {
	select {
	case <-q.stopCh:
		return true
	default:
		return false
	}
}

func (q *invalQueue) run() {
	defer func() {
		q.mu.Lock()
		for _, w := range q.waiters {
			close(w.ch)
		}
		q.waiters = nil
		q.mu.Unlock()
		close(q.stoppedCh)
	}()

	for {
		q.mu.Lock()
		if q.closed {
			q.mu.Unlock()
			return
		}
		isFull := q.fullRoot
		q.fullRoot = false
		paths := q.pendingOrder
		q.pendingOrder = nil
		q.pendingSet = nil
		evicts := q.evictOrder
		q.evictOrder = nil
		q.evictSet = nil
		targetSeq := q.enqueuedSeq
		hasWork := isFull || len(paths) > 0 || len(evicts) > 0
		if !hasWork {
			if q.processedSeq < targetSeq {
				q.processedSeq = targetSeq
				q.wakeWaitersLocked()
			}
			q.mu.Unlock()
			select {
			case <-q.wakeCh:
				continue
			case <-q.stopCh:
				return
			}
		}
		q.mu.Unlock()

		// Execute kernel notifications outside q.mu so callers enqueuing new
		// paths never contend with kernel VFS round-trips.
		if isFull {
			q.m.invalidatePathSync("/")
		} else {
			for _, p := range paths {
				if q.isStopped() {
					return
				}
				q.m.invalidatePathSync(p)
			}
			for _, ev := range evicts {
				if q.isStopped() {
					return
				}
				q.m.notifyEntry(ev.parent, ev.name)
			}
		}

		q.mu.Lock()
		if targetSeq > q.processedSeq {
			q.processedSeq = targetSeq
		}
		q.wakeWaitersLocked()
		q.mu.Unlock()
	}
}

func (q *invalQueue) wakeWaitersLocked() {
	if len(q.waiters) == 0 {
		return
	}
	remaining := q.waiters[:0]
	for _, w := range q.waiters {
		if w.seq <= q.processedSeq {
			close(w.ch)
		} else {
			remaining = append(remaining, w)
		}
	}
	q.waiters = remaining
}

func (q *invalQueue) flush(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		select {
		case <-q.stoppedCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	waitSeq := q.enqueuedSeq
	if q.processedSeq >= waitSeq && !q.fullRoot && len(q.pendingOrder) == 0 && len(q.evictOrder) == 0 {
		q.mu.Unlock()
		return nil
	}
	ch := make(chan struct{})
	q.waiters = append(q.waiters, flushWaiter{seq: waitSeq, ch: ch})
	q.signalLocked()
	q.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-q.stoppedCh:
		return nil
	case <-ctx.Done():
		q.mu.Lock()
		remaining := q.waiters[:0]
		for _, w := range q.waiters {
			if w.ch != ch {
				remaining = append(remaining, w)
			}
		}
		q.waiters = remaining
		q.mu.Unlock()
		return ctx.Err()
	}
}

func (q *invalQueue) stop() {
	q.stopOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		q.mu.Unlock()
		close(q.stopCh)
	})
	<-q.stoppedCh
}

func (m *Mounted) ensureInvalidator() *invalQueue {
	m.invalMu.Lock()
	defer m.invalMu.Unlock()
	if m.stopped {
		return nil
	}
	if m.inval == nil {
		m.inval = newInvalQueue(m, m.invalLimit)
	}
	return m.inval
}

func (m *Mounted) stopInvalidator() {
	if m == nil {
		return
	}
	m.invalMu.Lock()
	m.stopped = true
	q := m.inval
	m.invalMu.Unlock()
	if q != nil {
		q.stop()
	}
}

// Invalidate schedules kernel cache invalidation for p (and, for a directory,
// everything under it). It bumps path generations immediately and dispatches
// NotifyEntry / NotifyContent asynchronously so callers never block or deadlock
// on kernel VFS locks.
func (m *Mounted) Invalidate(p string) {
	if m == nil || m.root == nil {
		return
	}
	norm := normalizeInvalPath(p)
	if m.m != nil {
		m.m.bumpSubtreeGen(norm)
	}
	if q := m.ensureInvalidator(); q != nil {
		q.enqueuePaths(norm)
	}
}

// InvalidatePaths schedules kernel cache invalidation for many paths at once:
// after a sync, rebase, or switch moved the layers under the kernel.
func (m *Mounted) InvalidatePaths(paths []string) {
	if m == nil || m.root == nil || len(paths) == 0 {
		return
	}
	if m.m != nil {
		for _, p := range paths {
			m.m.bumpSubtreeGen(normalizeInvalPath(p))
		}
	}
	if q := m.ensureInvalidator(); q != nil {
		q.enqueuePaths(paths...)
	}
}

// FlushInvalidations blocks until all invalidations enqueued before the call
// have been delivered to the kernel, or until ctx expires or the mount exits.
func (m *Mounted) FlushInvalidations(ctx context.Context) error {
	if m == nil || m.root == nil {
		return nil
	}
	m.invalMu.Lock()
	q := m.inval
	m.invalMu.Unlock()
	if q == nil {
		return nil
	}
	return q.flush(ctx)
}

func (m *Mounted) invalidatePathSync(p string) {
	if m == nil || m.root == nil {
		return
	}
	root := m.root.EmbeddedInode()
	parent := root
	trimmed := strings.Trim(p, "/")
	if trimmed == "" {
		m.invalidateChildren(root, root)
		m.notifyContent(root)
		return
	}
	parts := strings.Split(trimmed, "/")
	for i, name := range parts {
		child := parent.GetChild(name)
		if i == len(parts)-1 {
			m.invalidateEntry(parent, name, child, root)
			// Invalidate parent directory content cache (FOPEN_CACHE_DIR) so
			// newly created or removed entries appear immediately on Linux.
			m.notifyContent(parent)
			return
		}
		if child == nil {
			// Evict any negative dentry cached for this missing ancestor and
			// refresh its parent directory listing cache.
			m.notifyEntry(parent, name)
			m.notifyContent(parent)
			return
		}
		parent = child
	}
}

func (m *Mounted) invalidateEntry(parent *gofs.Inode, name string, child *gofs.Inode, root *gofs.Inode) {
	if child != nil {
		m.invalidateChildren(child, root)
	}
	m.notifyEntry(parent, name)
	if child != nil {
		m.notifyContent(child)
	}
}

func (m *Mounted) invalidateChildren(dir *gofs.Inode, root *gofs.Inode) {
	if dir == nil {
		return
	}
	for name, child := range dir.Children() {
		if dir == root && name == gsName {
			continue
		}
		m.invalidateEntry(dir, name, child, root)
	}
}

func (m *Mounted) notifyEntry(parent *gofs.Inode, name string) {
	if m.onNotifyEntry != nil {
		m.onNotifyEntry(parent, name)
		return
	}
	_ = parent.NotifyEntry(name)
}

func (m *Mounted) notifyContent(child *gofs.Inode) {
	if m.onNotifyContent != nil {
		m.onNotifyContent(child)
		return
	}
	_ = child.NotifyContent(0, 0)
}
