package events

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
)

func TestDrainOnceRetainsEventOnTransientFanOutError(t *testing.T) {
	ctx := context.Background()
	triggers := &fakeAutomations{likely: true, fanOutErr: errors.New("temporary db timeout")}
	d, _, slice := newTestDispatcher(t, triggers, &fakeMirrors{})

	d.Emit(ctx, storage.Event{
		Kind:    storage.EventTagCreated,
		SliceID: slice.Id,
		TagName: "v1.0.0",
	})
	if err := d.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce: %v", err)
	}
	if triggers.count() != 0 {
		t.Fatalf("expected 0 successful fan-outs during transient error, got %d", triggers.count())
	}

	// Verify permanent ErrNotFound DOES complete the event instead of looping forever.
	triggers.fanOutErr = storage.ErrNotFound
	d.Emit(ctx, storage.Event{
		Kind:    storage.EventTagCreated,
		SliceID: slice.Id,
		TagName: "v1.0.1",
	})
	if err := d.DrainOnce(ctx); err != nil {
		t.Fatalf("DrainOnce (ErrNotFound): %v", err)
	}
	claimed, err := d.stores.Events.ClaimEvents(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("ClaimEvents: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("expected 0 immediately claimable events, got %d", len(claimed))
	}
}
