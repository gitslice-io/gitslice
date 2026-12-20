package indexworker

import (
	"context"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/storage"
)

func TestWorkerSetGateBlocksWhileIdleAndWakes(t *testing.T) {
	store := newFakeDerivedIndexStore()
	worker := New(store, 1, 5*time.Millisecond, 20*time.Millisecond)
	gate := activity.NewIdle(time.Minute)
	worker.SetGate(gate)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	time.Sleep(40 * time.Millisecond)
	if calls, _ := store.counts(); calls != 0 {
		t.Fatalf("ProcessOutbox called %d times while custom gate is idle, want 0", calls)
	}

	end := gate.Begin()
	end()
	waitForProcessCall(t, store.calls, time.Second)
}

func TestWorkerEmptyPollsBackOff(t *testing.T) {
	const (
		base   = 5 * time.Millisecond
		window = 230 * time.Millisecond
	)
	store := newFakeDerivedIndexStore()
	worker := New(store, 1, base, 80*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		worker.Run(ctx)
		close(done)
	}()

	time.Sleep(window)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not stop after cancellation")
	}

	calls, depthCalls := store.counts()
	fixedIntervalCalls := int(window / base)
	if calls < 2 {
		t.Fatalf("ProcessOutbox called %d times, want at least two polls", calls)
	}
	if calls >= fixedIntervalCalls/3 {
		t.Fatalf("ProcessOutbox called %d times over %s; fixed cadence would be about %d calls", calls, window, fixedIntervalCalls)
	}
	if depthCalls != 1 {
		t.Fatalf("OutboxDepth called %d times during idle polling, want 1", depthCalls)
	}
}

func TestWorkerNudgeWakesAndResetsCadence(t *testing.T) {
	store := newFakeDerivedIndexStore()
	worker := New(store, 1, 10*time.Millisecond, 500*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	for i := 0; i < 3; i++ {
		waitForProcessCall(t, store.calls, 2*time.Second)
	}

	nudgedAt := time.Now()
	worker.Nudge()
	nudgePoll := waitForProcessCall(t, store.calls, 350*time.Millisecond)
	if elapsed := nudgePoll.at.Sub(nudgedAt); elapsed > 350*time.Millisecond {
		t.Fatalf("nudged poll took %s, want <= 350ms (well below 500ms max backoff)", elapsed)
	}

	followUp := waitForProcessCall(t, store.calls, 350*time.Millisecond)
	if elapsed := followUp.at.Sub(nudgePoll.at); elapsed > 350*time.Millisecond {
		t.Fatalf("post-nudge empty poll took %s, want reset backoff cadence", elapsed)
	}
}

func TestWorkerProcessedWorkRepollsImmediately(t *testing.T) {
	store := newFakeDerivedIndexStore()
	worker := New(store, 1, 10*time.Millisecond, 500*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	waitForProcessCall(t, store.calls, 2*time.Second)
	store.enqueue(storage.OutboxProcessResult{Processed: 1}, nil)

	worker.Nudge()
	processed := waitForProcessedCall(t, store.calls, 2*time.Second)
	followUp := waitForProcessCall(t, store.calls, 350*time.Millisecond)
	if elapsed := followUp.at.Sub(processed.at); elapsed > 350*time.Millisecond {
		t.Fatalf("poll after processed work took %s, want immediate re-poll", elapsed)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, depthCalls := store.counts()
		if depthCalls >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("OutboxDepth called %d times, want a sample after processed work", depthCalls)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type processResponse struct {
	result storage.OutboxProcessResult
	err    error
}

type processCall struct {
	at     time.Time
	result storage.OutboxProcessResult
}

type fakeDerivedIndexStore struct {
	mu           sync.Mutex
	responses    []processResponse
	processCalls int
	depthCalls   int
	calls        chan processCall
}

func newFakeDerivedIndexStore() *fakeDerivedIndexStore {
	return &fakeDerivedIndexStore{calls: make(chan processCall, 128)}
}

func (s *fakeDerivedIndexStore) ProcessOutbox(context.Context, int) (storage.OutboxProcessResult, error) {
	s.mu.Lock()
	response := processResponse{}
	if len(s.responses) > 0 {
		response = s.responses[0]
		s.responses = s.responses[1:]
	}
	s.processCalls++
	s.mu.Unlock()

	s.calls <- processCall{at: time.Now(), result: response.result}
	return response.result, response.err
}

func (s *fakeDerivedIndexStore) OutboxDepth(context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.depthCalls++
	return 0, nil
}

func (s *fakeDerivedIndexStore) WaitForOutboxDrain(context.Context) error {
	return nil
}

func (s *fakeDerivedIndexStore) RebuildDerivedIndexes(context.Context, string) error {
	return nil
}

func (s *fakeDerivedIndexStore) enqueue(result storage.OutboxProcessResult, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.responses = append(s.responses, processResponse{result: result, err: err})
}

func (s *fakeDerivedIndexStore) counts() (processCalls, depthCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.processCalls, s.depthCalls
}

func waitForProcessCall(t *testing.T, calls <-chan processCall, timeout time.Duration) processCall {
	t.Helper()
	select {
	case call := <-calls:
		return call
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for ProcessOutbox call", timeout)
		return processCall{}
	}
}

func waitForProcessedCall(t *testing.T, calls <-chan processCall, timeout time.Duration) processCall {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case call := <-calls:
			if call.result.Processed > 0 {
				return call
			}
		case <-timer.C:
			t.Fatalf("timed out after %s waiting for processed ProcessOutbox call", timeout)
			return processCall{}
		}
	}
}

type testOutboxLeaseCoordinator struct {
	mu           sync.Mutex
	owner        string
	until        time.Time
	acquireCalls int
}

func (c *testOutboxLeaseCoordinator) TryAcquireLease(_ context.Context, _, owner string, ttl time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.acquireCalls++
	now := time.Now()
	if c.owner != "" && c.owner != owner && !c.until.Before(now) {
		return false, nil
	}
	c.owner = owner
	c.until = now.Add(ttl)
	return true, nil
}

func (c *testOutboxLeaseCoordinator) ReleaseLease(_ context.Context, _, owner string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owner == owner {
		c.owner = ""
		c.until = time.Time{}
	}
	return nil
}

func (c *testOutboxLeaseCoordinator) currentOwner() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.owner
}

func (c *testOutboxLeaseCoordinator) acquires() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.acquireCalls
}

func TestWorkerLeasedOutboxSkipsStandbyReleasesOnEmptyAndHonorsIdleGate(t *testing.T) {
	leases := &testOutboxLeaseCoordinator{}

	// 1. Idle gate: zero lease calls and zero ProcessOutbox calls.
	idleStore := newFakeDerivedIndexStore()
	idleWorker := New(idleStore, 4, 5*time.Millisecond, 20*time.Millisecond)
	idleWorker.SetGate(activity.NewIdle(time.Minute))
	idleWorker.SetLeaseCoordinator(leases, "pod-idle")
	idleCtx, cancelIdle := context.WithCancel(context.Background())
	idleDone := make(chan struct{})
	go func() {
		defer close(idleDone)
		idleWorker.Run(idleCtx)
	}()
	time.Sleep(50 * time.Millisecond)
	cancelIdle()
	<-idleDone
	if got := leases.acquires(); got != 0 {
		t.Fatalf("TryAcquireLease called %d times while idle, want 0", got)
	}
	if calls, depth := idleStore.counts(); calls != 0 || depth != 0 {
		t.Fatalf("idle leased worker called process=%d depth=%d, want 0, 0", calls, depth)
	}

	// 2. While pod-a holds outbox:global, standby pod-b skips cleanly (0 DB queries).
	ok, err := leases.TryAcquireLease(context.Background(), storage.OutboxLeaseName(""), "pod-a", 15*time.Second)
	if err != nil || !ok {
		t.Fatalf("TryAcquireLease(pod-a) = (%v, %v)", ok, err)
	}
	standbyStore := newFakeDerivedIndexStore()
	standbyWorker := New(standbyStore, 4, 5*time.Millisecond, 20*time.Millisecond)
	standbyWorker.SetGate(activity.NewAlwaysAwake())
	standbyWorker.SetLeaseCoordinator(leases, "pod-b")
	standbyCtx, cancelStandby := context.WithCancel(context.Background())
	standbyDone := make(chan struct{})
	go func() {
		defer close(standbyDone)
		standbyWorker.Run(standbyCtx)
	}()
	time.Sleep(40 * time.Millisecond)
	if calls, depth := standbyStore.counts(); calls != 0 || depth != 0 {
		cancelStandby()
		<-standbyDone
		t.Fatalf("standby outbox worker ran process=%d depth=%d while pod-a held lease, want 0, 0", calls, depth)
	}

	// 3. Releasing pod-a allows pod-b to process work and release immediately when empty.
	standbyStore.enqueue(storage.OutboxProcessResult{Processed: 2}, nil)
	_ = leases.ReleaseLease(context.Background(), storage.OutboxLeaseName(""), "pod-a")
	standbyWorker.Nudge()

	waitForProcessedCall(t, standbyStore.calls, 2*time.Second)
	// Follow-up empty pass must release the outbox lease immediately.
	waitForProcessCall(t, standbyStore.calls, 2*time.Second)

	deadline := time.Now().Add(2 * time.Second)
	for leases.currentOwner() != "" {
		if time.Now().After(deadline) {
			cancelStandby()
			<-standbyDone
			t.Fatalf("outbox lease still held by %q after empty drain", leases.currentOwner())
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelStandby()
	<-standbyDone
}

type perRefOutboxStore struct {
	mu      sync.Mutex
	pending map[string][]string // targetRef -> commitIDs
	entered map[string]chan struct{}
	release chan struct{}
}

func (s *perRefOutboxStore) ProcessOutbox(context.Context, int) (storage.OutboxProcessResult, error) {
	return storage.OutboxProcessResult{}, nil
}

func (s *perRefOutboxStore) OutboxDepth(context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, commits := range s.pending {
		n += len(commits)
	}
	return n, nil
}

func (s *perRefOutboxStore) WaitForOutboxDrain(context.Context) error            { return nil }
func (s *perRefOutboxStore) RebuildDerivedIndexes(context.Context, string) error { return nil }

func (s *perRefOutboxStore) ListUnprocessedOutboxRefs(_ context.Context, limit int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var refs []string
	for ref, commits := range s.pending {
		if len(commits) > 0 {
			refs = append(refs, ref)
		}
	}
	if limit > 0 && len(refs) > limit {
		refs = refs[:limit]
	}
	return refs, nil
}

func (s *perRefOutboxStore) ProcessOutboxForRef(_ context.Context, targetRef string, _ int) (storage.OutboxProcessResult, error) {
	s.mu.Lock()
	ch := s.entered[targetRef]
	delete(s.entered, targetRef)
	commits := s.pending[targetRef]
	delete(s.pending, targetRef)
	s.mu.Unlock()

	if ch != nil {
		close(ch)
	}
	if len(commits) > 0 && s.release != nil {
		<-s.release
	}
	return storage.OutboxProcessResult{
		Processed: len(commits),
		CommitIDs: commits,
	}, nil
}

type multiKeyLeaseCoordinator struct {
	mu     sync.Mutex
	leases map[string]struct {
		owner string
		until time.Time
	}
}

func newMultiKeyLeaseCoordinator() *multiKeyLeaseCoordinator {
	return &multiKeyLeaseCoordinator{
		leases: map[string]struct {
			owner string
			until time.Time
		}{},
	}
}

func (c *multiKeyLeaseCoordinator) TryAcquireLease(_ context.Context, name, owner string, ttl time.Duration) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if cur, ok := c.leases[name]; ok && cur.owner != "" && cur.owner != owner && !cur.until.Before(now) {
		return false, nil
	}
	c.leases[name] = struct {
		owner string
		until time.Time
	}{owner: owner, until: now.Add(ttl)}
	return true, nil
}

func (c *multiKeyLeaseCoordinator) ReleaseLease(_ context.Context, name, owner string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.leases[name]; ok && cur.owner == owner {
		delete(c.leases, name)
	}
	return nil
}

func (c *multiKeyLeaseCoordinator) holder(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.leases[name]; ok && !cur.until.Before(time.Now()) {
		return cur.owner
	}
	return ""
}

type recordingRefSearchIndexer struct {
	mu      sync.Mutex
	indexed map[string]string
	doneCh  chan struct{}
}

func (r *recordingRefSearchIndexer) IndexCommit(_ context.Context, commitID string) error {
	return r.IndexRefCommit(context.Background(), "", commitID)
}

func (r *recordingRefSearchIndexer) IndexRefCommit(_ context.Context, targetRef, commitID string) error {
	r.mu.Lock()
	r.indexed[targetRef] = commitID
	ready := len(r.indexed) >= 2
	r.mu.Unlock()
	if ready {
		select {
		case r.doneCh <- struct{}{}:
		default:
		}
	}
	return nil
}

func TestWorkerParallelPerRefOutboxDrainsConcurrently(t *testing.T) {
	aliceRef := storage.AccountMainRef("alice")
	bobRef := storage.AccountMainRef("bob")
	enteredAlice := make(chan struct{})
	enteredBob := make(chan struct{})
	release := make(chan struct{})

	store := &perRefOutboxStore{
		pending: map[string][]string{
			aliceRef: {"commit_alice_1"},
			bobRef:   {"commit_bob_1"},
		},
		entered: map[string]chan struct{}{
			aliceRef: enteredAlice,
			bobRef:   enteredBob,
		},
		release: release,
	}
	leases := newMultiKeyLeaseCoordinator()
	searchRec := &recordingRefSearchIndexer{
		indexed: map[string]string{},
		doneCh:  make(chan struct{}, 1),
	}

	w := New(store, 16, 5*time.Millisecond, 50*time.Millisecond)
	w.SetGate(activity.NewAlwaysAwake())
	w.SetLeaseCoordinator(leases, "pod-a")
	w.SetSearchIndexer(searchRec)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()

	// Both refs MUST enter ProcessOutboxForRef concurrently on separate per-ref leases.
	select {
	case <-enteredAlice:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for alice outbox processing")
	}
	select {
	case <-enteredBob:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for bob outbox processing concurrently with alice")
	}

	if got := leases.holder(storage.OutboxLeaseName(aliceRef)); got != "pod-a" {
		cancel()
		t.Fatalf("alice outbox lease holder = %q, want pod-a", got)
	}
	if got := leases.holder(storage.OutboxLeaseName(bobRef)); got != "pod-a" {
		cancel()
		t.Fatalf("bob outbox lease holder = %q, want pod-a", got)
	}

	close(release)

	// Wait for ref-aware search indexer to receive both refs.
	select {
	case <-searchRec.doneCh:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("timed out waiting for RefSearchIndexer calls")
	}
	searchRec.mu.Lock()
	gotAlice := searchRec.indexed[aliceRef]
	gotBob := searchRec.indexed[bobRef]
	searchRec.mu.Unlock()
	if gotAlice != "commit_alice_1" || gotBob != "commit_bob_1" {
		cancel()
		t.Fatalf("RefSearchIndexer indexed = (alice:%q, bob:%q), want (commit_alice_1, commit_bob_1)", gotAlice, gotBob)
	}

	// Both per-ref leases must release promptly once outbox drains empty.
	deadline := time.Now().Add(2 * time.Second)
	for leases.holder(storage.OutboxLeaseName(aliceRef)) != "" || leases.holder(storage.OutboxLeaseName(bobRef)) != "" {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("per-ref outbox leases still held after drain: alice=%q bob=%q",
				leases.holder(storage.OutboxLeaseName(aliceRef)),
				leases.holder(storage.OutboxLeaseName(bobRef)))
		}
		time.Sleep(5 * time.Millisecond)
	}

	cancel()
	<-done
}

type fakeCodeIntelFastForwarder struct {
	mu      sync.Mutex
	seen    map[string]string
	callsCh chan string
}

func (f *fakeCodeIntelFastForwarder) FastForwardCommit(_ context.Context, targetRef, commitID string) error {
	f.mu.Lock()
	if f.seen == nil {
		f.seen = map[string]string{}
	}
	f.seen[targetRef] = commitID
	f.mu.Unlock()
	select {
	case f.callsCh <- targetRef + ":" + commitID:
	default:
	}
	return nil
}

func TestWorkerCodeIntelFastForwardCoalescesPerRef(t *testing.T) {
	store := newFakeDerivedIndexStore()
	worker := New(store, 4, 10*time.Millisecond, 50*time.Millisecond)
	ff := &fakeCodeIntelFastForwarder{callsCh: make(chan string, 8)}
	worker.SetCodeIntelFastForwarder(ff)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	worker.EnqueueDerivedCommitsForRef("refs/global/main", "commit_1", "commit_2")
	select {
	case got := <-ff.callsCh:
		if got != "refs/global/main:commit_2" {
			t.Fatalf("FastForwardCommit got %q, want refs/global/main:commit_2", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for CodeIntelFastForwarder")
	}
}
