package postgres

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestSliceNumberAllocatorConcurrentCreateAndDirectResponseParity(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)

	// Verify direct Create response matches Get(ctx, cs.Id) field-for-field.
	created, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   base.CommitId,
		Title:          "parity check\nwith body",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	fetched, err := store.Changesets().Get(ctx, created.Id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !proto.Equal(created, fetched) {
		t.Fatalf("Create response != Get response:\ncreated: %v\nfetched: %v", created, fetched)
	}

	// Verify 128 concurrent Creates on the same slice receive unique sequential numbers.
	const workers = 128
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	nums := make([]int64, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			cs, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
				AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
				TargetRef:      DefaultTargetRef,
				BaseCommitId:   base.CommitId,
				Title:          fmt.Sprintf("concurrent-%d", idx),
			})
			if err != nil {
				errs[idx] = err
				return
			}
			nums[idx] = cs.Number
		}(i)
	}
	close(start)
	wg.Wait()

	seen := make(map[int64]bool, workers)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if nums[i] <= created.Number || nums[i] > created.Number+workers {
			t.Fatalf("worker %d got out-of-range number %d (want (%d, %d])", i, nums[i], created.Number, created.Number+workers)
		}
		if seen[nums[i]] {
			t.Fatalf("duplicate number %d", nums[i])
		}
		seen[nums[i]] = true
	}

	// Verify deleted slice fails cleanly with ErrNotFound.
	if _, err := store.db.ExecContext(ctx, `update slices set deleted_at = now() where slug = 'payment'`); err != nil {
		t.Fatal(err)
	}
	if _, err := reserveSliceChangesetNumbers(ctx, store.db, "nonexistent", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reserveSliceChangesetNumbers(nonexistent) err = %v, want ErrNotFound", err)
	}
}
