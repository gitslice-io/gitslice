//go:build linux || darwin

package fusefs

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"
)

// DefaultMaxTrackedPIDs bounds the number of caller PIDs kept in an
// AccessTracker before evicting the least-recently-seen PID.
const DefaultMaxTrackedPIDs = 256

type callerPIDKey struct{}

// WithCallerPID returns a derived context carrying pid as the FUSE caller PID.
func WithCallerPID(ctx context.Context, pid uint32) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, callerPIDKey{}, pid)
}

// CallerPID extracts the FUSE caller PID from ctx, checking WithCallerPID first
// and falling back to go-fuse's fuse.FromContext. Returns 0 when unavailable.
func CallerPID(ctx context.Context) uint32 {
	if ctx == nil {
		return 0
	}
	if pid, ok := ctx.Value(callerPIDKey{}).(uint32); ok {
		return pid
	}
	if caller, ok := fuse.FromContext(ctx); ok && caller != nil {
		return caller.Pid
	}
	return 0
}

// ProcessStat summarizes FUSE operations attributed to a single caller PID.
type ProcessStat struct {
	PID      uint32    `json:"pid"`
	Opens    int64     `json:"opens"`
	Fetches  int64     `json:"fetches"`
	Reads    int64     `json:"reads"`
	Writes   int64     `json:"writes"`
	Lookups  int64     `json:"lookups"`
	Errors   int64     `json:"errors"`
	LastPath string    `json:"last_path,omitempty"`
	LastSeen time.Time `json:"last_seen"`
}

type pidEntry struct {
	pid          uint32
	opens        atomic.Int64
	fetches      atomic.Int64
	reads        atomic.Int64
	writes       atomic.Int64
	lookups      atomic.Int64
	errors       atomic.Int64
	lastSeenNano atomic.Int64
	lastPath     atomic.Pointer[string]
}

type accessOp int

const (
	accessOpOpen accessOp = iota
	accessOpFetch
	accessOpRead
	accessOpWrite
	accessOpLookup
	accessOpError
)

// AccessTracker records lock-light per-PID FUSE statistics in a bounded LRU
// table. Steady-state updates for known PIDs take only a shared read lock and
// atomic updates.
type AccessTracker struct {
	maxPIDs int

	mu      sync.RWMutex
	entries map[uint32]*pidEntry
}

// NewAccessTracker constructs an AccessTracker retaining at most maxPIDs
// distinct caller PIDs (defaulting to DefaultMaxTrackedPIDs when maxPIDs <= 0).
func NewAccessTracker(maxPIDs int) *AccessTracker {
	if maxPIDs <= 0 {
		maxPIDs = DefaultMaxTrackedPIDs
	}
	return &AccessTracker{
		maxPIDs: maxPIDs,
		entries: make(map[uint32]*pidEntry, min(maxPIDs, 32)),
	}
}

func (t *AccessTracker) RecordOpen(pid uint32, p string)   { t.record(pid, p, accessOpOpen) }
func (t *AccessTracker) RecordFetch(pid uint32, p string)  { t.record(pid, p, accessOpFetch) }
func (t *AccessTracker) RecordRead(pid uint32, p string)   { t.record(pid, p, accessOpRead) }
func (t *AccessTracker) RecordWrite(pid uint32, p string)  { t.record(pid, p, accessOpWrite) }
func (t *AccessTracker) RecordLookup(pid uint32, p string) { t.record(pid, p, accessOpLookup) }
func (t *AccessTracker) RecordError(pid uint32, p string)  { t.record(pid, p, accessOpError) }

func (t *AccessTracker) record(pid uint32, p string, op accessOp) {
	if t == nil {
		return
	}
	now := time.Now().UnixNano()

	// Fast path: existing PID takes only RLock + lock-free atomic updates.
	t.mu.RLock()
	entry, ok := t.entries[pid]
	if ok {
		entry.update(op, p, now)
		t.mu.RUnlock()
		return
	}
	t.mu.RUnlock()

	// Slow path: insert new PID, evicting the least-recently-seen entry when full.
	t.mu.Lock()
	if entry, ok = t.entries[pid]; !ok {
		if len(t.entries) >= t.maxPIDs {
			t.evictLRULocked()
		}
		entry = &pidEntry{pid: pid}
		t.entries[pid] = entry
	}
	entry.update(op, p, now)
	t.mu.Unlock()
}

func (e *pidEntry) update(op accessOp, p string, nowNano int64) {
	switch op {
	case accessOpOpen:
		e.opens.Add(1)
	case accessOpFetch:
		e.fetches.Add(1)
	case accessOpRead:
		e.reads.Add(1)
	case accessOpWrite:
		e.writes.Add(1)
	case accessOpLookup:
		e.lookups.Add(1)
	case accessOpError:
		e.errors.Add(1)
	}
	e.lastSeenNano.Store(nowNano)
	if p != "" {
		pCopy := p
		e.lastPath.Store(&pCopy)
	}
}

func (t *AccessTracker) evictLRULocked() {
	var (
		victimPID  uint32
		victimSeen int64
		hasVictim  bool
	)
	for pid, e := range t.entries {
		seen := e.lastSeenNano.Load()
		if !hasVictim || seen < victimSeen || (seen == victimSeen && pid < victimPID) {
			victimPID = pid
			victimSeen = seen
			hasVictim = true
		}
	}
	if hasVictim {
		delete(t.entries, victimPID)
	}
}

// Snapshot returns a copy of all tracked per-PID stats sorted by most recently
// seen first (tie-broken by PID ascending).
func (t *AccessTracker) Snapshot() []ProcessStat {
	if t == nil {
		return nil
	}
	t.mu.RLock()
	out := make([]ProcessStat, 0, len(t.entries))
	for _, e := range t.entries {
		var lastPath string
		if p := e.lastPath.Load(); p != nil {
			lastPath = *p
		}
		var lastSeen time.Time
		if ns := e.lastSeenNano.Load(); ns > 0 {
			lastSeen = time.Unix(0, ns)
		}
		out = append(out, ProcessStat{
			PID:      e.pid,
			Opens:    e.opens.Load(),
			Fetches:  e.fetches.Load(),
			Reads:    e.reads.Load(),
			Writes:   e.writes.Load(),
			Lookups:  e.lookups.Load(),
			Errors:   e.errors.Load(),
			LastPath: lastPath,
			LastSeen: lastSeen,
		})
	}
	t.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastSeen.Equal(out[j].LastSeen) {
			return out[i].LastSeen.After(out[j].LastSeen)
		}
		return out[i].PID < out[j].PID
	})
	return out
}

// InFlightRequest describes a FUSE operation currently executing.
type InFlightRequest struct {
	ID        uint64        `json:"id"`
	Op        string        `json:"op"`
	Path      string        `json:"path"`
	PID       uint32        `json:"pid"`
	StartedAt time.Time     `json:"started_at"`
	Elapsed   time.Duration `json:"elapsed"`
}

type inflightEntry struct {
	id        uint64
	op        string
	path      string
	pid       uint32
	startedAt time.Time
	warned    bool
}

type inflightTracker struct {
	nextID    atomic.Uint64
	threshold time.Duration
	onSlow    func(InFlightRequest)

	mu     sync.Mutex
	active map[uint64]*inflightEntry

	stopCh    chan struct{}
	stoppedCh chan struct{}
	stopOnce  sync.Once
}

func newInflightTracker(threshold time.Duration, onSlow func(InFlightRequest)) *inflightTracker {
	t := &inflightTracker{
		threshold: threshold,
		onSlow:    onSlow,
		active:    make(map[uint64]*inflightEntry, 16),
	}
	if threshold > 0 && onSlow != nil {
		t.stopCh = make(chan struct{})
		t.stoppedCh = make(chan struct{})
		go t.watchdog()
	}
	return t
}

func (t *inflightTracker) begin(ctx context.Context, op, p string) func() {
	if t == nil {
		return func() {}
	}
	id := t.nextID.Add(1)
	entry := &inflightEntry{
		id:        id,
		op:        op,
		path:      p,
		pid:       CallerPID(ctx),
		startedAt: time.Now(),
	}
	t.mu.Lock()
	t.active[id] = entry
	t.mu.Unlock()

	return func() {
		var slowReq *InFlightRequest
		t.mu.Lock()
		e, ok := t.active[id]
		if ok {
			delete(t.active, id)
			if t.threshold > 0 && t.onSlow != nil && !e.warned {
				elapsed := time.Since(e.startedAt)
				if elapsed >= t.threshold {
					e.warned = true
					slowReq = &InFlightRequest{
						ID:        e.id,
						Op:        e.op,
						Path:      e.path,
						PID:       e.pid,
						StartedAt: e.startedAt,
						Elapsed:   elapsed,
					}
				}
			}
		}
		t.mu.Unlock()
		if slowReq != nil {
			t.onSlow(*slowReq)
		}
	}
}

func (t *inflightTracker) watchdog() {
	defer close(t.stoppedCh)
	interval := t.threshold / 2
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}
	if interval > time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case now := <-ticker.C:
			var stalled []InFlightRequest
			t.mu.Lock()
			for _, e := range t.active {
				if e.warned {
					continue
				}
				elapsed := now.Sub(e.startedAt)
				if elapsed >= t.threshold {
					e.warned = true
					stalled = append(stalled, InFlightRequest{
						ID:        e.id,
						Op:        e.op,
						Path:      e.path,
						PID:       e.pid,
						StartedAt: e.startedAt,
						Elapsed:   elapsed,
					})
				}
			}
			t.mu.Unlock()
			for _, req := range stalled {
				t.onSlow(req)
			}
		}
	}
}

func (t *inflightTracker) snapshot() []InFlightRequest {
	if t == nil {
		return nil
	}
	now := time.Now()
	t.mu.Lock()
	out := make([]InFlightRequest, 0, len(t.active))
	for _, e := range t.active {
		out = append(out, InFlightRequest{
			ID:        e.id,
			Op:        e.op,
			Path:      e.path,
			PID:       e.pid,
			StartedAt: e.startedAt,
			Elapsed:   now.Sub(e.startedAt),
		})
	}
	t.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (t *inflightTracker) stop() {
	if t == nil || t.stopCh == nil {
		return
	}
	t.stopOnce.Do(func() {
		close(t.stopCh)
	})
	<-t.stoppedCh
}

// ProcessStats returns per-PID FUSE operation statistics for this mount.
func (m *Mounted) ProcessStats() []ProcessStat {
	if m == nil || m.m == nil || m.m.access == nil {
		return nil
	}
	return m.m.access.Snapshot()
}

// InFlightRequests returns the currently executing FUSE operations sorted from
// oldest (longest running) to newest.
func (m *Mounted) InFlightRequests() []InFlightRequest {
	if m == nil || m.m == nil || m.m.inflight == nil {
		return nil
	}
	return m.m.inflight.snapshot()
}
