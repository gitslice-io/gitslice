package gitimport

import (
	"context"
	"sync"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"google.golang.org/protobuf/proto"
)

type fakeWaitChangesetStore struct {
	storage.ChangesetStore
	mu           sync.Mutex
	cs           *corev1.Changeset
	publishRefs  []string
	legacyCalled int
}

func (f *fakeWaitChangesetStore) Get(_ context.Context, _ string) (*corev1.Changeset, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return proto.Clone(f.cs).(*corev1.Changeset), nil
}

func (f *fakeWaitChangesetStore) PublishPending(_ context.Context, _ int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.legacyCalled++
	return 0, nil
}

func (f *fakeWaitChangesetStore) PublishPendingForRef(_ context.Context, targetRef string, _ int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishRefs = append(f.publishRefs, targetRef)
	f.cs.Status = "submitted"
	f.cs.CommitId = "sha256:published-" + targetRef
	return 1, nil
}

func TestWaitForPublishedUsesPerRefPublish(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("explicit per-account target ref", func(t *testing.T) {
		t.Parallel()
		aliceRef := storage.AccountMainRef("alice")
		store := &fakeWaitChangesetStore{
			cs: &corev1.Changeset{
				Id:        "cs_1",
				Status:    "pending_publish",
				TargetRef: aliceRef,
			},
		}
		commitID, err := WaitForPublished(ctx, store, "cs_1", 1)
		if err != nil {
			t.Fatalf("WaitForPublished: %v", err)
		}
		if want := "sha256:published-" + aliceRef; commitID != want {
			t.Fatalf("commitID = %q, want %q", commitID, want)
		}
		if store.legacyCalled != 0 {
			t.Fatalf("legacy PublishPending called %d times, want 0", store.legacyCalled)
		}
		if len(store.publishRefs) != 1 || store.publishRefs[0] != aliceRef {
			t.Fatalf("PublishPendingForRef refs = %v, want [%s]", store.publishRefs, aliceRef)
		}
	})

	t.Run("empty target ref falls back to default global main", func(t *testing.T) {
		t.Parallel()
		store := &fakeWaitChangesetStore{
			cs: &corev1.Changeset{
				Id:     "cs_2",
				Status: "pending_publish",
			},
		}
		commitID, err := WaitForPublished(ctx, store, "cs_2", 1)
		if err != nil {
			t.Fatalf("WaitForPublished: %v", err)
		}
		if want := "sha256:published-" + storage.DefaultTargetRef; commitID != want {
			t.Fatalf("commitID = %q, want %q", commitID, want)
		}
		if store.legacyCalled != 0 {
			t.Fatalf("legacy PublishPending called %d times, want 0", store.legacyCalled)
		}
		if len(store.publishRefs) != 1 || store.publishRefs[0] != storage.DefaultTargetRef {
			t.Fatalf("PublishPendingForRef refs = %v, want [%s]", store.publishRefs, storage.DefaultTargetRef)
		}
	})
}
