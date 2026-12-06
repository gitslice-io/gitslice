package postgres

import (
	"testing"
	"time"
)

func TestPostgresRateLimiterSharedAcrossReplicas(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)

	// Two separate RateLimiter instances representing two pods sharing Postgres.
	podA := store.NewRateLimiter("signup", 2.0, 3, 2*time.Minute)
	podB := store.NewRateLimiter("signup", 2.0, 3, 2*time.Minute)

	key := "ip:203.0.113.10"
	if !podA.Peek(key) {
		t.Fatal("expected initial Peek to be true")
	}

	// Burst is 3 across the cluster: 2 from podA + 1 from podB should succeed,
	// then the 4th from podB must be rejected.
	if !podA.Allow(key) {
		t.Fatal("1st allow on podA should succeed")
	}
	if !podA.Allow(key) {
		t.Fatal("2nd allow on podA should succeed")
	}
	if !podB.Allow(key) {
		t.Fatal("3rd allow on podB should succeed")
	}
	if podB.Peek(key) {
		t.Fatal("expected Peek to be false when bucket is exhausted")
	}
	if podB.Allow(key) {
		t.Fatal("4th allow on podB should be rejected (shared burst exhausted)")
	}
	if podA.Allow(key) {
		t.Fatal("5th allow on podA should also be rejected")
	}

	// Wait for 1 token to refill (rate = 2/sec -> 500ms per token).
	time.Sleep(600 * time.Millisecond)
	if !podA.Peek(key) {
		t.Fatal("expected Peek true after refill")
	}
	if !podB.Allow(key) {
		t.Fatal("expected podB Allow to succeed after refill")
	}

	if err := store.PruneExpiredRateLimits(ctx); err != nil {
		t.Fatalf("PruneExpiredRateLimits: %v", err)
	}
}
