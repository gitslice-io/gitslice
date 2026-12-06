package server

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestPublisherRunnerNudgePublishesSamplesDepthAndHonorsGate(t *testing.T) {
	gate := activity.NewIdle(time.Minute)
	firstDone := make(chan struct{})
	allDone := make(chan struct{})
	store := &fakePublisherChangesetStore{
		published: []int{2, 0},
		firstDone: firstDone,
		allDone:   allDone,
	}
	var notified atomic.Int32
	runner := newPublisherRunner(store, 10, 5*time.Millisecond, 50*time.Millisecond, func() {
		notified.Add(1)
	}, gate)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()

	// Idle gate blocks timer-driven polls, but Nudge wakes immediately for pass 1.
	runner.Nudge()
	select {
	case <-firstDone:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for nudged publish pass")
	}

	// Waking the gate allows the timer-driven follow-up pass to run and re-sample depth.
	endReq := gate.Begin()
	endReq()
	select {
	case <-allDone:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for gate-woken follow-up publish pass")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publisher runner did not exit after cancel")
	}

	if got := notified.Load(); got != 1 {
		t.Fatalf("onPublished calls = %d, want 1", got)
	}
	store.mu.Lock()
	depthCalls := store.depthCalls
	store.mu.Unlock()
	if depthCalls < 2 {
		t.Fatalf("PendingPublishDepth calls = %d, want >= 2", depthCalls)
	}
}

type countingLeaseCoordinator struct {
	inner        storage.LeaseCoordinator
	acquireCalls atomic.Int32
	releaseCalls atomic.Int32
}

func (c *countingLeaseCoordinator) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	c.acquireCalls.Add(1)
	return c.inner.TryAcquireLease(ctx, name, owner, ttl)
}

func (c *countingLeaseCoordinator) ReleaseLease(ctx context.Context, name, owner string) error {
	c.releaseCalls.Add(1)
	return c.inner.ReleaseLease(ctx, name, owner)
}

func TestLeasedPublisherIdleWhenUnusedZeroLeaseQueries(t *testing.T) {
	mem := memory.New()
	leases := &countingLeaseCoordinator{inner: mem.Coordinator}
	gate := activity.NewIdle(time.Minute)
	store := &fakePublisherChangesetStore{
		firstDone: make(chan struct{}),
		allDone:   make(chan struct{}),
	}

	runner := newLeasedPublisherRunner(store, 10, 5*time.Millisecond, 20*time.Millisecond, nil, gate, leases, "pod-idle", storage.DefaultTargetRef)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()

	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done

	if got := leases.acquireCalls.Load(); got != 0 {
		t.Fatalf("TryAcquireLease called %d times while gate was idle, want 0", got)
	}
	store.mu.Lock()
	depthCalls := store.depthCalls
	publishCalls := store.publishCalls
	store.mu.Unlock()
	if depthCalls != 0 || publishCalls != 0 {
		t.Fatalf("idle leased publisher ran depth=%d publish=%d, want 0, 0", depthCalls, publishCalls)
	}
}

func TestLeasedPublisherSkipsStandbyAndReleasesImmediatelyWhenEmpty(t *testing.T) {
	mem := memory.New()
	leases := &countingLeaseCoordinator{inner: mem.Coordinator}
	gateA := activity.NewAlwaysAwake()
	gateB := activity.NewAlwaysAwake()

	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	drainedA := make(chan struct{})

	storeA := &blockingPublisherStore{
		onPublish: func(call int) (int, error) {
			if call == 1 {
				close(enteredA)
				<-releaseA
				return 3, nil
			}
			if call == 2 {
				close(drainedA)
			}
			return 0, nil
		},
	}
	storeB := &blockingPublisherStore{}

	runnerA := newLeasedPublisherRunner(storeA, 10, 5*time.Millisecond, 50*time.Millisecond, nil, gateA, leases, "pod-a", storage.DefaultTargetRef)
	runnerB := newLeasedPublisherRunner(storeB, 10, 5*time.Millisecond, 50*time.Millisecond, nil, gateB, leases, "pod-b", storage.DefaultTargetRef)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runnerA.Run(ctx)
	}()

	// Wait until pod-a owns the publisher lease and is mid-batch.
	select {
	case <-enteredA:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for pod-a to enter PublishPending")
	}

	// Start pod-b while pod-a holds the lease; pod-b must skip cleanly with 0 PublishPending and 0 PendingPublishDepth calls.
	ctxB, cancelB := context.WithCancel(ctx)
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		runnerB.Run(ctxB)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelB()
	<-doneB

	if got := storeB.publishCalls.Load(); got != 0 {
		t.Fatalf("standby pod-b called PublishPending %d times while pod-a held lease, want 0", got)
	}
	if got := storeB.depthCalls.Load(); got != 0 {
		t.Fatalf("standby pod-b called PendingPublishDepth %d times while pod-a held lease, want 0", got)
	}

	// Let pod-a finish batch 1 and drain empty on batch 2 -> lease must be released immediately.
	close(releaseA)
	select {
	case <-drainedA:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for pod-a to drain empty")
	}

	// Wait briefly for ReleaseLease after drainedA returns.
	deadline := time.Now().Add(2 * time.Second)
	for {
		ok, err := mem.Coordinator.TryAcquireLease(context.Background(), storage.PublisherLeaseName(storage.DefaultTargetRef), "pod-takeover", time.Second)
		if err != nil {
			cancel()
			t.Fatalf("TryAcquireLease(pod-takeover): %v", err)
		}
		if ok {
			_ = mem.Coordinator.ReleaseLease(context.Background(), storage.PublisherLeaseName(storage.DefaultTargetRef), "pod-takeover")
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("pod-a did not release publisher lease promptly after pending_publish drained empty")
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	wg.Wait()
}

type blockingPublisherStore struct {
	storage.ChangesetStore
	publishCalls atomic.Int32
	depthCalls   atomic.Int32
	onPublish    func(call int) (int, error)
}

func (s *blockingPublisherStore) PublishPending(context.Context, int) (int, error) {
	n := int(s.publishCalls.Add(1))
	if s.onPublish != nil {
		return s.onPublish(n)
	}
	return 0, nil
}

func (s *blockingPublisherStore) PublishPendingForRef(ctx context.Context, _ string, limit int) (int, error) {
	return s.PublishPending(ctx, limit)
}

func (s *blockingPublisherStore) PendingPublishDepth(context.Context) (int, error) {
	s.depthCalls.Add(1)
	return 0, nil
}

type fakePublisherChangesetStore struct {
	storage.ChangesetStore
	mu           sync.Mutex
	published    []int
	publishCalls int
	depthCalls   int
	firstOnce    sync.Once
	allOnce      sync.Once
	firstDone    chan struct{}
	allDone      chan struct{}
}

func (s *fakePublisherChangesetStore) PublishPending(context.Context, int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publishCalls++
	if len(s.published) == 0 {
		s.allOnce.Do(func() { close(s.allDone) })
		return 0, nil
	}
	published := s.published[0]
	s.published = s.published[1:]
	s.firstOnce.Do(func() { close(s.firstDone) })
	if len(s.published) == 0 {
		s.allOnce.Do(func() { close(s.allDone) })
	}
	return published, nil
}

func (s *fakePublisherChangesetStore) PublishPendingForRef(ctx context.Context, _ string, limit int) (int, error) {
	return s.PublishPending(ctx, limit)
}

func (s *fakePublisherChangesetStore) PendingPublishDepth(context.Context) (int, error) {
	s.mu.Lock()
	s.depthCalls++
	s.mu.Unlock()
	return 0, nil
}

type parallelPerRefPublisherStore struct {
	storage.ChangesetStore
	mu          sync.Mutex
	pendingRefs map[string]int
	entered     map[string]chan struct{}
	release     chan struct{}
	calls       map[string]int
}

func (s *parallelPerRefPublisherStore) ListPendingPublishRefs(_ context.Context, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var refs []string
	for ref, count := range s.pendingRefs {
		if count > 0 {
			refs = append(refs, ref)
		}
	}
	if limit > 0 && len(refs) > limit {
		refs = refs[:limit]
	}
	return refs, nil
}

func (s *parallelPerRefPublisherStore) PublishPendingForRef(_ context.Context, targetRef string, _ int) (int, error) {
	s.mu.Lock()
	s.calls[targetRef]++
	ch := s.entered[targetRef]
	delete(s.entered, targetRef)
	n := s.pendingRefs[targetRef]
	s.pendingRefs[targetRef] = 0
	s.mu.Unlock()

	if ch != nil {
		close(ch)
	}
	if n > 0 && s.release != nil {
		<-s.release
	}
	return n, nil
}

func (s *parallelPerRefPublisherStore) PendingPublishDepth(context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for _, n := range s.pendingRefs {
		total += n
	}
	return total, nil
}

func TestParallelPerRefPublisherDrainsConcurrentlyWithPerRefLeases(t *testing.T) {
	mem := memory.New()
	leases := &countingLeaseCoordinator{inner: mem.Coordinator}
	gate := activity.NewAlwaysAwake()

	aliceRef := storage.AccountMainRef("alice")
	bobRef := storage.AccountMainRef("bob")
	enteredAlice := make(chan struct{})
	enteredBob := make(chan struct{})
	release := make(chan struct{})

	store := &parallelPerRefPublisherStore{
		pendingRefs: map[string]int{aliceRef: 2, bobRef: 3},
		entered:     map[string]chan struct{}{aliceRef: enteredAlice, bobRef: enteredBob},
		release:     release,
		calls:       map[string]int{},
	}

	runner := newLeasedPublisherRunner(store, 10, 5*time.Millisecond, 50*time.Millisecond, nil, gate, leases, "pod-parallel", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runner.Run(ctx)
	}()

	// Both alice and bob MUST enter PublishPendingForRef concurrently (while release is still blocked!).
	select {
	case <-enteredAlice:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for alice ref publish")
	}
	select {
	case <-enteredBob:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for bob ref publish concurrently with alice")
	}

	// Both per-ref leases must be held independently right now.
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(aliceRef), "other-pod", time.Second); err != nil || ok {
		cancel()
		t.Fatalf("alice lease unexpectedly acquired by other-pod while pod-parallel active: (%v, %v)", ok, err)
	}
	if ok, err := mem.Coordinator.TryAcquireLease(ctx, storage.PublisherLeaseName(bobRef), "other-pod", time.Second); err != nil || ok {
		cancel()
		t.Fatalf("bob lease unexpectedly acquired by other-pod while pod-parallel active: (%v, %v)", ok, err)
	}

	// Unblock both and verify BOTH per-ref leases release promptly once drained empty.
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for _, refName := range []string{aliceRef, bobRef} {
		for {
			ok, err := mem.Coordinator.TryAcquireLease(context.Background(), storage.PublisherLeaseName(refName), "takeover", time.Second)
			if err != nil {
				cancel()
				t.Fatalf("TryAcquireLease(%s): %v", refName, err)
			}
			if ok {
				_ = mem.Coordinator.ReleaseLease(context.Background(), storage.PublisherLeaseName(refName), "takeover")
				break
			}
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("lease for %s was not released promptly after draining empty", refName)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	cancel()
	<-done
}
