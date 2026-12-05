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

	"gitslice.io/gitslice/internal/storage"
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
	if !slices.Equal(landedOrder, wantOrder) {
		t.Fatalf("landed order = %v, want %v", landedOrder, wantOrder)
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
	if !slices.Equal(landedOrder, wantLanded) {
		t.Fatalf("landed order = %v, want %v", landedOrder, wantLanded)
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
	if !slices.Equal(landedOrder, want) {
		t.Fatalf("landed order = %v, want %v", landedOrder, want)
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
		"/acme/.gitslice/automations.yaml": `version: 1
automations:
  unit:
    on: [changeset.created, changeset.updated]
    required: true
    paths: ["svc-*/**"]
    action:
      bash:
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
	badRuns, err := mem.Checks.ListCheckRuns(ctx, csBad.Id, psBad.Id)
	if err != nil || len(badRuns) == 0 {
		t.Fatalf("ListCheckRuns(csBad) = %v, %v", badRuns, err)
	}
	if _, err := mem.Checks.UpdateCheckRunStatus(ctx, badRuns[0].Id, "failed", 1, "unit test failed"); err != nil {
		t.Fatal(err)
	}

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
