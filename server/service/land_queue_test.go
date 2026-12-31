package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/internal/activity"
	"gitslice.io/gitslice/server/internal/runnerhub"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestLandQueueSpeculativeBatchHappyPath(t *testing.T) {
	var (
		mu             sync.Mutex
		validatedSizes []int
		landedOrder    []string
	)
	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
		mu.Lock()
		validatedSizes = append(validatedSizes, len(batch))
		mu.Unlock()
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		mu.Lock()
		landedOrder = append(landedOrder, entry.ChangesetID)
		mu.Unlock()
		return "commit-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize: 6,
		BatchWindow:  30 * time.Millisecond,
	})
	defer func() {
		if err := q.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()

	ctx := context.Background()
	wantOrder := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("cs-%d", i)
		wantOrder = append(wantOrder, id)
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "core",
			ChangesetID: id,
			EditedPaths: []string{fmt.Sprintf("/acme/svc-%d/file.go", i)},
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, id := range wantOrder {
		st, err := q.Wait(waitCtx, id)
		if err != nil {
			t.Fatalf("Wait(%s): %v", id, err)
		}
		if st.State != LandStateLanded || st.CommitID != "commit-"+id {
			t.Fatalf("entry %s = %+v, want LandStateLanded with commit-%s", id, st, id)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	slices.Sort(landedOrder)
	if !slices.Equal(landedOrder, wantOrder) {
		t.Fatalf("landed set = %v, want %v", landedOrder, wantOrder)
	}
	if len(validatedSizes) != 1 || validatedSizes[0] != 6 {
		t.Fatalf("validated batch sizes = %v, want single speculative batch [6]", validatedSizes)
	}
}

func TestLandQueueBinarySearchBisectSingleCulprit(t *testing.T) {
	const culprit = "cs-5"
	var (
		mu            sync.Mutex
		validateCalls int
		landedOrder   []string
	)
	// Gate first validation until all 8 items are queued so we deterministically
	// exercise a full 8-item binary-search bisect.
	allQueued := make(chan struct{})
	var firstOnce sync.Once

	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
		firstOnce.Do(func() { <-allQueued })
		mu.Lock()
		validateCalls++
		mu.Unlock()
		for _, e := range batch {
			if e.ChangesetID == culprit {
				return BatchValidationResult{
					Passed:        false,
					FailureReason: "unit test TestBroken failed in " + culprit,
				}, nil
			}
		}
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		mu.Lock()
		landedOrder = append(landedOrder, entry.ChangesetID)
		mu.Unlock()
		return "c-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize: 8,
		BatchWindow:  40 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("cs-%d", i)
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "core",
			ChangesetID: id,
			EditedPaths: []string{fmt.Sprintf("/acme/p%d/a.go", i)},
		}); err != nil {
			t.Fatalf("Enqueue(%s): %v", id, err)
		}
	}
	close(allQueued)

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("cs-%d", i)
		st, err := q.Wait(waitCtx, id)
		if err != nil {
			t.Fatalf("Wait(%s): %v", id, err)
		}
		if id == culprit {
			if st.State != LandStateEvicted || !strings.Contains(st.FailureReason, "TestBroken") {
				t.Fatalf("culprit %s = %+v, want evicted with TestBroken reason", id, st)
			}
		} else if st.State != LandStateLanded {
			t.Fatalf("healthy %s = %+v, want landed", id, st)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	wantLanded := []string{"cs-0", "cs-1", "cs-2", "cs-3", "cs-4", "cs-6", "cs-7"}
	slices.Sort(landedOrder)
	if !slices.Equal(landedOrder, wantLanded) {
		t.Fatalf("landed set = %v, want %v", landedOrder, wantLanded)
	}
	// For 8 items with 1 culprit: [0..7] fail, [0..3] pass, [4..7] fail, [4,5] fail, [4] pass, [5] fail, [6,7] pass = 7 validations.
	if validateCalls != 7 {
		t.Fatalf("validateCalls = %d, want 7 for binary-search bisect of 8 items with 1 culprit", validateCalls)
	}
}

func TestLandQueueBinarySearchBisectMultipleCulprits(t *testing.T) {
	culprits := map[string]string{
		"cs-1": "lint error in cs-1",
		"cs-6": "compile error in cs-6",
	}
	var (
		mu          sync.Mutex
		landedOrder []string
	)
	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
		for _, e := range batch {
			if msg, bad := culprits[e.ChangesetID]; bad {
				return BatchValidationResult{Passed: false, FailureReason: msg}, nil
			}
		}
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		mu.Lock()
		landedOrder = append(landedOrder, entry.ChangesetID)
		mu.Unlock()
		return "c-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize: 8,
		BatchWindow:  30 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("cs-%d", i)
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "multi",
			ChangesetID: id,
			EditedPaths: []string{fmt.Sprintf("/acme/m%d/f.go", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("cs-%d", i)
		st, err := q.Wait(waitCtx, id)
		if err != nil {
			t.Fatalf("Wait(%s): %v", id, err)
		}
		if wantErr, bad := culprits[id]; bad {
			if st.State != LandStateEvicted || st.FailureReason != wantErr {
				t.Fatalf("culprit %s = %+v, want evicted(%q)", id, st, wantErr)
			}
		} else if st.State != LandStateLanded {
			t.Fatalf("healthy %s = %+v, want landed", id, st)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"cs-0", "cs-2", "cs-3", "cs-4", "cs-5", "cs-7"}
	slices.Sort(landedOrder)
	if !slices.Equal(landedOrder, want) {
		t.Fatalf("landed set = %v, want %v", landedOrder, want)
	}
}

func TestLandQueueBisectPairwiseSemanticInteraction(t *testing.T) {
	// Neither cs-A nor cs-B fails alone on the initial base, but cs-A + cs-B
	// together break (and cs-B breaks once cs-A has landed on head!).
	var (
		mu     sync.Mutex
		landed = map[string]bool{}
	)
	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
		mu.Lock()
		hasA := landed["cs-A"]
		hasB := landed["cs-B"]
		mu.Unlock()
		for _, e := range batch {
			if e.ChangesetID == "cs-A" {
				hasA = true
			}
			if e.ChangesetID == "cs-B" {
				hasB = true
			}
		}
		if hasA && hasB {
			return BatchValidationResult{
				Passed:        false,
				FailureReason: "semantic conflict between cs-A and cs-B",
			}, nil
		}
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		mu.Lock()
		landed[entry.ChangesetID] = true
		mu.Unlock()
		return "commit-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize: 4,
		BatchWindow:  25 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	_, _ = q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "sem", ChangesetID: "cs-A", EditedPaths: []string{"/acme/a.go"}})
	_, _ = q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "sem", ChangesetID: "cs-B", EditedPaths: []string{"/acme/b.go"}})

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stA, err := q.Wait(waitCtx, "cs-A")
	if err != nil {
		t.Fatal(err)
	}
	stB, err := q.Wait(waitCtx, "cs-B")
	if err != nil {
		t.Fatal(err)
	}
	if stA.State != LandStateLanded {
		t.Fatalf("cs-A = %+v, want landed", stA)
	}
	if stB.State != LandStateEvicted || !strings.Contains(stB.FailureReason, "semantic conflict") {
		t.Fatalf("cs-B = %+v, want evicted with semantic conflict", stB)
	}
}

func TestLandQueueEmptySingleItemAndReEnqueueEdgeCases(t *testing.T) {
	var failFirst atomic.Bool
	failFirst.Store(true)

	q := NewLandQueue(
		BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
			if len(batch) == 1 && batch[0].ChangesetID == "cs-flaky" && failFirst.Load() {
				return BatchValidationResult{Passed: false, FailureReason: "initial failure"}, nil
			}
			return BatchValidationResult{Passed: true}, nil
		}),
		nil,
		LandQueueConfig{MaxBatchSize: 4, BatchWindow: -1},
	)
	defer q.Close(context.Background())

	// Empty queue List & unknown Cancel/Status.
	if got := q.List(LandQueueKey{}, true); len(got) != 0 {
		t.Fatalf("empty queue List = %v, want empty", got)
	}
	if _, err := q.Status("missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Status(missing) err = %v, want ErrNotFound", err)
	}
	if _, err := q.Cancel("missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Cancel(missing) err = %v, want ErrNotFound", err)
	}

	// Single failing item -> evicted.
	ctx := context.Background()
	if _, err := q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "s1", ChangesetID: "cs-flaky"}); err != nil {
		t.Fatal(err)
	}
	st, err := q.Wait(ctx, "cs-flaky")
	if err != nil || st.State != LandStateEvicted || st.FailureReason != "initial failure" {
		t.Fatalf("single failing item = %+v, err=%v", st, err)
	}
	// Canceling already-terminal entry returns ErrLandEntryTerminal.
	if _, err := q.Cancel("cs-flaky"); !errors.Is(err, ErrLandEntryTerminal) {
		t.Fatalf("Cancel(terminal) err = %v, want ErrLandEntryTerminal", err)
	}

	// Re-enqueueing after eviction succeeds and lands once fixed!
	failFirst.Store(false)
	if _, err := q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "s1", ChangesetID: "cs-flaky", ExpectedCurrentPatchsetID: "ps2"}); err != nil {
		t.Fatalf("re-enqueue after eviction: %v", err)
	}
	st2, err := q.Wait(ctx, "cs-flaky")
	if err != nil || st2.State != LandStateLanded {
		t.Fatalf("re-enqueued item = %+v, err=%v, want landed", st2, err)
	}
}

func TestLandQueuePathCompatibilityAndNoStarvation(t *testing.T) {
	var (
		mu      sync.Mutex
		batches [][]string
	)
	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
		ids := make([]string, len(batch))
		for i, e := range batch {
			ids[i] = e.ChangesetID
		}
		mu.Lock()
		batches = append(batches, ids)
		mu.Unlock()
		return BatchValidationResult{Passed: true}, nil
	})

	q := NewLandQueue(validator, nil, LandQueueConfig{
		MaxBatchSize: 4,
		BatchWindow:  30 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	// cs-1 and cs-2 both touch /acme/a.go; cs-3 touches /acme/b.go; cs-4 touches /acme/a/sub.go.
	reqs := []LandRequest{
		{Account: "acme", Slice: "compat", ChangesetID: "cs-1", EditedPaths: []string{"/acme/a"}},
		{Account: "acme", Slice: "compat", ChangesetID: "cs-2", EditedPaths: []string{"/acme/a"}},
		{Account: "acme", Slice: "compat", ChangesetID: "cs-3", EditedPaths: []string{"/acme/b"}},
		{Account: "acme", Slice: "compat", ChangesetID: "cs-4", EditedPaths: []string{"/acme/a/sub.go"}},
	}
	for _, r := range reqs {
		if _, err := q.Enqueue(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for _, r := range reqs {
		st, err := q.Wait(waitCtx, r.ChangesetID)
		if err != nil || st.State != LandStateLanded {
			t.Fatalf("Wait(%s) = %+v, err=%v", r.ChangesetID, st, err)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	// Verify no single batch ever contained two overlapping changesets.
	for _, b := range batches {
		has1 := slices.Contains(b, "cs-1")
		has2 := slices.Contains(b, "cs-2")
		has4 := slices.Contains(b, "cs-4")
		if (has1 && has2) || (has1 && has4) || (has2 && has4) {
			t.Fatalf("overlapping paths scheduled in the same batch: %v (all batches=%v)", b, batches)
		}
	}
	// First batch should pair cs-1 with disjoint cs-3.
	if len(batches) < 3 || !slices.Equal(batches[0], []string{"cs-1", "cs-3"}) {
		t.Fatalf("expected first batch [cs-1 cs-3], got %v", batches)
	}
}

func TestLandQueueCancelMidValidationNeverLandsCanceledEntry(t *testing.T) {
	inValidation := make(chan struct{})
	releaseValidation := make(chan struct{})
	var firstCall sync.Once

	var (
		mu          sync.Mutex
		landedOrder []string
	)
	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
		firstCall.Do(func() {
			close(inValidation)
			<-releaseValidation
		})
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		mu.Lock()
		landedOrder = append(landedOrder, entry.ChangesetID)
		mu.Unlock()
		return "c-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize: 4,
		BatchWindow:  25 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	for _, id := range []string{"cs-1", "cs-2", "cs-3"} {
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "cancel",
			ChangesetID: id,
			EditedPaths: []string{"/acme/" + id + ".go"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Wait until the batch is actively inside ValidateBatch, then cancel cs-2!
	<-inValidation
	canceled, err := q.Cancel("cs-2")
	if err != nil {
		t.Fatalf("Cancel(cs-2): %v", err)
	}
	if canceled.State != LandStateCanceled {
		t.Fatalf("canceled state = %q, want canceled", canceled.State)
	}
	close(releaseValidation)

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st1, err := q.Wait(waitCtx, "cs-1")
	if err != nil || st1.State != LandStateLanded {
		t.Fatalf("cs-1 = %+v, err=%v", st1, err)
	}
	st3, err := q.Wait(waitCtx, "cs-3")
	if err != nil || st3.State != LandStateLanded {
		t.Fatalf("cs-3 = %+v, err=%v", st3, err)
	}
	st2, err := q.Status("cs-2")
	if err != nil || st2.State != LandStateCanceled {
		t.Fatalf("cs-2 = %+v, err=%v, want canceled", st2, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(landedOrder, "cs-2") {
		t.Fatalf("canceled cs-2 MUST NEVER be landed; landedOrder = %v", landedOrder)
	}
	slices.Sort(landedOrder)
	if !slices.Equal(landedOrder, []string{"cs-1", "cs-3"}) {
		t.Fatalf("landedOrder = %v, want [cs-1 cs-3]", landedOrder)
	}
}

func TestLandQueueLandFailureEvictsAndRescuesRemaining(t *testing.T) {
	var (
		mu          sync.Mutex
		landedOrder []string
	)
	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		if entry.ChangesetID == "cs-2" {
			return "", errors.New("external push conflict on cs-2")
		}
		mu.Lock()
		landedOrder = append(landedOrder, entry.ChangesetID)
		mu.Unlock()
		return "c-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize: 4,
		BatchWindow:  25 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	for _, id := range []string{"cs-1", "cs-2", "cs-3"} {
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "rescue",
			ChangesetID: id,
			EditedPaths: []string{"/acme/" + id + ".go"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st1, _ := q.Wait(waitCtx, "cs-1")
	st2, _ := q.Wait(waitCtx, "cs-2")
	st3, _ := q.Wait(waitCtx, "cs-3")

	if st1.State != LandStateLanded || st3.State != LandStateLanded {
		t.Fatalf("want cs-1 & cs-3 landed; got st1=%+v st3=%+v", st1, st3)
	}
	if st2.State != LandStateEvicted || !strings.Contains(st2.FailureReason, "external push conflict") {
		t.Fatalf("want cs-2 evicted with external push conflict; got %+v", st2)
	}
	mu.Lock()
	defer mu.Unlock()
	slices.Sort(landedOrder)
	if !slices.Equal(landedOrder, []string{"cs-1", "cs-3"}) {
		t.Fatalf("landedOrder = %v, want [cs-1 cs-3]", landedOrder)
	}
}

func TestLandQueueConcurrentEnqueuesCancelsAndCleanShutdownRace(t *testing.T) {
	q := NewLandQueue(
		BatchValidatorFunc(func(ctx context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
			select {
			case <-ctx.Done():
				return BatchValidationResult{}, ctx.Err()
			case <-time.After(2 * time.Millisecond):
			}
			for _, e := range batch {
				if strings.HasSuffix(e.ChangesetID, "-bad") {
					return BatchValidationResult{Passed: false, FailureReason: "bad changeset"}, nil
				}
			}
			return BatchValidationResult{Passed: true}, nil
		}),
		BatchLanderFunc(func(ctx context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "c-" + entry.ChangesetID, nil
		}),
		LandQueueConfig{
			MaxBatchSize: 4,
			BatchWindow:  5 * time.Millisecond,
		},
	)

	const numLanes = 4
	const perLane = 10
	var wg sync.WaitGroup
	ctx := context.Background()

	for lane := 0; lane < numLanes; lane++ {
		for j := 0; j < perLane; j++ {
			laneIdx, itemIdx := lane, j
			wg.Add(1)
			go func() {
				defer wg.Done()
				suffix := ""
				if itemIdx%4 == 3 {
					suffix = "-bad"
				}
				csID := fmt.Sprintf("lane%d-cs%d%s", laneIdx, itemIdx, suffix)
				_, err := q.Enqueue(ctx, LandRequest{
					Account:     "acme",
					Slice:       fmt.Sprintf("slice-%d", laneIdx),
					ChangesetID: csID,
					EditedPaths: []string{fmt.Sprintf("/acme/s%d/f%d.go", laneIdx, itemIdx)},
				})
				if err != nil {
					t.Errorf("Enqueue(%s): %v", csID, err)
					return
				}
				_, _ = q.Status(csID)
				_ = q.List(LandQueueKey{}, true)
				if itemIdx == 1 {
					_, _ = q.Cancel(csID)
				}
			}()
		}
	}
	wg.Wait()

	// Wait briefly for most items to process, then test clean Close under load.
	closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := q.Close(closeCtx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Enqueue after Close MUST fail with ErrLandQueueClosed.
	if _, err := q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "slice-0", ChangesetID: "after-close"}); !errors.Is(err, ErrLandQueueClosed) {
		t.Fatalf("Enqueue after Close err = %v, want ErrLandQueueClosed", err)
	}
}

func TestServiceLandQueueEndToEndWithChangesetAndCheckServices(t *testing.T) {
	mem, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "svc-landq", map[string]string{
		"/acme/.gitslice/config.yaml": `version: 2
checks:
  unit:
    required: true
    paths: ["svc-*/**"]
    runs_on: pool
    container:
      image: alpine
    run: "go test ./..."
`,
		"/acme/svc-1/a.go": "package s1\n",
		"/acme/svc-2/a.go": "package s2\n",
		"/acme/svc-3/a.go": "package s3\n",
	})
	defer cleanup()

	// Create 3 disjoint changesets: cs1 (passes CI), csBad (fails CI), cs2 (passes CI).
	cs1, ps1 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-1/a.go": "package s1\nconst V = 1\n",
	}, "good 1")
	passAllDispatchedChecks(t, ctx, handlers, cs1.Id, ps1.Id, nil)

	csBad, psBad := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-2/a.go": "package s2\nconst V = 1\n",
	}, "bad check")
	badRuns, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		ChangesetID: csBad.Id,
		PatchsetID:  psBad.Id,
		Limit:       10,
	})
	if err != nil || len(badRuns) == 0 {
		t.Fatalf("ListRuns(csBad) = %v, %v", badRuns, err)
	}
	badEpoch := badRuns[0].ExecutionEpoch
	if badRuns[0].Phase == "queued" {
		claimed, _, cerr := mem.Workflows.ClaimRunnerRun(ctx, badRuns[0].ID, "rnr_bad", "rnr_bad/inst", "wls_bad", 0, time.Minute, time.Minute)
		if cerr != nil {
			t.Fatal(cerr)
		}
		badEpoch = claimed.ExecutionEpoch
	}
	exitOne := 1
	if _, err := mem.Workflows.FinishRunAndPromoteStaged(ctx, badRuns[0].ID, badEpoch, "failure", "", &exitOne); err != nil {
		t.Fatal(err)
	}
	badFin, err := mem.Workflows.GetRun(ctx, badRuns[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	handlers.Workflow.Engine.OnRunFinalized(ctx, badFin)

	cs2, ps2 := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-3/a.go": "package s3\nconst V = 1\n",
	}, "good 2")
	passAllDispatchedChecks(t, ctx, handlers, cs2.Id, ps2.Id, nil)

	lq := NewServiceLandQueue(handlers.Changeset, handlers.Check, LandQueueConfig{
		MaxBatchSize: 6,
		BatchWindow:  25 * time.Millisecond,
	})
	defer lq.Close(context.Background())

	for _, item := range []struct {
		csID, psID string
	}{
		{cs1.Id, ps1.Id},
		{csBad.Id, psBad.Id},
		{cs2.Id, ps2.Id},
	} {
		entry, err := lq.Submit(ctx, item.csID, item.psID)
		if err != nil {
			t.Fatalf("Submit(%s): %v", item.csID, err)
		}
		if entry.SubmittedBy != "user_alice" || entry.Key.Account != sliceRef.Account || entry.Key.Slice != sliceRef.Slice || len(entry.EditedPaths) == 0 {
			t.Fatalf("entry not derived from stored changeset + auth: %+v", entry)
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st1, err := lq.Wait(waitCtx, cs1.Id)
	if err != nil {
		t.Fatal(err)
	}
	stBad, err := lq.Wait(waitCtx, csBad.Id)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := lq.Wait(waitCtx, cs2.Id)
	if err != nil {
		t.Fatal(err)
	}

	if st1.State != LandStateLanded {
		t.Fatalf("cs1 = %+v, want landed", st1)
	}
	if st2.State != LandStateLanded {
		t.Fatalf("cs2 = %+v, want landed", st2)
	}
	if stBad.State != LandStateEvicted || !strings.Contains(stBad.FailureReason, "unit") {
		t.Fatalf("csBad = %+v, want evicted due to unit check", stBad)
	}

	// Publish pending commits and verify both good changesets landed while bad did not!
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	}
	got1, _ := mem.Changesets.Get(ctx, cs1.Id)
	gotBad, _ := mem.Changesets.Get(ctx, csBad.Id)
	got2, _ := mem.Changesets.Get(ctx, cs2.Id)
	if got1.GetStatus() != "submitted" || got2.GetStatus() != "submitted" {
		t.Fatalf("want cs1 & cs2 submitted; got cs1=%q cs2=%q", got1.GetStatus(), got2.GetStatus())
	}
	if gotBad.GetStatus() != "draft" {
		t.Fatalf("want csBad still draft; got %q", gotBad.GetStatus())
	}
}

func TestLandQueueBisectRightHalfCanceledOnCloseAndVisibleInList(t *testing.T) {
	var calls atomic.Int32
	leftStarted := make(chan struct{})
	validator := BatchValidatorFunc(func(ctx context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
		n := calls.Add(1)
		if n == 1 {
			return BatchValidationResult{Passed: false, FailureReason: "combined tip failed"}, nil
		}
		if n == 2 {
			close(leftStarted)
			<-ctx.Done()
			return BatchValidationResult{}, ctx.Err()
		}
		return BatchValidationResult{Passed: true}, nil
	})
	q := NewLandQueue(validator, nil, LandQueueConfig{
		MaxBatchSize: 4,
		BatchWindow:  20 * time.Millisecond,
	})
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "a",
			Slice:       "s",
			ChangesetID: fmt.Sprintf("cs-%d", i),
			EditedPaths: []string{fmt.Sprintf("/a/p%d", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	<-leftStarted

	// All 4 active entries (both left half validating and right half bisecting)
	// MUST remain visible in List().
	visible := q.List(LandQueueKey{Account: "a", Slice: "s"}, false)
	if len(visible) != 4 {
		t.Fatalf("List() during left-half bisect returned %d active entries, want 4", len(visible))
	}

	if err := q.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// All 4 entries MUST reach LandStateCanceled so Wait() never hangs.
	for i := 0; i < 4; i++ {
		id := fmt.Sprintf("cs-%d", i)
		wctx, cancel := context.WithTimeout(ctx, time.Second)
		st, err := q.Wait(wctx, id)
		cancel()
		if err != nil {
			t.Fatalf("Wait(%s) after Close: %v", id, err)
		}
		if st.State != LandStateCanceled {
			t.Fatalf("%s state = %q, want canceled", id, st.State)
		}
	}
}

func TestLandQueueValidatorInfraErrorRequeuesAndNeverEvicts(t *testing.T) {
	// Subtest 1: transient DB error on first 2 attempts recovers on attempt 3 and lands all 4 entries.
	t.Run("recovers_after_transient_infra_error", func(t *testing.T) {
		var calls atomic.Int32
		validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
			if calls.Add(1) <= 2 {
				return BatchValidationResult{}, errors.New("db: connection reset")
			}
			return BatchValidationResult{Passed: true}, nil
		})
		q := NewLandQueue(validator, nil, LandQueueConfig{
			MaxBatchSize:         4,
			BatchWindow:          15 * time.Millisecond,
			MaxInfraRetries:      3,
			InfraRetryBackoff:    5 * time.Millisecond,
			InfraRetryMaxBackoff: 15 * time.Millisecond,
		})
		defer q.Close(context.Background())
		ctx := context.Background()
		for i := 0; i < 4; i++ {
			if _, err := q.Enqueue(ctx, LandRequest{
				Account:     "a",
				Slice:       "s",
				ChangesetID: fmt.Sprintf("cs-%d", i),
				EditedPaths: []string{fmt.Sprintf("/a/p%d", i)},
			}); err != nil {
				t.Fatal(err)
			}
		}
		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for i := 0; i < 4; i++ {
			st, err := q.Wait(wctx, fmt.Sprintf("cs-%d", i))
			if err != nil || st.State != LandStateLanded {
				t.Fatalf("cs-%d = %+v, err=%v, want landed after transient recovery", i, st, err)
			}
		}
	})

	// Subtest 2: persistent infra error exhausts MaxInfraRetries -> ends as LandStateErrored (NEVER evicted!).
	t.Run("exhausted_infra_error_ends_errored_not_evicted", func(t *testing.T) {
		var calls atomic.Int32
		validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
			calls.Add(1)
			return BatchValidationResult{}, errors.New("db: connection reset")
		})
		q := NewLandQueue(validator, nil, LandQueueConfig{
			MaxBatchSize:         4,
			BatchWindow:          15 * time.Millisecond,
			MaxInfraRetries:      2,
			InfraRetryBackoff:    5 * time.Millisecond,
			InfraRetryMaxBackoff: 10 * time.Millisecond,
		})
		defer q.Close(context.Background())
		ctx := context.Background()
		for i := 0; i < 4; i++ {
			if _, err := q.Enqueue(ctx, LandRequest{
				Account:     "a",
				Slice:       "s",
				ChangesetID: fmt.Sprintf("cs-%d", i),
				EditedPaths: []string{fmt.Sprintf("/a/p%d", i)},
			}); err != nil {
				t.Fatal(err)
			}
		}
		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for i := 0; i < 4; i++ {
			st, err := q.Wait(wctx, fmt.Sprintf("cs-%d", i))
			if err != nil {
				t.Fatalf("Wait(cs-%d): %v", i, err)
			}
			if st.State == LandStateEvicted {
				t.Fatalf("cs-%d MUST NOT be evicted on infra error; got %+v", i, st)
			}
			if st.State != LandStateErrored {
				t.Fatalf("cs-%d state = %q, want errored", i, st.State)
			}
		}
		// Must NOT bisect on infra errors: 1 initial attempt + 2 retries = 3 calls total.
		if got := calls.Load(); got != 3 {
			t.Fatalf("validator calls = %d, want 3 (no bisection on infra errors)", got)
		}
	})
}

func TestServiceLandQueueAuthorizationRejectsUnauthenticated(t *testing.T) {
	_, handlers, ctx, sliceRef, baseCommit, cleanup := setupCarryoverTestEnv(t, "svc-authz", map[string]string{
		"/acme/svc-1/a.go": "package s1\n",
	})
	defer cleanup()

	cs, ps := createDraftWithEditsForHotMergeTest(t, ctx, handlers, sliceRef, baseCommit, map[string]string{
		"/acme/svc-1/a.go": "package s1\nconst X = 1\n",
	}, "authz check")

	lq := NewServiceLandQueue(handlers.Changeset, handlers.Check, LandQueueConfig{MaxBatchSize: 4, BatchWindow: -1})
	defer lq.Close(context.Background())

	// Unauthenticated context MUST be rejected.
	if _, err := lq.Submit(context.Background(), cs.Id, ps.Id); err == nil {
		t.Fatal("expected unauthenticated Submit to fail")
	}
}

func TestLandQueueReapsIdleLaneAndRespawns(t *testing.T) {
	q := NewLandQueue(nil, nil, LandQueueConfig{
		MaxBatchSize:    2,
		BatchWindow:     -1,
		LaneIdleTimeout: 25 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	if _, err := q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "idle", ChangesetID: "cs-1", EditedPaths: []string{"/acme/a"}}); err != nil {
		t.Fatal(err)
	}
	if st, err := q.Wait(ctx, "cs-1"); err != nil || st.State != LandStateLanded {
		t.Fatalf("cs-1 = %+v, err=%v", st, err)
	}

	// Wait for idle lane to be reaped.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		q.mu.Lock()
		n := len(q.lanes)
		q.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	q.mu.Lock()
	remaining := len(q.lanes)
	q.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected idle lane to be reaped, still have %d lane(s)", remaining)
	}

	// Enqueueing again on the same key transparently respawns the lane and lands!
	if _, err := q.Enqueue(ctx, LandRequest{Account: "acme", Slice: "idle", ChangesetID: "cs-2", EditedPaths: []string{"/acme/b"}}); err != nil {
		t.Fatal(err)
	}
	if st, err := q.Wait(ctx, "cs-2"); err != nil || st.State != LandStateLanded {
		t.Fatalf("cs-2 after lane respawn = %+v, err=%v", st, err)
	}
}

func TestLandQueueParallelDisjointLanding(t *testing.T) {
	const batchSize = 12
	var (
		active        atomic.Int32
		maxConcurrent atomic.Int32
		reachedFour   = make(chan struct{})
		releaseOnce   sync.Once
	)
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= 4 {
			releaseOnce.Do(func() { close(reachedFour) })
		}
		select {
		case <-reachedFour:
		case <-time.After(2 * time.Second):
		}
		return "c-" + entry.ChangesetID, nil
	})

	q := NewLandQueue(nil, lander, LandQueueConfig{
		MaxBatchSize: batchSize,
		BatchWindow:  30 * time.Millisecond,
	})
	defer q.Close(context.Background())

	ctx := context.Background()
	for i := 0; i < batchSize; i++ {
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "parallel",
			ChangesetID: fmt.Sprintf("cs-%02d", i),
			EditedPaths: []string{fmt.Sprintf("/acme/p%02d/file.go", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}

	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for i := 0; i < batchSize; i++ {
		st, err := q.Wait(wctx, fmt.Sprintf("cs-%02d", i))
		if err != nil || st.State != LandStateLanded {
			t.Fatalf("cs-%02d = %+v, err=%v", i, st, err)
		}
	}
	peak := maxConcurrent.Load()
	if peak < 4 {
		t.Fatalf("peak concurrent LandEntry calls = %d, want >= 4", peak)
	}
	if peak > landBatchConcurrency {
		t.Fatalf("peak concurrent LandEntry calls = %d, exceeded limit %d", peak, landBatchConcurrency)
	}
}

func TestLandQueueCloseLetsInFlightBatchFinish(t *testing.T) {
	t.Run("drains_in_flight_and_cancels_queued", func(t *testing.T) {
		inLanding := make(chan struct{})
		releaseLanding := make(chan struct{})
		var landingCount atomic.Int32

		lander := BatchLanderFunc(func(ctx context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
			if landingCount.Add(1) == 2 {
				close(inLanding)
			}
			select {
			case <-releaseLanding:
				return "c-" + entry.ChangesetID, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})

		q := NewLandQueue(nil, lander, LandQueueConfig{
			MaxBatchSize: 2,
			BatchWindow:  20 * time.Millisecond,
		})

		ctx := context.Background()
		for _, id := range []string{"cs-1", "cs-2", "cs-3"} {
			if _, err := q.Enqueue(ctx, LandRequest{
				Account:     "acme",
				Slice:       "drain",
				ChangesetID: id,
				EditedPaths: []string{"/acme/" + id + ".go"},
			}); err != nil {
				t.Fatal(err)
			}
		}

		// Wait until batch 1 (cs-1, cs-2) is actively landing while cs-3 stays queued.
		<-inLanding

		closeDone := make(chan error, 1)
		go func() {
			closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			closeDone <- q.Close(closeCtx)
		}()

		// Give Close() time to enter wait state and verify in-flight landing isn't aborted immediately.
		time.Sleep(30 * time.Millisecond)
		close(releaseLanding)

		if err := <-closeDone; err != nil {
			t.Fatalf("Close: %v", err)
		}

		st1, _ := q.Status("cs-1")
		st2, _ := q.Status("cs-2")
		st3, _ := q.Status("cs-3")
		if st1.State != LandStateLanded || st2.State != LandStateLanded {
			t.Fatalf("in-flight batch must finish landing: cs-1=%+v cs-2=%+v", st1, st2)
		}
		if st3.State != LandStateCanceled {
			t.Fatalf("queued entry after Close must be canceled, got %+v", st3)
		}
	})

	t.Run("cancels_in_flight_when_close_ctx_expires", func(t *testing.T) {
		started := make(chan struct{})
		canceled := make(chan struct{})
		lander := BatchLanderFunc(func(ctx context.Context, _ LandQueueKey, _ LandEntry) (string, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return "", ctx.Err()
		})
		q := NewLandQueue(nil, lander, LandQueueConfig{MaxBatchSize: 1, BatchWindow: -1})
		if _, err := q.Enqueue(context.Background(), LandRequest{
			Account: "acme", Slice: "timeout", ChangesetID: "cs-stuck", EditedPaths: []string{"/acme/a.go"},
		}); err != nil {
			t.Fatal(err)
		}
		<-started

		shortCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		if err := q.Close(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close(shortCtx) = %v, want context.DeadlineExceeded", err)
		}
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("in-flight LandEntry context was not canceled after Close ctx expired")
		}
	})
}

type failingRunnerStore struct {
	storage.RunnerStore
	calls atomic.Int32
}

func (f *failingRunnerStore) RegisterRunner(ctx context.Context, in storage.RunnerInput) (*corev1.Runner, error) {
	f.calls.Add(1)
	return f.RunnerStore.RegisterRunner(ctx, in)
}

func (f *failingRunnerStore) SetRunnerStatus(ctx context.Context, runnerID, st string) error {
	f.calls.Add(1)
	return f.RunnerStore.SetRunnerStatus(ctx, runnerID, st)
}

func (f *failingRunnerStore) SetRunnerStandby(ctx context.Context, runnerID string, until time.Time) error {
	f.calls.Add(1)
	return f.RunnerStore.SetRunnerStandby(ctx, runnerID, until)
}

func TestStandbyPollIdleGateSkipsSQL(t *testing.T) {
	mem, _ := newMemoryHandlers()
	spyRunners := &failingRunnerStore{RunnerStore: mem.Runners}
	gate := activity.NewIdle(time.Minute)
	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    spyRunners,
		Workflows:  mem.Workflows,
	}, mem.Objects, nil, Options{
		ActivityGate: gate,
	})

	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	// While gate is asleep, StandbyPoll must return Pending: false with zero SQL calls.
	resp, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name:    "ci-idle",
		Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("StandbyPoll while idle: %v", err)
	}
	if resp.GetPending() {
		t.Fatalf("StandbyPoll while idle Pending = true, want false")
	}
	if resp.GetPollAfterMs() <= 0 {
		t.Fatalf("StandbyPoll while idle PollAfterMs = %d, want > 0", resp.GetPollAfterMs())
	}
	if got := spyRunners.calls.Load(); got != 0 {
		t.Fatalf("StandbyPoll while idle made %d RunnerStore calls, want 0", got)
	}

	// Once traffic wakes the gate, StandbyPoll registers and queries SQL normally.
	gate.Begin()()
	respAwake, err := handlers.Runner.StandbyPoll(ctx, &corev1.StandbyPollRequest{
		Name:    "ci-idle",
		Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("StandbyPoll while awake: %v", err)
	}
	if respAwake.GetRunnerId() == "" || spyRunners.calls.Load() == 0 {
		t.Fatalf("StandbyPoll while awake did not register runner: resp=%+v calls=%d", respAwake, spyRunners.calls.Load())
	}
}

func TestRunnerIdleHeartbeatDefersSQLWhenGateAsleep(t *testing.T) {
	mem, _ := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	runner, err := mem.Runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice", Account: "acme", Name: "sleep-runner", Runtime: workflowRunnerRuntime,
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	spyRunners := &failingRunnerStore{RunnerStore: mem.Runners}
	gate := activity.NewIdle(time.Minute)
	handlers := New(Stores{
		Auth:       mem.Auth,
		Blobs:      mem.Blobs,
		Changesets: mem.Changesets,
		Repository: mem.Repository,
		Slices:     mem.Slices,
		Runners:    spyRunners,
		Workflows:  mem.Workflows,
	}, mem.Objects, nil, Options{
		ActivityGate: gate,
	})

	conn := &runnerhub.DaemonConn{DaemonID: runner.Id, Instance: runner.Id + "/1"}
	now := time.Now()

	// Even past idleRunnerStatusEvery, an asleep explicit gate with no active runs defers SQL writes.
	next, _ := handlers.Runner.runnerHeartbeat(ctx, runner.Id, conn, nil, time.Time{}, now)
	if !next.IsZero() || spyRunners.calls.Load() != 0 {
		t.Fatalf("idle heartbeat with asleep gate wrote SQL: next=%v calls=%d", next, spyRunners.calls.Load())
	}
	next2, _ := handlers.Runner.runnerHeartbeat(ctx, runner.Id, conn, nil, now, now.Add(2*idleRunnerStatusEvery))
	if !next2.Equal(now) || spyRunners.calls.Load() != 0 {
		t.Fatalf("hourly heartbeat with asleep gate wrote SQL: next=%v calls=%d", next2, spyRunners.calls.Load())
	}

	// Active runs still renew SQL status even while gate is asleep.
	conn.TrackRun("run_active")
	nextRun, _ := handlers.Runner.runnerHeartbeat(ctx, runner.Id, conn, nil, now, now.Add(3*idleRunnerStatusEvery))
	conn.UntrackRun("run_active")
	if !nextRun.IsZero() || spyRunners.calls.Load() == 0 {
		t.Fatalf("heartbeat with active run should write SQL: next=%v calls=%d", nextRun, spyRunners.calls.Load())
	}

	// Waking the gate resumes normal SQL heartbeat updates.
	beforeWake := spyRunners.calls.Load()
	gate.Begin()()
	nextAwake, _ := handlers.Runner.runnerHeartbeat(ctx, runner.Id, conn, nil, time.Time{}, now.Add(4*idleRunnerStatusEvery))
	if !nextAwake.IsZero() || spyRunners.calls.Load() <= beforeWake {
		t.Fatalf("heartbeat after gate wake did not write SQL: next=%v before=%d after=%d", nextAwake, beforeWake, spyRunners.calls.Load())
	}
}

func TestLandQueueDurableCrashRecovery(t *testing.T) {
	ctx := context.Background()
	store := memory.NewLandQueueStore()
	coord := memory.New().Coordinator

	inValidating := make(chan struct{})
	var validateOnce sync.Once
	blockingValidator := BatchValidatorFunc(func(vctx context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
		validateOnce.Do(func() { close(inValidating) })
		<-vctx.Done()
		return BatchValidationResult{}, vctx.Err()
	})
	var landedOnQ1 atomic.Int32
	q1Lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		landedOnQ1.Add(1)
		return "q1-" + entry.ChangesetID, nil
	})

	// 1. Enqueue two entries on Q1; wait until Q1 is mid-validating cs-1.
	q1 := NewLandQueue(blockingValidator, q1Lander, LandQueueConfig{
		MaxBatchSize: 1,
		BatchWindow:  -1,
		Store:        store,
		Coordinator:  coord,
		NodeID:       "replica-crashed",
	})
	e1, err := q1.Enqueue(ctx, LandRequest{
		Account:                   "acme",
		Slice:                     "payment",
		ChangesetID:               "cs-crash-1",
		ExpectedCurrentPatchsetID: "ps-1",
		EditedPaths:               []string{"/acme/payment/a.go"},
		SubmittedBy:               "user_alice",
	})
	if err != nil {
		t.Fatalf("Enqueue(cs-crash-1): %v", err)
	}
	<-inValidating

	e2, err := q1.Enqueue(ctx, LandRequest{
		Account:                   "acme",
		Slice:                     "payment",
		ChangesetID:               "cs-crash-2",
		ExpectedCurrentPatchsetID: "ps-2",
		EditedPaths:               []string{"/acme/payment/b.go"},
		SubmittedBy:               "user_bob",
	})
	if err != nil {
		t.Fatalf("Enqueue(cs-crash-2): %v", err)
	}

	// Verify Store persisted cs-crash-1 as validating and cs-crash-2 as queued.
	persisted1, err := store.GetLandQueueEntry(ctx, e1.ID)
	if err != nil || persisted1.State != storage.LandQueueStateValidating {
		t.Fatalf("store.Get(e1) = %+v, err=%v (want validating)", persisted1, err)
	}
	persisted2, err := store.GetLandQueueEntry(ctx, e2.ID)
	if err != nil || persisted2.State != storage.LandQueueStateQueued {
		t.Fatalf("store.Get(e2) = %+v, err=%v (want queued)", persisted2, err)
	}

	// 2. Simulate crash/deploy shutdown of Q1 mid-validating.
	if err := q1.Close(ctx); err != nil {
		t.Fatalf("q1.Close: %v", err)
	}
	if landedOnQ1.Load() != 0 {
		t.Fatalf("expected 0 landings on crashed Q1, got %d", landedOnQ1.Load())
	}

	// Store MUST still have both entries active (not canceled by shutdown!).
	activeAfterCrash, err := store.ListActiveLandQueueEntries(ctx)
	if err != nil || len(activeAfterCrash) != 2 {
		t.Fatalf("ListActiveLandQueueEntries after crash = %+v, err=%v (want 2)", activeAfterCrash, err)
	}

	// 3. Start a brand-new LandQueue instance Q2 with the same Store & Coordinator,
	//    call Recover, and verify both entries reset/requeue and land cleanly.
	var (
		mu             sync.Mutex
		landedSubjects = map[string]string{}
	)
	q2Lander := BatchLanderFunc(func(lctx context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		subj, _ := authctx.SubjectID(lctx)
		mu.Lock()
		landedSubjects[entry.ChangesetID] = subj
		mu.Unlock()
		return "commit-" + entry.ChangesetID, nil
	})
	q2 := NewLandQueue(nil, q2Lander, LandQueueConfig{
		MaxBatchSize: 4,
		BatchWindow:  10 * time.Millisecond,
		Store:        store,
		Coordinator:  coord,
		NodeID:       "replica-recovered",
	})
	defer q2.Close(context.Background())

	recovered, err := q2.Recover(ctx)
	if err != nil {
		t.Fatalf("q2.Recover: %v", err)
	}
	if recovered != 2 {
		t.Fatalf("q2.Recover = %d, want 2", recovered)
	}

	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	st1, err := q2.Wait(wctx, "cs-crash-1")
	if err != nil || st1.State != LandStateLanded || st1.CommitID != "commit-cs-crash-1" {
		t.Fatalf("Wait(cs-crash-1) = %+v, err=%v", st1, err)
	}
	st2, err := q2.Wait(wctx, "cs-crash-2")
	if err != nil || st2.State != LandStateLanded || st2.CommitID != "commit-cs-crash-2" {
		t.Fatalf("Wait(cs-crash-2) = %+v, err=%v", st2, err)
	}

	// Verify submitter identity was restored from persisted SubmittedBy!
	mu.Lock()
	if landedSubjects["cs-crash-1"] != "user_alice" || landedSubjects["cs-crash-2"] != "user_bob" {
		t.Fatalf("recovered lander subjects = %v, want alice/bob", landedSubjects)
	}
	mu.Unlock()

	// Verify Store and cluster-wide Get/Status/List reflect landed terminal state.
	for _, want := range []LandEntry{st1, st2} {
		gotStore, err := store.GetLandQueueEntry(ctx, want.ID)
		if err != nil || gotStore.State != storage.LandQueueStateLanded || gotStore.CommitID != want.CommitID || gotStore.FinishedAt == nil {
			t.Fatalf("store.Get(%s) = %+v, err=%v", want.ID, gotStore, err)
		}
		gotByID, err := q2.Get(want.ID)
		if err != nil || gotByID.State != LandStateLanded {
			t.Fatalf("q2.Get(%s) = %+v, err=%v", want.ID, gotByID, err)
		}
	}
	remainingActive, err := store.ListActiveLandQueueEntries(ctx)
	if err != nil || len(remainingActive) != 0 {
		t.Fatalf("expected 0 active entries after recovery landed, got %+v (err=%v)", remainingActive, err)
	}
}

func TestLandQueueMultiReplicaLeaseExclusionAndClusterReads(t *testing.T) {
	ctx := context.Background()
	store := memory.NewLandQueueStore()
	coord := memory.New().Coordinator
	laneKey := LandQueueKey{Account: "acme", Slice: "shared", TargetRef: storage.DefaultTargetRef}

	var (
		inFlight     atomic.Int32
		maxInFlight  atomic.Int32
		landCountsMu sync.Mutex
		landCounts   = map[string]int{}
		validateHold = make(chan struct{})
		firstEntered = make(chan struct{})
		firstOnce    sync.Once
	)
	recordConcurrency := func() func() {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		return func() { inFlight.Add(-1) }
	}

	validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
		done := recordConcurrency()
		defer done()
		firstOnce.Do(func() { close(firstEntered) })
		<-validateHold
		time.Sleep(15 * time.Millisecond)
		return BatchValidationResult{Passed: true}, nil
	})
	lander := BatchLanderFunc(func(_ context.Context, _ LandQueueKey, entry LandEntry) (string, error) {
		done := recordConcurrency()
		defer done()
		landCountsMu.Lock()
		landCounts[entry.ChangesetID]++
		landCountsMu.Unlock()
		time.Sleep(10 * time.Millisecond)
		return "c-" + entry.ChangesetID, nil
	})

	replicaA := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize:      1,
		BatchWindow:       -1,
		Store:             store,
		Coordinator:       coord,
		NodeID:            "replica-a",
		LeaseTTL:          30 * time.Second,
		LeaseRetryBackoff: 15 * time.Millisecond,
	})
	defer replicaA.Close(context.Background())

	replicaB := NewLandQueue(validator, lander, LandQueueConfig{
		MaxBatchSize:      1,
		BatchWindow:       -1,
		Store:             store,
		Coordinator:       coord,
		NodeID:            "replica-b",
		LeaseTTL:          30 * time.Second,
		LeaseRetryBackoff: 15 * time.Millisecond,
	})
	defer replicaB.Close(context.Background())

	// Enqueue cs-a on replicaA (acquires lane lease and blocks inside validator).
	entryA, err := replicaA.Enqueue(ctx, LandRequest{
		Account:     laneKey.Account,
		Slice:       laneKey.Slice,
		ChangesetID: "cs-a",
		EditedPaths: []string{"/acme/shared/a.go"},
		SubmittedBy: "user_alice",
	})
	if err != nil {
		t.Fatalf("replicaA.Enqueue(cs-a): %v", err)
	}
	<-firstEntered

	// Enqueue cs-b on replicaB on the SAME lane while replicaA holds the lease.
	entryB, err := replicaB.Enqueue(ctx, LandRequest{
		Account:     laneKey.Account,
		Slice:       laneKey.Slice,
		ChangesetID: "cs-b",
		EditedPaths: []string{"/acme/shared/b.go"},
		SubmittedBy: "user_bob",
	})
	if err != nil {
		t.Fatalf("replicaB.Enqueue(cs-b): %v", err)
	}

	// Periodic Recover on replicaB while replicaA holds the lane lease MUST NOT
	// clobber cs-a's validating state or double-process it.
	if _, err := replicaB.Recover(ctx); err != nil {
		t.Fatalf("replicaB.Recover while replicaA active: %v", err)
	}

	// Give replicaB time to attempt lease acquisition and back off.
	time.Sleep(50 * time.Millisecond)
	if peak := maxInFlight.Load(); peak != 1 {
		t.Fatalf("concurrent active workers on same lane = %d, want 1 (lease exclusion violated)", peak)
	}

	// Cluster-wide reads from replicaB MUST see replicaA's cs-a entry!
	stAFromB, err := replicaB.Status("cs-a")
	if err != nil || stAFromB.ID != entryA.ID || stAFromB.State != LandStateValidating {
		t.Fatalf("replicaB.Status(cs-a) = %+v, err=%v (want validating)", stAFromB, err)
	}
	getAFromB, err := replicaB.Get(entryA.ID)
	if err != nil || getAFromB.ChangesetID != "cs-a" {
		t.Fatalf("replicaB.Get(entryA) = %+v, err=%v", getAFromB, err)
	}
	listFromB := replicaB.List(laneKey, false)
	if len(listFromB) != 2 {
		t.Fatalf("replicaB.List(active) len = %d, want 2 (entries=%+v)", len(listFromB), listFromB)
	}

	// Release validator; both replicas finish sequentially without ever overlapping.
	close(validateHold)

	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	finA, err := replicaB.Wait(wctx, "cs-a")
	if err != nil || finA.State != LandStateLanded {
		t.Fatalf("replicaB.Wait(cs-a) = %+v, err=%v", finA, err)
	}
	finB, err := replicaA.Wait(wctx, "cs-b")
	if err != nil || finB.State != LandStateLanded || finB.ID != entryB.ID {
		t.Fatalf("replicaA.Wait(cs-b) = %+v, err=%v", finB, err)
	}

	if peak := maxInFlight.Load(); peak != 1 {
		t.Fatalf("max concurrent workers on same lane = %d, want 1", peak)
	}
	landCountsMu.Lock()
	if landCounts["cs-a"] != 1 || landCounts["cs-b"] != 1 {
		t.Fatalf("unexpected land counts = %v, want exactly 1 each", landCounts)
	}
	landCountsMu.Unlock()

	// Verify cross-replica Cancel stops a queued entry before it lands.
	cancelBlock := make(chan struct{})
	enteredCancel := make(chan struct{})
	qBlock := NewLandQueue(BatchValidatorFunc(func(vctx context.Context, _ LandQueueKey, _ []LandEntry) (BatchValidationResult, error) {
		close(enteredCancel)
		select {
		case <-cancelBlock:
			return BatchValidationResult{Passed: true}, nil
		case <-vctx.Done():
			return BatchValidationResult{}, vctx.Err()
		}
	}), lander, LandQueueConfig{
		MaxBatchSize: 1,
		BatchWindow:  -1,
		Store:        store,
		Coordinator:  coord,
		NodeID:       "replica-cancel-a",
	})
	defer qBlock.Close(context.Background())

	qCancelPeer := NewLandQueue(nil, lander, LandQueueConfig{
		Store:       store,
		Coordinator: coord,
		NodeID:      "replica-cancel-b",
	})
	defer qCancelPeer.Close(context.Background())

	if _, err := qBlock.Enqueue(ctx, LandRequest{
		Account:     "acme",
		Slice:       "cancel-lane",
		ChangesetID: "cs-xrep-cancel",
		EditedPaths: []string{"/acme/cancel-lane/a.go"},
	}); err != nil {
		t.Fatalf("Enqueue(cs-xrep-cancel): %v", err)
	}
	<-enteredCancel
	canceledEntry, err := qCancelPeer.Cancel("cs-xrep-cancel")
	if err != nil || canceledEntry.State != LandStateCanceled {
		t.Fatalf("peer Cancel = %+v, err=%v (want canceled)", canceledEntry, err)
	}
	close(cancelBlock)
	stCanceled, err := qBlock.Wait(wctx, "cs-xrep-cancel")
	if err != nil || stCanceled.State != LandStateCanceled {
		t.Fatalf("Wait after peer Cancel = %+v, err=%v (want canceled)", stCanceled, err)
	}
	landCountsMu.Lock()
	if landCounts["cs-xrep-cancel"] != 0 {
		t.Fatalf("cross-replica canceled entry must never land, got count=%d", landCounts["cs-xrep-cancel"])
	}
	landCountsMu.Unlock()
}

func TestLandQueuePendingChecksBackoffAndValidationAttempts(t *testing.T) {
	t.Run("config_defaults", func(t *testing.T) {
		def := normalizeLandQueueConfig(LandQueueConfig{})
		if def.PendingChecksBackoff != defaultLandPendingChecksBackoff {
			t.Fatalf("default PendingChecksBackoff = %v, want %v", def.PendingChecksBackoff, defaultLandPendingChecksBackoff)
		}
		defExplicitInfra := normalizeLandQueueConfig(LandQueueConfig{InfraRetryBackoff: defaultLandInfraRetryBackoff})
		if defExplicitInfra.PendingChecksBackoff != defaultLandPendingChecksBackoff {
			t.Fatalf("PendingChecksBackoff with default InfraRetryBackoff = %v, want %v", defExplicitInfra.PendingChecksBackoff, defaultLandPendingChecksBackoff)
		}
		fastTest := normalizeLandQueueConfig(LandQueueConfig{InfraRetryBackoff: 10 * time.Millisecond})
		if fastTest.PendingChecksBackoff != 10*time.Millisecond {
			t.Fatalf("PendingChecksBackoff with custom 10ms InfraRetryBackoff = %v, want 10ms", fastTest.PendingChecksBackoff)
		}
		explicit := normalizeLandQueueConfig(LandQueueConfig{
			InfraRetryBackoff:    10 * time.Millisecond,
			PendingChecksBackoff: 500 * time.Millisecond,
		})
		if explicit.PendingChecksBackoff != 500*time.Millisecond {
			t.Fatalf("explicit PendingChecksBackoff = %v, want 500ms", explicit.PendingChecksBackoff)
		}
	})

	t.Run("does_not_inflate_validation_attempts_and_preserves_waiting_reason", func(t *testing.T) {
		const waitReason = `waiting for required check "src/test" (running)`
		var calls atomic.Int32
		checkedQueued := make(chan struct{})
		releasePass := make(chan struct{})
		var observedOnce sync.Once

		validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
			n := calls.Add(1)
			if n <= 5 {
				return BatchValidationResult{
					Passed:            false,
					PendingChecks:     true,
					FailedChangesetID: batch[0].ChangesetID,
					FailureReason:     waitReason,
				}, nil
			}
			if n == 6 {
				observedOnce.Do(func() { close(checkedQueued) })
				<-releasePass
				return BatchValidationResult{
					Passed:            false,
					PendingChecks:     true,
					FailedChangesetID: batch[0].ChangesetID,
					FailureReason:     waitReason,
				}, nil
			}
			return BatchValidationResult{Passed: true}, nil
		})

		q := NewLandQueue(validator, nil, LandQueueConfig{
			MaxBatchSize:         4,
			BatchWindow:          -1,
			PendingChecksBackoff: 5 * time.Millisecond,
		})
		defer q.Close(context.Background())

		ctx := context.Background()
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:       "acme",
			Slice:         "pending-checks",
			ChangesetID:   "cs-wait",
			EditedPaths:   []string{"/acme/a.go"},
			WaitForChecks: true,
		}); err != nil {
			t.Fatal(err)
		}

		// Wait until at least 5 pending-check retries have completed.
		select {
		case <-checkedQueued:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for pending-check retries (calls=%d)", calls.Load())
		}

		mid, err := q.Status("cs-wait")
		if err != nil {
			t.Fatalf("Status(cs-wait): %v", err)
		}
		if mid.ValidationAttempts > 1 {
			t.Fatalf("ValidationAttempts inflated to %d across %d pending-check polls, want <= 1", mid.ValidationAttempts, calls.Load())
		}
		if mid.FailureReason != waitReason {
			t.Fatalf("FailureReason while waiting = %q, want %q", mid.FailureReason, waitReason)
		}

		close(releasePass)

		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		fin, err := q.Wait(wctx, "cs-wait")
		if err != nil {
			t.Fatalf("Wait(cs-wait): %v", err)
		}
		if fin.State != LandStateLanded {
			t.Fatalf("final state = %+v, want landed", fin)
		}
		if fin.ValidationAttempts != 1 {
			t.Fatalf("final ValidationAttempts = %d after %d pending-check polls, want 1", fin.ValidationAttempts, calls.Load())
		}
		if fin.FailureReason != "" {
			t.Fatalf("final FailureReason = %q, want empty after landing", fin.FailureReason)
		}
	})

	t.Run("multi_entry_batch_requeues_waiting_without_inflating_attempts", func(t *testing.T) {
		var readyToPass atomic.Bool
		var waitChecks atomic.Int32
		allQueued := make(chan struct{})
		var gateOnce sync.Once

		validator := BatchValidatorFunc(func(_ context.Context, _ LandQueueKey, batch []LandEntry) (BatchValidationResult, error) {
			gateOnce.Do(func() { <-allQueued })
			for _, e := range batch {
				if e.ChangesetID == "cs-wait" && !readyToPass.Load() {
					waitChecks.Add(1)
					return BatchValidationResult{
						Passed:            false,
						PendingChecks:     true,
						FailedChangesetID: "cs-wait",
						FailureReason:     `waiting for required check "src/e2e" (running)`,
					}, nil
				}
			}
			return BatchValidationResult{Passed: true}, nil
		})

		q := NewLandQueue(validator, nil, LandQueueConfig{
			MaxBatchSize:         4,
			BatchWindow:          20 * time.Millisecond,
			PendingChecksBackoff: 5 * time.Millisecond,
		})
		defer q.Close(context.Background())

		ctx := context.Background()
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:       "acme",
			Slice:         "pending-multi",
			ChangesetID:   "cs-wait",
			EditedPaths:   []string{"/acme/wait.go"},
			WaitForChecks: true,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Enqueue(ctx, LandRequest{
			Account:     "acme",
			Slice:       "pending-multi",
			ChangesetID: "cs-ready",
			EditedPaths: []string{"/acme/ready.go"},
		}); err != nil {
			t.Fatal(err)
		}
		close(allQueued)

		wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		stReady, err := q.Wait(wctx, "cs-ready")
		if err != nil || stReady.State != LandStateLanded {
			t.Fatalf("cs-ready = %+v, err=%v, want landed", stReady, err)
		}
		if stReady.ValidationAttempts != 1 {
			t.Fatalf("cs-ready ValidationAttempts = %d, want 1", stReady.ValidationAttempts)
		}

		// Wait for cs-wait to cycle through a few pending polls while queued.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && waitChecks.Load() < 3 {
			time.Sleep(5 * time.Millisecond)
		}
		stWaiting, err := q.Status("cs-wait")
		if err != nil {
			t.Fatalf("Status(cs-wait): %v", err)
		}
		if stWaiting.FailureReason != `waiting for required check "src/e2e" (running)` {
			t.Fatalf("cs-wait FailureReason = %q, want waiting reason", stWaiting.FailureReason)
		}

		readyToPass.Store(true)
		stWaitDone, err := q.Wait(wctx, "cs-wait")
		if err != nil || stWaitDone.State != LandStateLanded {
			t.Fatalf("cs-wait final = %+v, err=%v, want landed", stWaitDone, err)
		}
		if stWaitDone.ValidationAttempts != 1 {
			t.Fatalf("cs-wait ValidationAttempts = %d, want 1", stWaitDone.ValidationAttempts)
		}
		if stWaitDone.FailureReason != "" {
			t.Fatalf("cs-wait FailureReason = %q, want empty", stWaitDone.FailureReason)
		}
	})
}

func TestServiceBatchValidatorFailsFastOnLaterFailedCheck(t *testing.T) {
	ctx := subjectCtx("user_alice")
	mem, h := newSliceMemberHandlers(t)
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	baseCommit := commitSliceFile(t, ctx, h, mem, sliceRef, "/acme/payment/.gitslice/config.yaml", `version: 2
checks:
  build:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    container:
      image: alpine
    run: "echo ok"
  e2e-rpc:
    required: true
    paths: ["**/*.go"]
    runs_on: pool
    retry:
      max_attempts: 1
    container:
      image: alpine
    run: "echo ok"
`)
	cs, ps := createStandaloneChangesetWithPatchsetForSlice(t, ctx, h, sliceRef, baseCommit, "fail fast test", "/acme/payment/app.go", "package payment\n")
	// Earlier alphabetical check (payment/build) is still running while later check (payment/e2e-rpc) errored.
	runs, _, err := mem.Workflows.ListRuns(ctx, storage.WorkflowRunFilter{
		ChangesetID: cs.Id,
		PatchsetID:  ps.Id,
		Limit:       10,
	})
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListRuns = (%d, %v), want 2 runs", len(runs), err)
	}
	for _, r := range runs {
		claimed, _, cerr := mem.Workflows.ClaimRunnerRun(ctx, r.ID, "rnr_ff", "rnr_ff/inst", "wls_"+r.ID, 0, time.Minute, time.Minute)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if r.WorkflowID == "payment/e2e-rpc" {
			exitOne := 1
			if _, ferr := mem.Workflows.FinishRunAndPromoteStaged(ctx, r.ID, claimed.ExecutionEpoch, "infra_error", "runner crash", &exitOne); ferr != nil {
				t.Fatal(ferr)
			}
			fin, _ := mem.Workflows.GetRun(ctx, r.ID)
			h.Workflow.Engine.OnRunFinalized(ctx, fin)
		}
	}

	validator := &ServiceBatchValidator{Changesets: h.Changeset, Checks: h.Check}
	res, err := validator.ValidateBatch(ctx, LandQueueKey{Account: "acme", Slice: "payment", TargetRef: storage.DefaultTargetRef}, []LandEntry{{
		ChangesetID:               cs.Id,
		ExpectedCurrentPatchsetID: ps.Id,
		WaitForChecks:             true,
		EditedPaths:               []string{"/acme/payment/app.go"},
	}})
	if err != nil {
		t.Fatalf("ValidateBatch: %v", err)
	}
	if res.Passed || res.PendingChecks {
		t.Fatalf("ValidateBatch = %+v, want immediate failure (PendingChecks=false)", res)
	}
	if !strings.Contains(res.FailureReason, `required check "payment/e2e-rpc" status is errored`) {
		t.Fatalf("FailureReason = %q, want errored payment/e2e-rpc", res.FailureReason)
	}
}
