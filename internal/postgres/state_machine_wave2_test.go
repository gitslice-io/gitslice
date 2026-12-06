package postgres

import (
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestPendingPublishClaimTokenFencing(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	base := getTestRef(t, ctx, store)
	blobID, blobHash := upsertTestBlob(t, ctx, store, "hello\n")

	ps := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op: "upsert", Path: "/acme/payment/fenced.txt", BlobId: blobID, ContentHash: blobHash, Mode: 0o100644,
	}})
	if _, err := store.Changesets().Submit(ctx, ps.ChangesetId, ps.Id); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Worker 1 claims the row.
	claim1, err := store.Changesets().claimPendingPublishBatch(ctx, 10)
	if err != nil || len(claim1.Rows) != 1 || claim1.ClaimToken == "" {
		t.Fatalf("claim1 = %+v, err = %v", claim1, err)
	}
	// Simulate Worker 1 stalling past pendingPublishClaimTimeout so Worker 2 reaps and re-claims.
	if _, err := store.db.ExecContext(ctx, `update pending_publish set updated_at = now() - interval '2 minutes' where id = $1`, claim1.Rows[0].ID); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}
	if err := store.Changesets().reapStalePendingPublishClaims(ctx); err != nil {
		t.Fatalf("reapStalePendingPublishClaims: %v", err)
	}
	claim2, err := store.Changesets().claimPendingPublishBatch(ctx, 10)
	if err != nil || len(claim2.Rows) != 1 || claim2.ClaimToken == claim1.ClaimToken {
		t.Fatalf("claim2 = %+v, err = %v", claim2, err)
	}

	// Worker 1 releasing its stale claim must NOT reset Worker 2's active claim.
	store.Changesets().releasePendingPublishClaims(ctx, claim1)
	var status, token string
	if err := store.db.QueryRowContext(ctx, `select status, coalesce(claim_token, '') from pending_publish where id = $1`, claim2.Rows[0].ID).Scan(&status, &token); err != nil {
		t.Fatalf("query pending_publish: %v", err)
	}
	if status != "publishing" || token != claim2.ClaimToken {
		t.Fatalf("stale release clobbered claim2: status=%q token=%q want publishing/%q", status, token, claim2.ClaimToken)
	}

	// Worker 1 attempting to finalize with stale claim1 must fail with ErrConflict.
	build1, err := store.Changesets().buildPendingPublishBatch(ctx, claim1)
	if err != nil {
		t.Fatalf("build1: %v", err)
	}
	if _, err := store.Changesets().finalizePendingPublishBatch(ctx, claim1, build1); !errors.Is(err, ErrConflict) {
		t.Fatalf("finalize with stale claim1 err = %v, want ErrConflict", err)
	}

	// Worker 2 finalizes cleanly.
	build2, err := store.Changesets().buildPendingPublishBatch(ctx, claim2)
	if err != nil {
		t.Fatalf("build2: %v", err)
	}
	if _, err := store.Changesets().finalizePendingPublishBatch(ctx, claim2, build2); err != nil {
		t.Fatalf("finalize with claim2: %v", err)
	}
}

func TestOutboxRetryCeilingDeadLettersBrokenRowAndGuardsMaterializedHead(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)

	// Drain any seeded outbox rows first.
	if err := store.Changesets().WaitForOutboxDrain(ctx); err != nil {
		t.Fatalf("initial WaitForOutboxDrain: %v", err)
	}

	// Insert a permanently malformed outbox row for DefaultTargetRef.
	if _, err := store.db.ExecContext(ctx, `
		insert into outbox(kind, target_ref, payload, created_at)
		values ($1, $2, $3::jsonb, now())
	`, outboxKindCommitPublished, DefaultTargetRef, `{"target_ref":"refs/global/main"}`); err != nil {
		t.Fatalf("insert broken outbox row: %v", err)
	}

	// Process maxOutboxAttempts times; on the final attempt it gets dead-lettered (failed_at IS NOT NULL).
	for i := 0; i < maxOutboxAttempts; i++ {
		res, err := store.Changesets().ProcessOutbox(ctx, 10)
		if err != nil {
			t.Fatalf("ProcessOutbox attempt %d: %v", i+1, err)
		}
		if res.Failed != 1 {
			t.Fatalf("attempt %d: failed = %d, want 1", i+1, res.Failed)
		}
	}
	depth, err := store.Changesets().OutboxDepth(ctx)
	if err != nil {
		t.Fatalf("OutboxDepth: %v", err)
	}
	if depth != 0 {
		t.Fatalf("OutboxDepth after dead-lettering = %d, want 0", depth)
	}
	var hasFailedAt bool
	var lastErr string
	if err := store.db.QueryRowContext(ctx, `select failed_at is not null, coalesce(last_error, '') from outbox order by id desc limit 1`).Scan(&hasFailedAt, &lastErr); err != nil {
		t.Fatalf("query dead-lettered outbox row: %v", err)
	}
	if !hasFailedAt || lastErr == "" {
		t.Fatalf("expected dead-lettered row with failed_at and last_error, got failed_at=%v last_error=%q", hasFailedAt, lastErr)
	}

	// RebuildDerivedIndexes reconciles and clears the dead-lettered row.
	if err := store.Changesets().RebuildDerivedIndexes(ctx, DefaultTargetRef); err != nil {
		t.Fatalf("RebuildDerivedIndexes: %v", err)
	}
	var unprocessed int
	if err := store.db.QueryRowContext(ctx, `select count(*) from outbox where processed_at is null`).Scan(&unprocessed); err != nil {
		t.Fatalf("count unprocessed: %v", err)
	}
	if unprocessed != 0 {
		t.Fatalf("unprocessed after RebuildDerivedIndexes = %d, want 0", unprocessed)
	}
}

func TestPostgresEnsureDirectoriesAndPathIntentsAndCheckDetailsGuards(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)
	slice, err := store.Slices().Resolve(ctx, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	if err != nil {
		t.Fatalf("Resolve acme/payment: %v", err)
	}
	base := getTestRef(t, ctx, store)
	blobID, blobHash := upsertTestBlob(t, ctx, store, "a\n")

	// Submit a changeset creating /acme/payment/sub/a.txt (leaves provisional path_heads for /acme/payment/sub).
	ps := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{{
		Op: "upsert", Path: "/acme/payment/sub/a.txt", BlobId: blobID, ContentHash: blobHash, Mode: 0o100644,
	}})
	if _, err := store.Changesets().Submit(ctx, ps.ChangesetId, ps.Id); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// EnsureDirectories on /acme/payment/sub must reject with ErrConflict while provisional path_heads exist.
	if _, err := store.Repository().EnsureDirectories(ctx, "user_alice", []string{"/acme/payment/sub"}, "mkdir"); !errors.Is(err, ErrConflict) {
		t.Fatalf("EnsureDirectories vs provisional path_heads err = %v, want ErrConflict", err)
	}

	// CreatePathIntent against non-draft changeset must fail with ErrConflict.
	if _, err := store.Changesets().CreatePathIntent(ctx, storage.PathIntent{
		SliceID: slice.Id, Account: "acme", Slice: "payment", SubjectID: "user_alice",
		Pattern: "/acme/payment/**", ChangesetID: ps.ChangesetId, ExpiresAt: time.Now().Add(time.Hour),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("CreatePathIntent for pending_publish cs err = %v, want ErrConflict", err)
	}

	// CheckRun: SetCheckRunDetails on terminal check must fail with ErrConflict.
	run, err := store.Checks().CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: ps.ChangesetId, PatchsetID: ps.Id, CheckName: "lint", Provenance: "ci", Status: "passed",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun: %v", err)
	}
	if _, err := store.Checks().SetCheckRunDetails(ctx, run.Id, storage.CheckRunDetails{Summary: "mutated"}); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("SetCheckRunDetails on terminal run err = %v, want ErrConflict", err)
	}
}
