package storage_test

import (
	"context"
	"errors"
	"strings"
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
}

func (c *countingCoord) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	c.acquires.Add(1)
	return c.LeaseCoordinator.TryAcquireLease(ctx, name, owner, ttl)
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
