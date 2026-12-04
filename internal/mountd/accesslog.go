package mountd

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	DefaultAccessTrackerMaxPIDs = 256
	DefaultProcessNameTTL       = 30 * time.Second
	maxProcessNameCacheEntries  = 512
)

// ProcessAccessStat summarizes filesystem and blob-fetch activity attributed
// to a single process ID on a lazy mount.
type ProcessAccessStat struct {
	PID          uint32    `json:"pid"`
	Process      string    `json:"process,omitempty"`
	Opens        int64     `json:"opens"`
	Fetches      int64     `json:"fetches"`
	CacheHits    int64     `json:"cache_hits"`
	FetchedBytes int64     `json:"fetched_bytes"`
	Reads        int64     `json:"reads,omitempty"`
	Writes       int64     `json:"writes,omitempty"`
	Lookups      int64     `json:"lookups,omitempty"`
	Errors       int64     `json:"errors"`
	LastPath     string    `json:"last_path,omitempty"`
	LastSeen     time.Time `json:"last_seen,omitempty"`
}

// InFlightOp describes a currently executing fetch or filesystem operation.
type InFlightOp struct {
	ID         uint64    `json:"id,omitempty"`
	PID        uint32    `json:"pid"`
	Process    string    `json:"process,omitempty"`
	Op         string    `json:"op"`
	Path       string    `json:"path"`
	StartedAt  time.Time `json:"started_at"`
	DurationMs int64     `json:"duration_ms"`
}

// ExternalProcessStatsProvider supplies additional per-PID filesystem stats
// (such as FUSE-layer opens, reads, writes, lookups, and in-flight requests)
// to be merged with Fetcher-level attribution in ProcessAccessTracker.
type ExternalProcessStatsProvider interface {
	ProcessAccessStats() []ProcessAccessStat
	InFlightOps() []InFlightOp
}

type pidAccessNode struct {
	stat ProcessAccessStat
	prev *pidAccessNode
	next *pidAccessNode
}

type cachedProcName struct {
	name      string
	expiresAt time.Time
}

// ProcessAccessTracker records bounded per-PID access counts and active
// in-flight operations, and resolves PIDs to process names with a TTL cache.
type ProcessAccessTracker struct {
	maxPIDs     int
	nameTTL     time.Duration
	resolveName func(pid uint32) string
	now         func() time.Time

	nextOpID atomic.Uint64

	mu       sync.Mutex
	byPID    map[uint32]*pidAccessNode
	head     *pidAccessNode // most recently used
	tail     *pidAccessNode // least recently used
	inFlight map[uint64]InFlightOp

	nameMu    sync.Mutex
	nameCache map[uint32]cachedProcName
}

// NewProcessAccessTracker creates a ProcessAccessTracker with default bounds
// and platform-native PID-to-process-name resolution.
func NewProcessAccessTracker() *ProcessAccessTracker {
	return &ProcessAccessTracker{
		maxPIDs:     DefaultAccessTrackerMaxPIDs,
		nameTTL:     DefaultProcessNameTTL,
		resolveName: resolveProcessName,
		now:         time.Now,
		byPID:       make(map[uint32]*pidAccessNode),
		inFlight:    make(map[uint64]InFlightOp),
		nameCache:   make(map[uint32]cachedProcName),
	}
}

func (t *ProcessAccessTracker) currentTime() time.Time {
	if t.now != nil {
		return t.now()
	}
	return time.Now()
}

func (t *ProcessAccessTracker) pidLimit() int {
	if t.maxPIDs > 0 {
		return t.maxPIDs
	}
	return DefaultAccessTrackerMaxPIDs
}

func (t *ProcessAccessTracker) ttl() time.Duration {
	if t.nameTTL > 0 {
		return t.nameTTL
	}
	return DefaultProcessNameTTL
}

func (t *ProcessAccessTracker) moveToFrontLocked(n *pidAccessNode) {
	if t.head == n {
		return
	}
	if n.prev != nil {
		n.prev.next = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	}
	if t.tail == n {
		t.tail = n.prev
	}
	n.prev = nil
	n.next = t.head
	if t.head != nil {
		t.head.prev = n
	} else {
		t.tail = n
	}
	t.head = n
}

func (t *ProcessAccessTracker) getOrCreateLocked(pid uint32) *pidAccessNode {
	if t.byPID == nil {
		t.byPID = make(map[uint32]*pidAccessNode)
	}
	if n, ok := t.byPID[pid]; ok {
		t.moveToFrontLocked(n)
		return n
	}
	limit := t.pidLimit()
	for len(t.byPID) >= limit && t.tail != nil {
		victim := t.tail
		delete(t.byPID, victim.stat.PID)
		t.tail = victim.prev
		if t.tail != nil {
			t.tail.next = nil
		} else {
			t.head = nil
		}
		victim.prev, victim.next = nil, nil
	}
	n := &pidAccessNode{stat: ProcessAccessStat{PID: pid}}
	t.byPID[pid] = n
	n.next = t.head
	if t.head != nil {
		t.head.prev = n
	} else {
		t.tail = n
	}
	t.head = n
	return n
}

// RecordCacheHit records a cache hit for pid accessing p.
func (t *ProcessAccessTracker) RecordCacheHit(pid uint32, p string) {
	if t == nil {
		return
	}
	now := t.currentTime()
	t.mu.Lock()
	n := t.getOrCreateLocked(pid)
	n.stat.Opens++
	n.stat.CacheHits++
	if p != "" {
		n.stat.LastPath = p
	}
	n.stat.LastSeen = now
	t.mu.Unlock()
}

// RecordFetch records an on-demand fetch for pid accessing p of size bytes.
func (t *ProcessAccessTracker) RecordFetch(pid uint32, p string, bytes int64) {
	if t == nil {
		return
	}
	now := t.currentTime()
	t.mu.Lock()
	n := t.getOrCreateLocked(pid)
	n.stat.Opens++
	n.stat.Fetches++
	if bytes > 0 {
		n.stat.FetchedBytes += bytes
	}
	if p != "" {
		n.stat.LastPath = p
	}
	n.stat.LastSeen = now
	t.mu.Unlock()
}

// RecordError records a failed fetch for pid accessing p.
func (t *ProcessAccessTracker) RecordError(pid uint32, p string) {
	if t == nil {
		return
	}
	now := t.currentTime()
	t.mu.Lock()
	n := t.getOrCreateLocked(pid)
	n.stat.Errors++
	if p != "" {
		n.stat.LastPath = p
	}
	n.stat.LastSeen = now
	t.mu.Unlock()
}

// BeginInFlight registers an active in-flight operation and returns its token
// for EndInFlight.
func (t *ProcessAccessTracker) BeginInFlight(pid uint32, op, p string) uint64 {
	if t == nil {
		return 0
	}
	id := t.nextOpID.Add(1)
	now := t.currentTime()
	t.mu.Lock()
	if t.inFlight == nil {
		t.inFlight = make(map[uint64]InFlightOp)
	}
	t.inFlight[id] = InFlightOp{
		ID:        id,
		PID:       pid,
		Op:        op,
		Path:      p,
		StartedAt: now,
	}
	t.mu.Unlock()
	return id
}

// EndInFlight removes a completed in-flight operation registered by BeginInFlight.
func (t *ProcessAccessTracker) EndInFlight(id uint64) {
	if t == nil || id == 0 {
		return
	}
	t.mu.Lock()
	delete(t.inFlight, id)
	t.mu.Unlock()
}

// ResolveProcessName resolves pid to a short process name using a TTL cache.
// PID 0 always returns "". The OS lookup runs without holding tracker locks.
func (t *ProcessAccessTracker) ResolveProcessName(pid uint32) string {
	if t == nil || pid == 0 {
		return ""
	}
	now := t.currentTime()
	t.nameMu.Lock()
	if cached, ok := t.nameCache[pid]; ok && now.Before(cached.expiresAt) {
		t.nameMu.Unlock()
		return cached.name
	}
	t.nameMu.Unlock()

	resolver := t.resolveName
	if resolver == nil {
		resolver = resolveProcessName
	}
	name := resolver(pid)

	t.nameMu.Lock()
	if t.nameCache == nil {
		t.nameCache = make(map[uint32]cachedProcName)
	}
	if len(t.nameCache) >= maxProcessNameCacheEntries {
		for k, v := range t.nameCache {
			if !now.Before(v.expiresAt) {
				delete(t.nameCache, k)
			}
		}
		if len(t.nameCache) >= maxProcessNameCacheEntries {
			// Clear the cache if still full to keep memory strictly bounded.
			t.nameCache = make(map[uint32]cachedProcName)
		}
	}
	t.nameCache[pid] = cachedProcName{
		name:      name,
		expiresAt: now.Add(t.ttl()),
	}
	t.nameMu.Unlock()
	return name
}

// Snapshot returns the current per-PID stats and active in-flight operations.
func (t *ProcessAccessTracker) Snapshot() ([]ProcessAccessStat, []InFlightOp) {
	return t.SnapshotMerged(nil, nil)
}

// SnapshotMerged returns per-PID stats and active in-flight operations merged
// with optional external filesystem-layer stats (e.g. from fusefs).
func (t *ProcessAccessTracker) SnapshotMerged(extraStats []ProcessAccessStat, extraInFlight []InFlightOp) ([]ProcessAccessStat, []InFlightOp) {
	if t == nil {
		return nil, nil
	}
	now := t.currentTime()

	t.mu.Lock()
	baseStats := make([]ProcessAccessStat, 0, len(t.byPID))
	for _, n := range t.byPID {
		baseStats = append(baseStats, n.stat)
	}
	inFlight := make([]InFlightOp, 0, len(t.inFlight)+len(extraInFlight))
	for _, op := range t.inFlight {
		inFlight = append(inFlight, op)
	}
	t.mu.Unlock()

	merged := MergeProcessStats(baseStats, extraStats)
	for i := range merged {
		if merged[i].Process == "" && merged[i].PID != 0 {
			merged[i].Process = t.ResolveProcessName(merged[i].PID)
		}
	}

	inFlight = append(inFlight, extraInFlight...)
	for i := range inFlight {
		if inFlight[i].Process == "" && inFlight[i].PID != 0 {
			inFlight[i].Process = t.ResolveProcessName(inFlight[i].PID)
		}
		if !inFlight[i].StartedAt.IsZero() {
			dur := now.Sub(inFlight[i].StartedAt).Milliseconds()
			if dur < 0 {
				dur = 0
			}
			inFlight[i].DurationMs = dur
		}
	}
	sort.Slice(inFlight, func(i, j int) bool {
		if !inFlight[i].StartedAt.Equal(inFlight[j].StartedAt) {
			return inFlight[i].StartedAt.Before(inFlight[j].StartedAt)
		}
		if inFlight[i].PID != inFlight[j].PID {
			return inFlight[i].PID < inFlight[j].PID
		}
		return inFlight[i].Path < inFlight[j].Path
	})

	return merged, inFlight
}

// MergeProcessStats combines fetcher-level stats with filesystem-layer stats
// by PID without double-counting overlapping open/fetch counters.
func MergeProcessStats(base, extra []ProcessAccessStat) []ProcessAccessStat {
	byPID := make(map[uint32]ProcessAccessStat, len(base)+len(extra))
	for _, s := range base {
		byPID[s.PID] = s
	}
	for _, s := range extra {
		cur, ok := byPID[s.PID]
		if !ok {
			byPID[s.PID] = s
			continue
		}
		if cur.Process == "" && s.Process != "" {
			cur.Process = s.Process
		}
		if s.Opens > cur.Opens {
			cur.Opens = s.Opens
		}
		if s.Fetches > cur.Fetches {
			cur.Fetches = s.Fetches
		}
		cur.CacheHits += s.CacheHits
		cur.FetchedBytes += s.FetchedBytes
		cur.Reads += s.Reads
		cur.Writes += s.Writes
		cur.Lookups += s.Lookups
		if s.Errors > cur.Errors {
			cur.Errors = s.Errors
		}
		if s.LastSeen.After(cur.LastSeen) || (cur.LastPath == "" && s.LastPath != "") {
			if s.LastPath != "" {
				cur.LastPath = s.LastPath
			}
			if s.LastSeen.After(cur.LastSeen) {
				cur.LastSeen = s.LastSeen
			}
		}
		byPID[s.PID] = cur
	}
	out := make([]ProcessAccessStat, 0, len(byPID))
	for _, s := range byPID {
		out = append(out, s)
	}
	SortProcessStats(out, "fetches")
	return out
}

// SortProcessStats sorts per-PID stats by the given metric ("fetches",
// "bytes", or "opens") descending, breaking ties deterministically.
func SortProcessStats(stats []ProcessAccessStat, sortBy string) {
	sort.Slice(stats, func(i, j int) bool {
		a, b := stats[i], stats[j]
		switch sortBy {
		case "bytes":
			if a.FetchedBytes != b.FetchedBytes {
				return a.FetchedBytes > b.FetchedBytes
			}
		case "opens":
			if a.Opens != b.Opens {
				return a.Opens > b.Opens
			}
		default: // "fetches"
			if a.Fetches != b.Fetches {
				return a.Fetches > b.Fetches
			}
		}
		if a.Fetches != b.Fetches {
			return a.Fetches > b.Fetches
		}
		if a.FetchedBytes != b.FetchedBytes {
			return a.FetchedBytes > b.FetchedBytes
		}
		if a.Opens != b.Opens {
			return a.Opens > b.Opens
		}
		if a.CacheHits != b.CacheHits {
			return a.CacheHits > b.CacheHits
		}
		return a.PID < b.PID
	})
}
