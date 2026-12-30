package issue

import (
	"context"
	"fmt"
	"sync"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestParseIssueRefs(t *testing.T) {
	refs := ParseIssueRefs("Fix crash (#2)", "This change fixes #1, also see #2 and resolves #3.")
	if len(refs) != 3 {
		t.Fatalf("expected 3 refs, got %+v", refs)
	}
	want := map[int64]string{1: "fixes", 2: "mentions", 3: "fixes"}
	for _, r := range refs {
		if want[r.Number] != r.Relation {
			t.Fatalf("ref #%d = %q, want %q", r.Number, r.Relation, want[r.Number])
		}
	}
}

func TestIssueServiceConcurrentCreateIssue(t *testing.T) {
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(sliceRef, []string{"/acme/app"}, "public")

	svc := &Service{
		Auth:    mem.Auth,
		Slices:  mem.Slices,
		Runners: mem.Runners,
		Issues:  mem.Issues,
	}
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")

	const workers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	nums := make([]int64, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			iss, err := svc.CreateIssue(ctx, &corev1.CreateIssueRequest{
				Slice: sliceRef,
				Title: fmt.Sprintf("feedback %d", idx),
				Body:  "concurrent feedback report",
			})
			if err != nil {
				errs[idx] = err
				return
			}
			nums[idx] = iss.GetNumber()
		}(i)
	}
	close(start)
	wg.Wait()

	seen := make(map[int64]bool, workers)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if nums[i] < 1 || nums[i] > workers {
			t.Fatalf("worker %d got out-of-range issue number %d", i, nums[i])
		}
		if seen[nums[i]] {
			t.Fatalf("duplicate issue number %d", nums[i])
		}
		seen[nums[i]] = true
	}
}
