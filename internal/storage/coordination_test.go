package storage_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	"gitslice.io/gitslice/internal/storage/memory"
)

func TestLeaseNameAndOwnerBounds(t *testing.T) {
	if got := storage.PublisherLeaseName(""); got != "publisher:refs/global/main" {
		t.Fatalf("PublisherLeaseName(\"\") = %q", got)
	}
	if got := storage.OutboxLeaseName(""); got != "outbox:global" {
		t.Fatalf("OutboxLeaseName(\"\") = %q", got)
	}
	if got := storage.OutboxLeaseName("refs/accounts/acme/main"); got != "outbox:refs/accounts/acme/main" {
		t.Fatalf("OutboxLeaseName(ref) = %q", got)
	}
	if got := storage.MergeTargetLeaseName("slc_1", ""); got != "merge_target:slc_1:refs/global/main" {
		t.Fatalf("MergeTargetLeaseName = %q", got)
	}
	if got := storage.GitCoverLeaseName("slc_1"); got != "gitcover:slc_1" {
		t.Fatalf("GitCoverLeaseName = %q", got)
	}
	if got := storage.SearchShardLeaseName(""); got != "searchshard:global" {
		t.Fatalf("SearchShardLeaseName(\"\") = %q", got)
	}
	if got := storage.SearchShardLeaseName("acme"); got != "searchshard:acme" {
		t.Fatalf("SearchShardLeaseName(acme) = %q", got)
	}
	if got := storage.DaemonConnLeaseName("agent_1"); got != "daemon_conn:agent_1" {
		t.Fatalf("DaemonConnLeaseName = %q", got)
	}

	longA := storage.FormatLeaseName("publisher", strings.Repeat("a", 300))
	longB := storage.FormatLeaseName("publisher", strings.Repeat("a", 299)+"b")
	if len(longA) > 240 || len(longB) > 240 {
		t.Fatalf("long lease names exceed 240 bytes: %d, %d", len(longA), len(longB))
	}
	if longA == longB {
		t.Fatalf("distinct long keys collided: %q", longA)
	}

	longOwner := storage.FormatLeaseOwner(strings.Repeat("n", 200), strings.Repeat("s", 100))
	if len(longOwner) > 240 {
		t.Fatalf("long owner exceeds 240 bytes: %d", len(longOwner))
	}
}

func TestAcquireLeaseWithRetryAndKeepLeaseAlive(t *testing.T) {
	mem := memory.New()
	coord := mem.Coordinator
	ctx := context.Background()
	leaseName := storage.MergeTargetLeaseName("slc_1", storage.DefaultTargetRef)

	ok, err := coord.TryAcquireLease(ctx, leaseName, "pod-a", 5*time.Second)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(pod-a) = (%v, %v), want (true, nil)", ok, err)
	}

	// Short timeout returns (nil, false, nil) without error while held.
	rel, acquired, err := storage.AcquireLeaseWithRetry(ctx, coord, leaseName, "pod-b", 5*time.Second, 60*time.Millisecond)
	if err != nil || acquired || rel != nil {
		t.Fatalf("AcquireLeaseWithRetry while held = (relNil=%v, acquired=%v, err=%v), want (true, false, nil)", rel == nil, acquired, err)
	}

	// Releasing asynchronously unblocks a waiting acquirer.
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = coord.ReleaseLease(ctx, leaseName, "pod-a")
	}()
	relB, acquired, err := storage.AcquireLeaseWithRetry(ctx, coord, leaseName, "pod-b", 120*time.Millisecond, time.Second)
	if err != nil || !acquired || relB == nil {
		t.Fatalf("AcquireLeaseWithRetry after release = (relNil=%v, acquired=%v, err=%v), want acquired", relB == nil, acquired, err)
	}

	// KeepLeaseAlive renews the 120ms lease past its initial TTL so pod-c cannot steal it.
	stopRenew := storage.KeepLeaseAlive(ctx, coord, leaseName, "pod-b", 120*time.Millisecond)
	time.Sleep(180 * time.Millisecond)
	stolen, err := coord.TryAcquireLease(ctx, leaseName, "pod-c", time.Second)
	if err != nil || stolen {
		t.Fatalf("pod-c stole renewed lease: (%v, %v)", stolen, err)
	}
	stopRenew()
	relB()

	// After stopRenew() + relB(), pod-c acquires immediately.
	ok, err = coord.TryAcquireLease(ctx, leaseName, "pod-c", time.Second)
	if err != nil || !ok {
		t.Fatalf("pod-c acquire after release = (%v, %v), want (true, nil)", ok, err)
	}
	_ = coord.ReleaseLease(ctx, leaseName, "pod-c")
}

func TestDrainLeaseSkipsStandbyReleasesOnEmptyAndError(t *testing.T) {
	mem := memory.New()
	coord := mem.Coordinator
	ctx := context.Background()
	leaseName := storage.PublisherLeaseName(storage.DefaultTargetRef)

	awake := atomic.Bool{}
	awake.Store(true)
	leader := storage.NewDrainLease(coord, leaseName, "pod-a", 15*time.Second, awake.Load)
	standby := storage.NewDrainLease(coord, leaseName, "pod-b", 15*time.Second, awake.Load)

	// Pass 1: leader processes 2 items and keeps the lease while awake.
	leaderBefore := 0
	n, err := leader.RunStep(ctx, func(context.Context) { leaderBefore++ }, func(context.Context) (int, error) {
		return 2, nil
	})
	if err != nil || n != 2 || leaderBefore != 1 {
		t.Fatalf("leader pass 1 = (%d, %v, before=%d)", n, err, leaderBefore)
	}

	// While leader holds the lease, standby skips both beforeWork and work cleanly.
	standbyRan := false
	n, err = standby.RunStep(ctx, func(context.Context) { standbyRan = true }, func(context.Context) (int, error) {
		standbyRan = true
		return 1, nil
	})
	if err != nil || n != 0 || standbyRan {
		t.Fatalf("standby while leader holds lease = (%d, %v, ran=%v), want (0, nil, false)", n, err, standbyRan)
	}

	// Pass 2: leader drains empty (processed == 0) -> explicitly releases lease immediately.
	n, err = leader.RunStep(ctx, nil, func(context.Context) (int, error) { return 0, nil })
	if err != nil || n != 0 {
		t.Fatalf("leader empty pass = (%d, %v)", n, err)
	}

	// Standby acquires immediately after empty drain without waiting 15s TTL!
	standbyRan = false
	n, err = standby.RunStep(ctx, nil, func(context.Context) (int, error) {
		standbyRan = true
		return 0, errors.New("boom")
	})
	if err == nil || !standbyRan {
		t.Fatalf("standby after leader release = (%d, %v, ran=%v), want error and ran=true", n, err, standbyRan)
	}

	// Error also released standby's lease immediately so leader can re-acquire.
	ok, err := coord.TryAcquireLease(ctx, leaseName, "pod-a", time.Second)
	if err != nil || !ok {
		t.Fatalf("pod-a acquire after standby error = (%v, %v), want (true, nil)", ok, err)
	}
	_ = coord.ReleaseLease(ctx, leaseName, "pod-a")
}

type countingCoord struct {
	storage.LeaseCoordinator
	acquires atomic.Int32
	releases atomic.Int32
}

func (c *countingCoord) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	c.acquires.Add(1)
	return c.LeaseCoordinator.TryAcquireLease(ctx, name, owner, ttl)
}

func (c *countingCoord) ReleaseLease(ctx context.Context, name, owner string) error {
	c.releases.Add(1)
	return c.LeaseCoordinator.ReleaseLease(ctx, name, owner)
}

func TestDrainLeaseRenewsUnderSustainedFastLoad(t *testing.T) {
	mem := memory.New()
	coord := &countingCoord{LeaseCoordinator: mem.Coordinator}
	ctx := context.Background()
	leaseName := storage.PublisherLeaseName(storage.DefaultTargetRef)

	const ttl = 120 * time.Millisecond
	leader := storage.NewDrainLease(coord, leaseName, "pod-a", ttl, func() bool { return true })
	defer leader.Release(ctx)

	// Run 10 consecutive fast processed=1 steps (25ms each = 250ms > 2x TTL).
	// Each step is shorter than KeepLeaseAlive's interval (60ms), so renewal
	// MUST be driven by DrainLease's ttl/3 threshold without d.renewedAt masking it.
	for i := 0; i < 10; i++ {
		n, err := leader.RunStep(ctx, nil, func(context.Context) (int, error) {
			time.Sleep(25 * time.Millisecond)
			return 1, nil
		})
		if err != nil || n != 1 {
			t.Fatalf("step %d: RunStep = (%d, %v), want (1, nil)", i, n, err)
		}
		stolen, err := mem.Coordinator.TryAcquireLease(ctx, leaseName, "pod-standby", time.Second)
		if err != nil || stolen {
			t.Fatalf("step %d: standby stole lease during sustained load: (%v, %v)", i, stolen, err)
		}
	}
	if got := coord.acquires.Load(); got < 3 {
		t.Fatalf("TryAcquireLease calls during 250ms of 120ms-TTL load = %d, want >= 3 (periodic renewals)", got)
	}
}

func TestRefLeasePoolWarmReuseNoThrashAndIdleRelease(t *testing.T) {
	mem := memory.New()
	coord := &countingCoord{LeaseCoordinator: mem.Coordinator}
	ctx := context.Background()
	awake := atomic.Bool{}
	awake.Store(true)

	now := time.Now()
	pool := storage.NewRefLeasePool(coord, storage.PublisherLeaseName, "pod-a", 15*time.Second, awake.Load, 128, 3*time.Second)
	pool.SetClock(func() time.Time { return now })

	waveA := []string{"refs/accounts/a1/main", "refs/accounts/a2/main"}
	waveB := []string{"refs/accounts/b1/main", "refs/accounts/b2/main"}

	runWave := func(refs []string) {
		t.Helper()
		pool.SyncActive(ctx, refs)
		for _, ref := range refs {
			d := pool.Get(ref)
			n, err := d.RunStep(ctx, nil, func(context.Context) (int, error) { return 1, nil })
			if err != nil || n != 1 {
				t.Fatalf("RunStep(%s) = (%d, %v), want (1, nil)", ref, n, err)
			}
		}
	}

	// Alternate waveA and waveB 5 times within idleGrace (3s):
	// Each of the 4 unique refs should acquire ONCE and release ZERO times!
	for i := 0; i < 5; i++ {
		now = now.Add(200 * time.Millisecond)
		runWave(waveA)
		now = now.Add(200 * time.Millisecond)
		runWave(waveB)
	}
	if got := coord.acquires.Load(); got != 4 {
		t.Fatalf("TryAcquireLease calls across 5 alternating waves = %d, want 4 (no thrashing)", got)
	}
	if got := coord.releases.Load(); got != 0 {
		t.Fatalf("ReleaseLease calls during warm alternating waves = %d, want 0", got)
	}
	if got := pool.HeldCount(); got != 4 {
		t.Fatalf("HeldCount = %d, want 4", got)
	}

	// Advancing past idleGrace while only waveA stays active releases waveB only.
	now = now.Add(4 * time.Second)
	pool.SyncActive(ctx, waveA)
	if got := coord.releases.Load(); got != 2 {
		t.Fatalf("ReleaseLease calls after waveB idleGrace expiry = %d, want 2", got)
	}
	if got := pool.HeldCount(); got != 2 {
		t.Fatalf("HeldCount after waveB expiry = %d, want 2", got)
	}
	for _, ref := range waveB {
		ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(ref), "pod-other", time.Second)
		if err != nil || !ok {
			t.Fatalf("expired ref %s was not released: (%v, %v)", ref, ok, err)
		}
		_ = mem.Coordinator.ReleaseLease(ctx, storage.PublisherLeaseName(ref), "pod-other")
	}

	// Draining empty (len(activeRefs) == 0) immediately releases ALL remaining leases (Idle-When-Unused).
	pool.SyncActive(ctx, nil)
	if got := pool.HeldCount(); got != 0 {
		t.Fatalf("HeldCount after empty SyncActive = %d, want 0", got)
	}
	if got := coord.releases.Load(); got != 4 {
		t.Fatalf("ReleaseLease calls after empty SyncActive = %d, want 4", got)
	}
	for _, ref := range waveA {
		ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(ref), "pod-other", time.Second)
		if err != nil || !ok {
			t.Fatalf("ref %s still held after empty SyncActive: (%v, %v)", ref, ok, err)
		}
		_ = mem.Coordinator.ReleaseLease(ctx, storage.PublisherLeaseName(ref), "pod-other")
	}

	// Flipping shouldHold() to false immediately releases all held leases even with non-empty activeRefs.
	runWave(waveA)
	if got := pool.HeldCount(); got != 2 {
		t.Fatalf("HeldCount after re-acquiring waveA = %d, want 2", got)
	}
	awake.Store(false)
	pool.SyncActive(ctx, waveA)
	if got := pool.HeldCount(); got != 0 {
		t.Fatalf("HeldCount after gate idle = %d, want 0", got)
	}
	for _, ref := range waveA {
		ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(ref), "pod-other", time.Second)
		if err != nil || !ok {
			t.Fatalf("ref %s still held after shouldHold=false: (%v, %v)", ref, ok, err)
		}
		_ = mem.Coordinator.ReleaseLease(ctx, storage.PublisherLeaseName(ref), "pod-other")
	}
}

func TestRefLeasePoolBoundedLRUEvictionAndDrop(t *testing.T) {
	mem := memory.New()
	coord := &countingCoord{LeaseCoordinator: mem.Coordinator}
	ctx := context.Background()
	now := time.Now()

	pool := storage.NewRefLeasePool(coord, storage.OutboxLeaseName, "pod-a", 15*time.Second, func() bool { return true }, 2, 10*time.Second)
	pool.SetClock(func() time.Time { return now })

	runRef := func(ref string) *storage.DrainLease {
		t.Helper()
		pool.SyncActive(ctx, []string{ref})
		d := pool.Get(ref)
		if n, err := d.RunStep(ctx, nil, func(context.Context) (int, error) { return 1, nil }); err != nil || n != 1 {
			t.Fatalf("RunStep(%s) = (%d, %v)", ref, n, err)
		}
		return d
	}

	runRef("refs/accounts/r1/main")
	now = now.Add(100 * time.Millisecond)
	runRef("refs/accounts/r2/main")
	now = now.Add(100 * time.Millisecond)
	// Adding r3 exceeds maxHeld=2; LRU inactive r1 must be evicted while r2 stays warm.
	d3 := runRef("refs/accounts/r3/main")

	if got := pool.HeldCount(); got != 2 {
		t.Fatalf("HeldCount = %d, want 2", got)
	}
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.OutboxLeaseName("refs/accounts/r1/main"), "pod-other", time.Second); err != nil || !ok {
		t.Fatalf("LRU r1 was not evicted: (%v, %v)", ok, err)
	} else {
		_ = mem.Coordinator.ReleaseLease(ctx, storage.OutboxLeaseName("refs/accounts/r1/main"), "pod-other")
	}
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.OutboxLeaseName("refs/accounts/r2/main"), "pod-other", time.Second); err != nil || ok {
		t.Fatalf("MRU r2 should remain warm, got (%v, %v)", ok, err)
	}

	// Drop removes r3 and releases it immediately.
	pool.Drop(ctx, "refs/accounts/r3/main", d3)
	if got := pool.HeldCount(); got != 1 {
		t.Fatalf("HeldCount after Drop(r3) = %d, want 1", got)
	}
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.OutboxLeaseName("refs/accounts/r3/main"), "pod-other", time.Second); err != nil || !ok {
		t.Fatalf("dropped r3 was not released: (%v, %v)", ok, err)
	} else {
		_ = mem.Coordinator.ReleaseLease(ctx, storage.OutboxLeaseName("refs/accounts/r3/main"), "pod-other")
	}

	pool.ReleaseAll(ctx)
	if got := pool.HeldCount(); got != 0 {
		t.Fatalf("HeldCount after ReleaseAll = %d, want 0", got)
	}
}

func TestRefLeasePoolConcurrentRaceSafety(t *testing.T) {
	mem := memory.New()
	ctx := context.Background()
	pool := storage.NewRefLeasePool(mem.Coordinator, storage.PublisherLeaseName, "pod-race", 5*time.Second, func() bool { return true }, 8, 20*time.Millisecond)

	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for step := 0; step < 25; step++ {
				refs := []string{
					fmt.Sprintf("refs/accounts/acct%02d/main", (id*5+step)%16),
					fmt.Sprintf("refs/accounts/acct%02d/main", (id*5+step+1)%16),
				}
				pool.SyncActive(ctx, refs)
				for _, ref := range refs {
					d := pool.Get(ref)
					n, err := d.RunStep(ctx, nil, func(context.Context) (int, error) {
						if step%7 == 0 {
							return 0, nil
						}
						return 1, nil
					})
					if err != nil {
						t.Errorf("RunStep(%s): %v", ref, err)
					}
					if n == 0 {
						pool.Drop(ctx, ref, d)
					}
				}
				_ = pool.HeldCount()
			}
		}(g)
	}
	wg.Wait()
	pool.ReleaseAll(ctx)
	if got := pool.HeldCount(); got != 0 {
		t.Fatalf("HeldCount after final ReleaseAll = %d, want 0", got)
	}
}

func TestRefLeasePoolReleaseIfIdle(t *testing.T) {
	mem := memory.New()
	ctx := context.Background()
	awake := atomic.Bool{}
	awake.Store(true)

	pool := storage.NewRefLeasePool(mem.Coordinator, storage.PublisherLeaseName, "pod-a", 15*time.Second, awake.Load, 16, 3*time.Second)

	warmRef := "refs/accounts/warm/main"
	acquireWarm := func() {
		t.Helper()
		pool.SyncActive(ctx, []string{warmRef})
		d := pool.Get(warmRef)
		if n, err := d.RunStep(ctx, nil, func(context.Context) (int, error) { return 1, nil }); err != nil || n != 1 {
			t.Fatalf("RunStep(%s) = (%d, %v)", warmRef, n, err)
		}
	}

	// Awake + active context: ReleaseIfIdle keeps warm lease held.
	acquireWarm()
	pool.ReleaseIfIdle(ctx)
	if got := pool.HeldCount(); got != 1 {
		t.Fatalf("HeldCount while awake = %d, want 1", got)
	}

	// Mid-step gate idle: ReleaseIfIdle immediately releases warm inactive leases.
	awake.Store(false)
	pool.ReleaseIfIdle(ctx)
	if got := pool.HeldCount(); got != 0 {
		t.Fatalf("HeldCount after gate idle = %d, want 0", got)
	}
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(warmRef), "pod-other", time.Second); err != nil || !ok {
		t.Fatalf("warm lease still held after gate idle ReleaseIfIdle: (%v, %v)", ok, err)
	} else {
		_ = mem.Coordinator.ReleaseLease(ctx, storage.PublisherLeaseName(warmRef), "pod-other")
	}

	// Canceled context while still awake: ReleaseIfIdle immediately releases warm leases.
	awake.Store(true)
	acquireWarm()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	pool.ReleaseIfIdle(canceledCtx)
	if got := pool.HeldCount(); got != 0 {
		t.Fatalf("HeldCount after canceled ctx ReleaseIfIdle = %d, want 0", got)
	}
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(warmRef), "pod-other", time.Second); err != nil || !ok {
		t.Fatalf("warm lease still held after canceled ctx ReleaseIfIdle: (%v, %v)", ok, err)
	} else {
		_ = mem.Coordinator.ReleaseLease(ctx, storage.PublisherLeaseName(warmRef), "pod-other")
	}
}
