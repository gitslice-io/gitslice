package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// maxLeaseKeyBytes stays safely below MySQL's VARCHAR(255) limit on
	// worker_leases.(name, owner).
	maxLeaseKeyBytes = 240

	leaseRetryBaseDelay = 20 * time.Millisecond
	leaseRetryMaxDelay  = 200 * time.Millisecond
	minLeaseRenewEvery  = 50 * time.Millisecond
	leaseReleaseTimeout = 3 * time.Second

	// DefaultRefLeasePoolMaxHeld caps warm per-ref DrainLeases retained across
	// active drain waves.
	DefaultRefLeasePoolMaxHeld = 128
	// DefaultRefLeasePoolIdleGrace keeps recently-active per-ref leases warm
	// while other refs drain so rotating waves do not thrash worker_leases.
	DefaultRefLeasePoolIdleGrace = 3 * time.Second
)

// LeaseCoordinator serializes periodic singleton background work (such as blame
// warming, check recovery, event pruning, and backfill sweeps) across multiple
// server replicas using short-lived storage leases. Unlike session-level
// advisory locks, lease rows work safely behind transaction-mode connection
// poolers and never hold an open DB transaction during object-store I/O.
type LeaseCoordinator interface {
	// TryAcquireLease claims name for owner for ttl if no active lease is held
	// by another owner. Returns true when acquired.
	TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error)
	// ReleaseLease frees name if it is still owned by owner.
	ReleaseLease(ctx context.Context, name, owner string) error
}

// FormatLeaseName builds a canonical "prefix:key" lease identifier bounded to
// maxLeaseKeyBytes so it fits safely in MySQL/TiDB VARCHAR(255) columns.
func FormatLeaseName(prefix, key string) string {
	prefix = strings.TrimSpace(prefix)
	key = strings.TrimSpace(key)
	raw := prefix + ":" + key
	if len(raw) <= maxLeaseKeyBytes {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	suffix := ":" + hex.EncodeToString(sum[:8])
	keep := maxLeaseKeyBytes - len(suffix)
	if keep < 0 {
		keep = 0
	}
	return raw[:keep] + suffix
}

// FormatLeaseOwner builds a bounded owner identifier for worker_leases.owner.
func FormatLeaseOwner(base, suffix string) string {
	base = strings.TrimSpace(base)
	suffix = strings.TrimSpace(suffix)
	var raw string
	switch {
	case base == "" && suffix == "":
		return "default"
	case base == "":
		raw = suffix
	case suffix == "":
		raw = base
	default:
		raw = base + ":" + suffix
	}
	if len(raw) <= maxLeaseKeyBytes {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	tail := ":" + hex.EncodeToString(sum[:8])
	keep := maxLeaseKeyBytes - len(tail)
	if keep < 0 {
		keep = 0
	}
	return raw[:keep] + tail
}

// PublisherLeaseName returns the per-ref publisher leader lease name.
func PublisherLeaseName(targetRef string) string {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		targetRef = DefaultTargetRef
	}
	return FormatLeaseName("publisher", targetRef)
}

// OutboxLeaseName returns the outbox leader lease name ("outbox:global" when
// targetRef is empty).
func OutboxLeaseName(targetRef string) string {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		targetRef = "global"
	}
	return FormatLeaseName("outbox", targetRef)
}

// MergeTargetLeaseName returns the distributed merge-on-submit lease name for
// a slice and target ref.
func MergeTargetLeaseName(sliceID, targetRef string) string {
	targetRef = strings.TrimSpace(targetRef)
	if targetRef == "" {
		targetRef = DefaultTargetRef
	}
	return FormatLeaseName("merge_target", strings.TrimSpace(sliceID)+":"+targetRef)
}

// GitCoverLeaseName returns the distributed gitcompat cover / mirror lease name
// for a slice.
func GitCoverLeaseName(sliceID string) string {
	return FormatLeaseName("gitcover", strings.TrimSpace(sliceID))
}

// SearchShardLeaseName returns the distributed searchshard compaction and
// manifest pointer lease name for a scope ("searchshard:global" when empty).
func SearchShardLeaseName(scope string) string {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "global"
	}
	return FormatLeaseName("searchshard", scope)
}

// DaemonConnLeaseName returns the distributed active-connection lease name for
// an agent daemon.
func DaemonConnLeaseName(daemonID string) string {
	return FormatLeaseName("daemon_conn", strings.TrimSpace(daemonID))
}

// WithLease runs fn only when coord is nil or grants a lease on name for owner.
// It returns true if fn ran.
func WithLease(ctx context.Context, coord LeaseCoordinator, name, owner string, ttl time.Duration, fn func(context.Context)) bool {
	if coord == nil {
		fn(ctx)
		return true
	}
	if owner == "" {
		owner = "default"
	}
	acquired, err := coord.TryAcquireLease(ctx, name, owner, ttl)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("worker lease acquire failed", "lease", name, "owner", owner, "error", err)
		}
		return false
	}
	if !acquired {
		return false
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseReleaseTimeout)
		defer cancel()
		if err := coord.ReleaseLease(relCtx, name, owner); err != nil {
			slog.Warn("worker lease release failed", "lease", name, "owner", owner, "error", err)
		}
	}()
	fn(ctx)
	return true
}

// AcquireLeaseWithRetry attempts to acquire name for owner with ttl, retrying
// with bounded jittered backoff until acquired, ctx is done, or maxWait
// elapses. When acquired is true, callers must invoke the returned release
// function (idempotent) to free the lease. When coord is nil, returns a no-op
// release and acquired=true immediately.
func AcquireLeaseWithRetry(ctx context.Context, coord LeaseCoordinator, name, owner string, ttl, maxWait time.Duration) (release func(), acquired bool, err error) {
	if coord == nil {
		return func() {}, true, nil
	}
	if strings.TrimSpace(owner) == "" {
		owner = "default"
	}
	var deadline time.Time
	if maxWait > 0 {
		deadline = time.Now().Add(maxWait)
	}
	delay := leaseRetryBaseDelay
	for {
		ok, acqErr := coord.TryAcquireLease(ctx, name, owner, ttl)
		if acqErr != nil {
			return nil, false, acqErr
		}
		if ok {
			var once sync.Once
			rel := func() {
				once.Do(func() {
					relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseReleaseTimeout)
					defer cancel()
					if relErr := coord.ReleaseLease(relCtx, name, owner); relErr != nil {
						slog.Warn("worker lease release failed", "lease", name, "owner", owner, "error", relErr)
					}
				})
			}
			return rel, true, nil
		}
		if maxWait <= 0 {
			return nil, false, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, false, nil
		}
		wait := jitterDuration(delay)
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ctx.Err()
		case <-timer.C:
		}
		delay *= 2
		if delay > leaseRetryMaxDelay {
			delay = leaseRetryMaxDelay
		}
	}
}

func jitterDuration(base time.Duration) time.Duration {
	if base <= 1 {
		return base
	}
	// Uniform in [0.75*base, 1.25*base].
	half := base / 2
	return (base - half/2) + time.Duration(rand.Int64N(int64(half)+1))
}

// KeepLeaseAlive renews an already-acquired lease for the duration of an active
// operation. Callers MUST invoke stop() before calling ReleaseLease: stop()
// cancels the renewal loop and waits for any in-flight renewal call to return
// so a renewal can never re-acquire a lease after release.
//
// Because KeepLeaseAlive is strictly scoped to an active request or gate-woken
// step, no background timer ever runs while the server is idle.
func KeepLeaseAlive(ctx context.Context, coord LeaseCoordinator, name, owner string, ttl time.Duration) (stop func()) {
	if coord == nil || ttl <= 0 {
		return func() {}
	}
	if strings.TrimSpace(owner) == "" {
		owner = "default"
	}
	interval := ttl / 2
	if interval < minLeaseRenewEvery {
		interval = minLeaseRenewEvery
	}
	renewCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if _, err := coord.TryAcquireLease(renewCtx, name, owner, ttl); err != nil && renewCtx.Err() == nil {
					slog.Warn("worker lease renewal failed", "lease", name, "owner", owner, "error", err)
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

// DrainLease manages a short-TTL leader lease for a gate-woken background drain
// loop (such as the publisher or outbox indexworker). It acquires the lease
// only when woken to run a step, skips cleanly when another replica holds the
// lease, keeps the lease alive during long batches, and explicitly releases the
// lease as soon as the queue drains empty, on error, when the gate is no longer
// awake, or on shutdown.
type DrainLease struct {
	mu         sync.Mutex
	coord      LeaseCoordinator
	name       string
	owner      string
	ttl        time.Duration
	shouldHold func() bool
	held       bool
	renewedAt  time.Time
}

// NewDrainLease constructs a DrainLease. A nil coord disables leasing.
func NewDrainLease(coord LeaseCoordinator, name, owner string, ttl time.Duration, shouldHold func() bool) *DrainLease {
	d := &DrainLease{}
	d.Configure(coord, name, owner, ttl, shouldHold)
	return d
}

// Configure updates the lease settings safely (e.g., before Worker.Run starts).
func (d *DrainLease) Configure(coord LeaseCoordinator, name, owner string, ttl time.Duration, shouldHold func() bool) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.coord = coord
	d.name = strings.TrimSpace(name)
	d.owner = FormatLeaseOwner(owner, "")
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	d.ttl = ttl
	d.shouldHold = shouldHold
	d.held = false
	d.renewedAt = time.Time{}
}

// Enabled reports whether a LeaseCoordinator is configured.
func (d *DrainLease) Enabled() bool {
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.coord != nil
}

// RunStep acquires or renews the drain lease, runs optional beforeWork (e.g.
// leader-only queue depth sampling) and work, and releases the lease when work
// drains empty (processed == 0), errors, ctx cancels, or shouldHold() returns
// false.
func (d *DrainLease) RunStep(ctx context.Context, beforeWork func(context.Context), work func(context.Context) (int, error)) (int, error) {
	if d == nil {
		if beforeWork != nil {
			beforeWork(ctx)
		}
		return work(ctx)
	}
	d.mu.Lock()
	coord := d.coord
	name := d.name
	owner := d.owner
	ttl := d.ttl
	shouldHold := d.shouldHold
	held := d.held
	renewedAt := d.renewedAt
	d.mu.Unlock()

	if coord == nil {
		if beforeWork != nil {
			beforeWork(ctx)
		}
		return work(ctx)
	}

	if !held || time.Since(renewedAt) >= ttl/3 {
		acquired, err := coord.TryAcquireLease(ctx, name, owner, ttl)
		if err != nil {
			if held {
				d.Release(ctx)
			}
			return 0, err
		}
		if !acquired {
			d.mu.Lock()
			d.held = false
			d.renewedAt = time.Time{}
			d.mu.Unlock()
			return 0, nil
		}
		d.mu.Lock()
		d.held = true
		d.renewedAt = time.Now()
		d.mu.Unlock()
	}

	stopRenew := KeepLeaseAlive(ctx, coord, name, owner, ttl)
	if beforeWork != nil {
		beforeWork(ctx)
	}
	processed, err := work(ctx)
	stopRenew()

	if err != nil || processed == 0 || ctx.Err() != nil || (shouldHold != nil && !shouldHold()) {
		d.Release(ctx)
	}
	return processed, err
}

// Release frees the lease immediately if currently held by this DrainLease.
func (d *DrainLease) Release(ctx context.Context) {
	if d == nil {
		return
	}
	d.mu.Lock()
	if !d.held || d.coord == nil {
		d.mu.Unlock()
		return
	}
	d.held = false
	d.renewedAt = time.Time{}
	coord := d.coord
	name := d.name
	owner := d.owner
	d.mu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), leaseReleaseTimeout)
	defer cancel()
	if err := coord.ReleaseLease(relCtx, name, owner); err != nil {
		slog.Warn("worker lease release failed", "lease", name, "owner", owner, "error", err)
	}
}

type refLeaseEntry struct {
	lease      *DrainLease
	lastActive time.Time
}

// RefLeasePool manages a bounded warm pool of per-ref DrainLeases for
// multi-ref background drain loops (such as the publisher and outbox
// indexworker).
//
// While active refs are draining, recently-active ref leases stay warm for up
// to idleGrace and bounded by maxHeld (evicting LRU inactive leases first),
// avoiding per-tick worker_leases DELETE+UPSERT thrashing across rotating
// waves. Whenever activeRefs is empty, shouldHold() returns false, or
// ReleaseAll is called, ALL held leases are released immediately so
// Idle-When-Unused guarantees zero held leases and zero DB polling when idle.
type RefLeasePool struct {
	mu          sync.Mutex
	coord       LeaseCoordinator
	leaseNameFn func(ref string) string
	owner       string
	ttl         time.Duration
	shouldHold  func() bool
	maxHeld     int
	idleGrace   time.Duration
	nowFn       func() time.Time
	entries     map[string]*refLeaseEntry
}

// NewRefLeasePool constructs a RefLeasePool. Non-positive ttl, maxHeld, or
// idleGrace values fall back to safe defaults (15s, 128, 3s). A nil coord
// disables leasing (Get returns nil DrainLeases, which run work directly).
func NewRefLeasePool(
	coord LeaseCoordinator,
	leaseNameFn func(ref string) string,
	owner string,
	ttl time.Duration,
	shouldHold func() bool,
	maxHeld int,
	idleGrace time.Duration,
) *RefLeasePool {
	if maxHeld <= 0 {
		maxHeld = DefaultRefLeasePoolMaxHeld
	}
	if idleGrace <= 0 {
		idleGrace = DefaultRefLeasePoolIdleGrace
	}
	p := &RefLeasePool{
		maxHeld:   maxHeld,
		idleGrace: idleGrace,
		nowFn:     time.Now,
		entries:   map[string]*refLeaseEntry{},
	}
	p.Configure(context.Background(), coord, leaseNameFn, owner, ttl, shouldHold)
	return p
}

// Configure updates coordinator/owner/naming settings, releasing any previously
// held leases cleanly outside the pool lock.
func (p *RefLeasePool) Configure(
	ctx context.Context,
	coord LeaseCoordinator,
	leaseNameFn func(ref string) string,
	owner string,
	ttl time.Duration,
	shouldHold func() bool,
) {
	if p == nil {
		return
	}
	if ttl <= 0 {
		ttl = 15 * time.Second
	}
	if leaseNameFn == nil {
		leaseNameFn = func(ref string) string { return FormatLeaseName("ref", ref) }
	}
	p.mu.Lock()
	var toRelease []*DrainLease
	for ref, e := range p.entries {
		toRelease = append(toRelease, e.lease)
		delete(p.entries, ref)
	}
	p.coord = coord
	p.leaseNameFn = leaseNameFn
	p.owner = owner
	p.ttl = ttl
	p.shouldHold = shouldHold
	p.mu.Unlock()

	for _, d := range toRelease {
		d.Release(ctx)
	}
}

// SetClock overrides the clock used for idleGrace/LRU tracking (intended for tests).
func (p *RefLeasePool) SetClock(nowFn func() time.Time) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if nowFn == nil {
		p.nowFn = time.Now
	} else {
		p.nowFn = nowFn
	}
	p.mu.Unlock()
}

// Enabled reports whether a LeaseCoordinator is configured.
func (p *RefLeasePool) Enabled() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.coord != nil
}

// HeldCount returns the number of ref leases currently tracked in the pool.
func (p *RefLeasePool) HeldCount() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.entries)
}

func (p *RefLeasePool) nowLocked() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

// SyncActive touches activeRefs as active now, keeps recently-active inactive
// leases warm up to idleGrace and maxHeld (evicting LRU inactive entries first),
// and immediately releases ALL leases when activeRefs is empty or shouldHold()
// returns false.
func (p *RefLeasePool) SyncActive(ctx context.Context, activeRefs []string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.coord == nil {
		p.mu.Unlock()
		return
	}
	if len(activeRefs) == 0 || (p.shouldHold != nil && !p.shouldHold()) {
		var toRelease []*DrainLease
		for ref, e := range p.entries {
			toRelease = append(toRelease, e.lease)
			delete(p.entries, ref)
		}
		p.mu.Unlock()
		for _, d := range toRelease {
			d.Release(ctx)
		}
		return
	}

	now := p.nowLocked()
	activeSet := make(map[string]struct{}, len(activeRefs))
	for _, ref := range activeRefs {
		activeSet[ref] = struct{}{}
		if e, ok := p.entries[ref]; ok {
			e.lastActive = now
			continue
		}
		p.entries[ref] = &refLeaseEntry{
			lease:      NewDrainLease(p.coord, p.leaseNameFn(ref), p.owner, p.ttl, p.shouldHold),
			lastActive: now,
		}
	}

	var toRelease []*DrainLease
	for ref, e := range p.entries {
		if _, isActive := activeSet[ref]; isActive {
			continue
		}
		if now.Sub(e.lastActive) >= p.idleGrace {
			toRelease = append(toRelease, e.lease)
			delete(p.entries, ref)
		}
	}

	if len(p.entries) > p.maxHeld {
		type candidate struct {
			ref        string
			lastActive time.Time
		}
		inactive := make([]candidate, 0, len(p.entries))
		for ref, e := range p.entries {
			if _, isActive := activeSet[ref]; isActive {
				continue
			}
			inactive = append(inactive, candidate{ref: ref, lastActive: e.lastActive})
		}
		sort.Slice(inactive, func(i, j int) bool {
			if !inactive[i].lastActive.Equal(inactive[j].lastActive) {
				return inactive[i].lastActive.Before(inactive[j].lastActive)
			}
			return inactive[i].ref < inactive[j].ref
		})
		excess := len(p.entries) - p.maxHeld
		if excess > len(inactive) {
			excess = len(inactive)
		}
		for i := 0; i < excess; i++ {
			ref := inactive[i].ref
			if e, ok := p.entries[ref]; ok {
				toRelease = append(toRelease, e.lease)
				delete(p.entries, ref)
			}
		}
	}
	p.mu.Unlock()

	for _, d := range toRelease {
		d.Release(ctx)
	}
}

// Get returns the pooled DrainLease for ref (creating and touching it if
// needed), or nil when leasing is disabled.
func (p *RefLeasePool) Get(ref string) *DrainLease {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.coord == nil {
		return nil
	}
	now := p.nowLocked()
	if e, ok := p.entries[ref]; ok {
		e.lastActive = now
		return e.lease
	}
	d := NewDrainLease(p.coord, p.leaseNameFn(ref), p.owner, p.ttl, p.shouldHold)
	p.entries[ref] = &refLeaseEntry{lease: d, lastActive: now}
	return d
}

// Drop removes ref from the pool if it still points to d and ensures d is
// released (used when a step processed 0 items or lost a lease race).
func (p *RefLeasePool) Drop(ctx context.Context, ref string, d *DrainLease) {
	if p == nil || d == nil {
		return
	}
	p.mu.Lock()
	if e, ok := p.entries[ref]; ok && e.lease == d {
		delete(p.entries, ref)
	}
	p.mu.Unlock()
	d.Release(ctx)
}

// ReleaseAll immediately releases all held leases and empties the pool.
func (p *RefLeasePool) ReleaseAll(ctx context.Context) {
	if p == nil {
		return
	}
	p.mu.Lock()
	var toRelease []*DrainLease
	for ref, e := range p.entries {
		toRelease = append(toRelease, e.lease)
		delete(p.entries, ref)
	}
	p.mu.Unlock()
	for _, d := range toRelease {
		d.Release(ctx)
	}
}

// ReleaseIfIdle immediately releases all held leases when ctx is canceled or
// shouldHold() returns false (for example, if the activity gate became idle
// mid-step while inactive warm leases remained in the pool).
func (p *RefLeasePool) ReleaseIfIdle(ctx context.Context) {
	if p == nil {
		return
	}
	p.mu.Lock()
	shouldHold := p.shouldHold
	p.mu.Unlock()
	if (ctx != nil && ctx.Err() != nil) || (shouldHold != nil && !shouldHold()) {
		p.ReleaseAll(ctx)
	}
}
