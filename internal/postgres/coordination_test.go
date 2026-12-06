package postgres

import (
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
)

func TestLeaseStoreMutualExclusionAndExpiry(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	coord := store.Coordinator()

	// Pod A acquires the lease.
	ok, err := coord.TryAcquireLease(ctx, "blame_warmer", "pod-a", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("pod-a acquire = %v, %v; want true, nil", ok, err)
	}

	// Pod B is rejected while Pod A holds it.
	ok, err = coord.TryAcquireLease(ctx, "blame_warmer", "pod-b", 30*time.Second)
	if err != nil || ok {
		t.Fatalf("pod-b acquire while held = %v, %v; want false, nil", ok, err)
	}

	// Pod B cannot release Pod A's lease.
	if err := coord.ReleaseLease(ctx, "blame_warmer", "pod-b"); err != nil {
		t.Fatalf("pod-b release: %v", err)
	}
	ok, err = coord.TryAcquireLease(ctx, "blame_warmer", "pod-b", 30*time.Second)
	if err != nil || ok {
		t.Fatalf("pod-b acquire after bogus release = %v, %v; want false, nil", ok, err)
	}

	// Pod A releases -> Pod B can now acquire.
	if err := coord.ReleaseLease(ctx, "blame_warmer", "pod-a"); err != nil {
		t.Fatalf("pod-a release: %v", err)
	}
	ran := false
	if !storage.WithLease(ctx, coord, "blame_warmer", "pod-b", 30*time.Second, func(context.Context) {
		ran = true
		// While inside WithLease, pod-a cannot acquire.
		other, err := coord.TryAcquireLease(ctx, "blame_warmer", "pod-a", 30*time.Second)
		if err != nil || other {
			t.Errorf("pod-a acquired during pod-b WithLease: %v, %v", other, err)
		}
	}) || !ran {
		t.Fatal("expected pod-b WithLease to run")
	}

	// After WithLease returns, pod-a can acquire again, and an expired lease
	// can be taken over without an explicit release.
	ok, err = coord.TryAcquireLease(ctx, "blame_warmer", "pod-a", 50*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("pod-a short lease = %v, %v; want true, nil", ok, err)
	}
	time.Sleep(80 * time.Millisecond)
	ok, err = coord.TryAcquireLease(ctx, "blame_warmer", "pod-b", 30*time.Second)
	if err != nil || !ok {
		t.Fatalf("pod-b takeover after expiry = %v, %v; want true, nil", ok, err)
	}
}
