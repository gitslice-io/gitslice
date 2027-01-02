package events

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

type fakeDiffAndPerRefChangesets struct {
	storage.ChangesetStore
	storage.DerivedIndexStore
	storage.PerRefOutboxStore
	storage.DiffChangesetLoader
}

type reliabilityRecordingEmitter struct {
	mu     sync.Mutex
	events []storage.Event
}

func (r *reliabilityRecordingEmitter) Emit(_ context.Context, ev storage.Event) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *reliabilityRecordingEmitter) Flush(context.Context) {}

func TestWrappersPreserveOptionalInterfaces(t *testing.T) {
	mem := memory.New()
	wrappedCS := WrapChangesets(fakeDiffAndPerRefChangesets{ChangesetStore: mem.Changesets}, Discard)
	if _, ok := wrappedCS.(storage.DerivedIndexStore); !ok {
		t.Fatal("WrapChangesets lost storage.DerivedIndexStore")
	}
	if _, ok := wrappedCS.(storage.PerRefOutboxStore); !ok {
		t.Fatal("WrapChangesets lost storage.PerRefOutboxStore")
	}
	if _, ok := wrappedCS.(storage.DiffChangesetLoader); !ok {
		t.Fatal("WrapChangesets lost storage.DiffChangesetLoader")
	}
}

func TestWrapChangesetsEmitsApprovedReviewAndExternalSubmit(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddPersonalAccount("user_alice", "alice")
	mem.AddPersonalAccount("user_bob", "bob")
	mem.AddAccountRole("user_alice", "acme", "owner")
	mem.AddAccountRole("user_bob", "acme", "writer")
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}
	mem.PutSlice(ref, []string{"/acme/app"}, "private")

	emitter := &reliabilityRecordingEmitter{}
	wrapped := WrapChangesets(mem.Changesets, emitter)

	cs, err := wrapped.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: ref,
		Title:          "review and external submit test",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	headRef, err := mem.Repository.GetRef(ctx, storage.DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	if _, err := wrapped.AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: headRef.GetCommitId(),
		Author:       "user_alice",
	}); err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	emitter.events = nil

	// Commented review must emit changeset.reviewed (verdict=commented) and MUST NOT emit changeset.approved.
	if _, err := wrapped.SubmitChangesetReview(ctx, storage.SubmitReviewInput{
		ChangesetID: cs.GetId(),
		SubjectID:   "user_bob",
		Verdict:     "commented",
		Body:        "looks close",
	}); err != nil {
		t.Fatalf("SubmitChangesetReview(commented): %v", err)
	}
	if len(emitter.events) != 1 || emitter.events[0].Kind != storage.EventChangesetReviewed || emitter.events[0].ChangesetID != cs.GetId() {
		t.Fatalf("commented review events = %+v, want [changeset.reviewed]", emitter.events)
	}

	// Approved review MUST emit changeset.reviewed and changeset.approved.
	emitter.events = nil
	if _, err := wrapped.SubmitChangesetReview(ctx, storage.SubmitReviewInput{
		ChangesetID: cs.GetId(),
		SubjectID:   "user_bob",
		Verdict:     "approved",
		Body:        "lgtm",
	}); err != nil {
		t.Fatalf("SubmitChangesetReview(approved): %v", err)
	}
	sawReviewed := false
	sawApproved := false
	for _, ev := range emitter.events {
		if ev.ChangesetID != cs.GetId() {
			continue
		}
		if ev.Kind == storage.EventChangesetReviewed {
			sawReviewed = true
		}
		if ev.Kind == storage.EventChangesetApproved {
			sawApproved = true
		}
	}
	if len(emitter.events) != 2 || !sawReviewed || !sawApproved {
		t.Fatalf("approved review events = %+v, want [changeset.reviewed, changeset.approved]", emitter.events)
	}

	// MarkSubmittedFromExternal MUST emit changeset.submitted once on transition.
	emitter.events = nil
	ok, err := wrapped.MarkSubmittedFromExternal(ctx, cs.GetId(), "sha256:extcommit")
	if err != nil || !ok {
		t.Fatalf("MarkSubmittedFromExternal(1) = (%v, %v), want (true, nil)", ok, err)
	}
	if len(emitter.events) != 1 || emitter.events[0].Kind != storage.EventChangesetSubmitted || emitter.events[0].CommitID != "sha256:extcommit" {
		t.Fatalf("external submit events = %+v, want [changeset.submitted]", emitter.events)
	}
	// Second call is a no-op and must NOT emit again.
	emitter.events = nil
	ok, err = wrapped.MarkSubmittedFromExternal(ctx, cs.GetId(), "sha256:extcommit")
	if err != nil || ok {
		t.Fatalf("MarkSubmittedFromExternal(2) = (%v, %v), want (false, nil)", ok, err)
	}
	if len(emitter.events) != 0 {
		t.Fatalf("repeat external submit emitted unexpected events: %+v", emitter.events)
	}
}

func TestDispatcherDeadLettersAfterMaxAttemptsAndRetriesMirrorErrors(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	mem.AddAccount("user_alice", "acme")
	slice := mem.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	mirrors := &fakeMirrors{fanOutErr: errors.New("transient mirror storage outage")}
	d := NewDispatcher(Stores{
		Events:       mem.Events,
		DomainEvents: mem.DomainEvents,
		Slices:       mem.Slices,
		Changesets:   mem.Changesets,
		Workflows:    mem.Workflows,
		Issues:       mem.Issues,
		Auth:         mem.Auth,
	}, Options{
		Mirrors: mirrors,
	})

	ev, err := mem.Events.AppendEvent(ctx, storage.Event{
		Kind:    storage.EventTagCreated,
		SliceID: slice.Id,
		TagName: "v9.9.9",
	})
	if err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// Fail maxEventAttempts times using FailEvent via ClaimEvents + DrainOnce.
	// First attempt via DrainOnce fails with mirror error and marks pendingRetry.
	if err := d.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce(1): %v", err)
	}
	if !d.pendingRetry.Load() {
		t.Fatal("expected pendingRetry=true after transient mirror failure")
	}

	// Simulate remaining attempts reaching maxEventAttempts via FailEvent.
	for i := 1; i < maxEventAttempts; i++ {
		if err := mem.Events.FailEvent(ctx, ev.ID, "transient mirror storage outage", maxEventAttempts); err != nil {
			t.Fatalf("FailEvent(%d): %v", i+1, err)
		}
	}

	// Once dead-lettered (failed_at set), even with 0 lease wait ClaimEvents must skip it.
	claimed, err := mem.Events.ClaimEvents(ctx, 10, 0)
	if err != nil {
		t.Fatalf("ClaimEvents: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("expected dead-lettered event not to be claimed, got %+v", claimed)
	}
}

type blockingWorkflows struct {
	started chan struct{}
	release chan struct{}
}

func (b *blockingWorkflows) MayHaveWorkflows(context.Context) bool { return true }
func (b *blockingWorkflows) FanOut(context.Context, storage.Event, storage.EventEntities, []byte) error {
	return nil
}
func (b *blockingWorkflows) Drain(context.Context) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
}

func TestDispatcherCloseWaitsForInlineFlush(t *testing.T) {
	mem := memory.New()
	ba := &blockingWorkflows{
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	d := NewDispatcher(Stores{
		Events:     mem.Events,
		Slices:     mem.Slices,
		Changesets: mem.Changesets,
		Workflows:  mem.Workflows,
		Issues:     mem.Issues,
		Auth:       mem.Auth,
	}, Options{
		Workflows: ba,
	})

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel() // Flush returns immediately because reqCtx is canceled, leaving inline goroutine running.
	d.Flush(reqCtx)

	select {
	case <-ba.started:
	case <-time.After(2 * time.Second):
		t.Fatal("inline Flush goroutine did not start")
	}

	closed := make(chan error, 1)
	go func() {
		closed <- d.Close(context.Background())
	}()

	select {
	case err := <-closed:
		t.Fatalf("Close returned prematurely before inline Flush finished: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(ba.release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after inline Flush finished")
	}
}
