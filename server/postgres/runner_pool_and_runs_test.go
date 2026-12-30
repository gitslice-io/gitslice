package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
)

func TestPostgresRunnerPoolAndWorkflowQueries(t *testing.T) {
	ctx, db, _ := newPostgresTestStoreWithObjects(t)
	seedStoreTestFixture(t, ctx, db)
	runRunnerPoolAndWorkflowQueriesSuite(t, ctx, db)
}

func TestMySQLRunnerPoolAndWorkflowQueries(t *testing.T) {
	ctx, db, _ := newMySQLTestDB(t)
	seedMySQLDevFixture(t, ctx, db)
	runRunnerPoolAndWorkflowQueriesSuite(t, ctx, db)
}

func runRunnerPoolAndWorkflowQueriesSuite(t *testing.T, ctx context.Context, db *DB) {
	t.Helper()
	b := db.Backend()
	runners := b.Runners()
	wf := db.WorkflowsV2()

	r1, err := runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "pool-runner-1",
		Runtime:   "runner",
		Version:   "1.0.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner r1: %v", err)
	}
	r2, err := runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_alice",
		Account:   "acme",
		Name:      "pool-runner-2",
		Runtime:   "runner",
		Version:   "1.0.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner r2: %v", err)
	}
	r3, err := runners.RegisterRunner(ctx, storage.RunnerInput{
		SubjectID: "user_bob",
		Account:   "acme",
		Name:      "pool-runner-3",
		Runtime:   "runner",
		Version:   "1.0.0",
	})
	if err != nil {
		t.Fatalf("RegisterRunner r3: %v", err)
	}
	if _, err := runners.RenameRunner(ctx, r1.Id, "Primary Runner"); err != nil {
		t.Fatalf("RenameRunner r1: %v", err)
	}

	t.Run("SetRunnerStandby", func(t *testing.T) {
		staleAt := time.Now().UTC().Add(-10 * time.Minute)
		if _, err := db.SQLDB().ExecContext(ctx, `update runners set last_seen_at = $2 where id = $1`, r1.Id, staleAt); err != nil {
			t.Fatalf("backdate last_seen_at: %v", err)
		}
		got, err := runners.GetRunner(ctx, r1.Id)
		if err != nil {
			t.Fatalf("GetRunner stale: %v", err)
		}
		if got.Status != "offline" {
			t.Fatalf("stale runner without standby: status = %q, want offline", got.Status)
		}

		// Future standby keeps a silent doorbell-attached runner effectively online.
		if err := runners.SetRunnerStandby(ctx, r1.Id, time.Now().UTC().Add(30*time.Minute)); err != nil {
			t.Fatalf("SetRunnerStandby future: %v", err)
		}
		got, err = runners.GetRunner(ctx, r1.Id)
		if err != nil {
			t.Fatalf("GetRunner standby: %v", err)
		}
		if got.Status != "online" {
			t.Fatalf("stale runner with future standby: status = %q, want online", got.Status)
		}

		// Clearing standby with zero time resets standby_until to NULL across all SQL dialects.
		if err := runners.SetRunnerStandby(ctx, r1.Id, time.Time{}); err != nil {
			t.Fatalf("SetRunnerStandby zero: %v", err)
		}
		got, err = runners.GetRunner(ctx, r1.Id)
		if err != nil {
			t.Fatalf("GetRunner cleared standby: %v", err)
		}
		if got.Status != "offline" {
			t.Fatalf("stale runner with cleared standby: status = %q, want offline", got.Status)
		}

		// Past standby also resolves to offline.
		if err := runners.SetRunnerStandby(ctx, r1.Id, time.Now().UTC().Add(-1*time.Minute)); err != nil {
			t.Fatalf("SetRunnerStandby past: %v", err)
		}
		got, err = runners.GetRunner(ctx, r1.Id)
		if err != nil {
			t.Fatalf("GetRunner expired standby: %v", err)
		}
		if got.Status != "offline" {
			t.Fatalf("stale runner with expired standby: status = %q, want offline", got.Status)
		}

		// Bring r1 back online for subsequent subtests.
		if err := runners.SetRunnerStatus(ctx, r1.Id, "online"); err != nil {
			t.Fatalf("SetRunnerStatus online: %v", err)
		}
	})

	t.Run("AccountRunnerPool", func(t *testing.T) {
		if _, _, err := runners.SetAccountRunnerPool(ctx, "   ", []string{r1.Id}); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("SetAccountRunnerPool empty account err = %v, want ErrInvalid", err)
		}

		ids, names, err := runners.SetAccountRunnerPool(ctx, "  ACME ", []string{r2.Id, r1.Id, r2.Id, "  "})
		if err != nil {
			t.Fatalf("SetAccountRunnerPool acme: %v", err)
		}
		if !slices.Equal(ids, []string{r2.Id, r1.Id}) {
			t.Fatalf("acme pool ids = %v, want [%s %s]", ids, r2.Id, r1.Id)
		}
		if !slices.Equal(names, []string{"pool-runner-2", "Primary Runner"}) {
			t.Fatalf("acme pool names = %v, want [pool-runner-2 Primary Runner]", names)
		}

		gotIDs, gotNames, err := runners.GetAccountRunnerPool(ctx, "acme")
		if err != nil {
			t.Fatalf("GetAccountRunnerPool acme: %v", err)
		}
		if !slices.Equal(gotIDs, ids) || !slices.Equal(gotNames, names) {
			t.Fatalf("GetAccountRunnerPool = (%v, %v), want (%v, %v)", gotIDs, gotNames, ids, names)
		}

		if _, _, err := runners.SetAccountRunnerPool(ctx, "beta", []string{r1.Id, r3.Id}); err != nil {
			t.Fatalf("SetAccountRunnerPool beta: %v", err)
		}
		if _, _, err := runners.SetAccountRunnerPool(ctx, "alpha", []string{r1.Id}); err != nil {
			t.Fatalf("SetAccountRunnerPool alpha: %v", err)
		}

		byRunner, err := runners.ListAccountsByRunnerPool(ctx, []string{r1.Id, r2.Id, r3.Id, r1.Id, "  "})
		if err != nil {
			t.Fatalf("ListAccountsByRunnerPool: %v", err)
		}
		if !slices.Equal(byRunner[r1.Id], []string{"acme", "alpha", "beta"}) {
			t.Fatalf("accounts for r1 = %v, want [acme alpha beta]", byRunner[r1.Id])
		}
		if !slices.Equal(byRunner[r2.Id], []string{"acme"}) {
			t.Fatalf("accounts for r2 = %v, want [acme]", byRunner[r2.Id])
		}
		if !slices.Equal(byRunner[r3.Id], []string{"beta"}) {
			t.Fatalf("accounts for r3 = %v, want [beta]", byRunner[r3.Id])
		}

		emptyMap, err := runners.ListAccountsByRunnerPool(ctx, []string{"", "   "})
		if err != nil || emptyMap != nil {
			t.Fatalf("ListAccountsByRunnerPool(blank) = (%v, %v), want (nil, nil)", emptyMap, err)
		}

		// Replace acme pool atomically.
		ids, names, err = runners.SetAccountRunnerPool(ctx, "acme", []string{r3.Id})
		if err != nil {
			t.Fatalf("replace acme pool: %v", err)
		}
		if !slices.Equal(ids, []string{r3.Id}) || !slices.Equal(names, []string{"pool-runner-3"}) {
			t.Fatalf("replaced acme pool = (%v, %v)", ids, names)
		}
		byRunner, err = runners.ListAccountsByRunnerPool(ctx, []string{r2.Id, r3.Id})
		if err != nil {
			t.Fatalf("ListAccountsByRunnerPool after replace: %v", err)
		}
		if len(byRunner[r2.Id]) != 0 {
			t.Fatalf("r2 should no longer be in any account pool, got %v", byRunner[r2.Id])
		}
		if !slices.Equal(byRunner[r3.Id], []string{"acme", "beta"}) {
			t.Fatalf("r3 accounts after replace = %v, want [acme beta]", byRunner[r3.Id])
		}

		// Clear acme pool.
		ids, names, err = runners.SetAccountRunnerPool(ctx, "acme", nil)
		if err != nil || len(ids) != 0 || len(names) != 0 {
			t.Fatalf("clear acme pool = (%v, %v, %v), want empty", ids, names, err)
		}
	})

	t.Run("SliceRunnerPool", func(t *testing.T) {
		// Seed a third slice that we will later soft-delete to verify deleted_at filtering.
		tx, err := db.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("begin tx for retired slice: %v", err)
		}
		seedStoreTestSlice(t, ctx, tx, db.Dialect(), "slice_acme_retired", "retired", []string{"/acme/retired"})
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit retired slice: %v", err)
		}

		if _, _, err := runners.SetSliceRunnerPool(ctx, "  ", []string{r1.Id}); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("SetSliceRunnerPool empty slice err = %v, want ErrInvalid", err)
		}
		if _, _, err := runners.SetSliceRunnerPool(ctx, "slice_missing", []string{r1.Id}); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("SetSliceRunnerPool missing slice err = %v, want ErrNotFound", err)
		}

		ids, names, err := runners.SetSliceRunnerPool(ctx, "slice_acme_payment", []string{r2.Id, r1.Id, r2.Id, ""})
		if err != nil {
			t.Fatalf("SetSliceRunnerPool payment: %v", err)
		}
		if !slices.Equal(ids, []string{r2.Id, r1.Id}) {
			t.Fatalf("payment pool ids = %v, want [%s %s]", ids, r2.Id, r1.Id)
		}
		if !slices.Equal(names, []string{"pool-runner-2", "Primary Runner"}) {
			t.Fatalf("payment pool names = %v, want [pool-runner-2 Primary Runner]", names)
		}
		if _, _, err := runners.SetSliceRunnerPool(ctx, "slice_acme_backend", []string{r1.Id, r3.Id}); err != nil {
			t.Fatalf("SetSliceRunnerPool backend: %v", err)
		}
		if _, _, err := runners.SetSliceRunnerPool(ctx, "slice_acme_retired", []string{r1.Id, r2.Id}); err != nil {
			t.Fatalf("SetSliceRunnerPool retired: %v", err)
		}

		// Soft-delete slice_acme_retired and ensure ListSliceIDsByRunnerPool excludes it
		// and SetSliceRunnerPool rejects updates to soft-deleted slices.
		if _, err := db.SQLDB().ExecContext(ctx, `update slices set deleted_at = now() where id = $1`, "slice_acme_retired"); err != nil {
			t.Fatalf("soft-delete retired slice: %v", err)
		}
		if _, _, err := runners.SetSliceRunnerPool(ctx, "slice_acme_retired", []string{r3.Id}); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("SetSliceRunnerPool on soft-deleted slice err = %v, want ErrNotFound", err)
		}

		byRunner, err := runners.ListSliceIDsByRunnerPool(ctx, []string{r1.Id, r2.Id, r3.Id, r1.Id, ""})
		if err != nil {
			t.Fatalf("ListSliceIDsByRunnerPool: %v", err)
		}
		if !slices.Equal(byRunner[r1.Id], []string{"slice_acme_backend", "slice_acme_payment"}) {
			t.Fatalf("slices for r1 = %v, want [slice_acme_backend slice_acme_payment]", byRunner[r1.Id])
		}
		if !slices.Equal(byRunner[r2.Id], []string{"slice_acme_payment"}) {
			t.Fatalf("slices for r2 = %v, want [slice_acme_payment]", byRunner[r2.Id])
		}
		if !slices.Equal(byRunner[r3.Id], []string{"slice_acme_backend"}) {
			t.Fatalf("slices for r3 = %v, want [slice_acme_backend]", byRunner[r3.Id])
		}

		emptyMap, err := runners.ListSliceIDsByRunnerPool(ctx, nil)
		if err != nil || emptyMap != nil {
			t.Fatalf("ListSliceIDsByRunnerPool(nil) = (%v, %v), want (nil, nil)", emptyMap, err)
		}

		// Clear payment pool and verify removal.
		ids, names, err = runners.SetSliceRunnerPool(ctx, "slice_acme_payment", nil)
		if err != nil || len(ids) != 0 || len(names) != 0 {
			t.Fatalf("clear payment pool = (%v, %v, %v), want empty", ids, names, err)
		}
		byRunner, err = runners.ListSliceIDsByRunnerPool(ctx, []string{r2.Id})
		if err != nil {
			t.Fatalf("ListSliceIDsByRunnerPool after clear: %v", err)
		}
		if len(byRunner[r2.Id]) != 0 {
			t.Fatalf("r2 should have no active slice pools after clear, got %v", byRunner[r2.Id])
		}
	})

	t.Run("ListRunnerRunsSinceAndListClaimableRunnerRuns", func(t *testing.T) {
		if err := wf.PutRevision(ctx, storage.WorkflowRevisionRecord{
			RevisionDigest:   "sha256:rev_pool_queries",
			AccountID:        "acme",
			WorkflowID:       "payment/ci",
			CompiledSpecJSON: `{"id":"payment/ci"}`,
			AuthorityDigest:  "sha256:auth_pool_queries",
		}); err != nil {
			t.Fatalf("PutRevision: %v", err)
		}
		if _, _, err := wf.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
			ID:        "ev_pool_queries",
			AccountID: "acme",
			Kind:      "changeset.created",
		}, "payment/ci", "platform_event", "evt:pool_queries", time.Hour); err != nil {
			t.Fatalf("IngestDeduplicatedEvent: %v", err)
		}

		newInv := func(suffix string) string {
			t.Helper()
			invID := "inv_pq_" + suffix
			if _, _, err := wf.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
				ID:             invID,
				AccountID:      "acme",
				WorkflowID:     "payment/ci",
				EventID:        "ev_pool_queries",
				InvocationKey:  "key_pq_" + suffix,
				RevisionDigest: "sha256:rev_pool_queries",
				MaxAttempts:    3,
			}); err != nil {
				t.Fatalf("CreateOrGetInvocation(%s): %v", invID, err)
			}
			return invID
		}

		now := time.Now().UTC().Truncate(time.Second)
		since := now.Add(-1 * time.Hour)

		// Helper to create a root run and place it into an exact SQL state/timestamp.
		createRun := func(id, target, assignedRunner, phase string, createdAt time.Time, nextAttemptAt *time.Time, supersededBy string) {
			t.Helper()
			invID := newInv(id)
			if err := wf.CreateRootRun(ctx, storage.WorkflowRunRecord{
				ID:               id,
				AccountID:        "acme",
				WorkflowID:       "payment/ci",
				InvocationID:     invID,
				ExecutionTarget:  target,
				TrustClass:       "pool",
				AssignedRunnerID: assignedRunner,
			}); err != nil {
				t.Fatalf("CreateRootRun(%s): %v", id, err)
			}
			var nextVal any
			if nextAttemptAt != nil {
				nextVal = nextAttemptAt.UTC()
			}
			var supVal any
			if supersededBy != "" {
				supVal = supersededBy
			}
			if _, err := db.SQLDB().ExecContext(ctx, `
				update workflow_runs
				set phase = $2,
				    created_at = $3,
				    next_attempt_at = $4,
				    superseded_by_run_id = $5
				where id = $1
			`, id, phase, createdAt.UTC(), nextVal, supVal); err != nil {
				t.Fatalf("update run %s: %v", id, err)
			}
		}

		pastNext := now.Add(-2 * time.Minute)
		futureNext := now.Add(15 * time.Minute)

		// Replacement target for superseded runs (FK self-reference on workflow_runs.id).
		createRun("run_pq_replacement", "runner", r1.Id, "completed", now.Add(-20*time.Minute), nil, "")

		// ListRunnerRunsSince test matrix for r1 & r2:
		createRun("run_pq_old_queued", "runner", r1.Id, "queued", now.Add(-48*time.Hour), nil, "")
		createRun("run_pq_old_running", "runner", r1.Id, "running", now.Add(-36*time.Hour), nil, "")
		createRun("run_pq_old_superseded_queued", "runner", r1.Id, "queued", now.Add(-30*time.Hour), nil, "run_pq_replacement")
		createRun("run_pq_recent_superseded_queued", "runner", r1.Id, "queued", now.Add(-5*time.Minute), nil, "run_pq_replacement")
		createRun("run_pq_old_completed", "runner", r1.Id, "completed", now.Add(-24*time.Hour), nil, "")
		createRun("run_pq_recent_completed", "runner", r1.Id, "completed", now.Add(-10*time.Minute), nil, "")
		createRun("run_pq_r2_recent", "runner", r2.Id, "completed", now.Add(-3*time.Minute), nil, "")

		// Additional ListClaimableRunnerRuns test matrix:
		createRun("run_pq_claim_past_next", "runner", "", "queued", now.Add(-25*time.Minute), &pastNext, "")
		createRun("run_pq_claim_future_next", "runner", "", "queued", now.Add(-2*time.Minute), &futureNext, "")
		createRun("run_pq_claim_hosted", "hosted", "", "queued", now.Add(-1*time.Minute), nil, "")

		// 1. ListRunnerRunsSince for r1 only (deduplicating input & ignoring whitespace):
		gotR1, err := wf.ListRunnerRunsSince(ctx, []string{r1.Id, " ", r1.Id}, since, 50)
		if err != nil {
			t.Fatalf("ListRunnerRunsSince(r1): %v", err)
		}
		gotR1IDs := make([]string, len(gotR1))
		for i, r := range gotR1 {
			gotR1IDs[i] = r.ID
		}
		wantR1IDs := []string{
			"run_pq_recent_completed", // -10m (completed, >= since)
			"run_pq_replacement",      // -20m (completed, >= since)
			"run_pq_old_running",      // -36h (running, not superseded)
			"run_pq_old_queued",       // -48h (queued, not superseded)
		}
		if !slices.Equal(gotR1IDs, wantR1IDs) {
			t.Fatalf("ListRunnerRunsSince(r1) = %v, want %v", gotR1IDs, wantR1IDs)
		}

		// 2. ListRunnerRunsSince across r1 + r2 with limit=2 verifies ordering + truncation:
		gotBoth, err := wf.ListRunnerRunsSince(ctx, []string{r1.Id, r2.Id}, since, 2)
		if err != nil {
			t.Fatalf("ListRunnerRunsSince(r1,r2,limit=2): %v", err)
		}
		gotBothIDs := make([]string, len(gotBoth))
		for i, r := range gotBoth {
			gotBothIDs[i] = r.ID
		}
		wantBothIDs := []string{"run_pq_r2_recent", "run_pq_recent_completed"}
		if !slices.Equal(gotBothIDs, wantBothIDs) {
			t.Fatalf("ListRunnerRunsSince(r1,r2,limit=2) = %v, want %v", gotBothIDs, wantBothIDs)
		}

		// 3. Empty/blank runnerIDs returns nil cleanly.
		gotEmpty, err := wf.ListRunnerRunsSince(ctx, []string{"", "  "}, since, 10)
		if err != nil || len(gotEmpty) != 0 {
			t.Fatalf("ListRunnerRunsSince(blank) = (%v, %v), want empty", gotEmpty, err)
		}

		// 4. ListClaimableRunnerRuns returns ONLY runner-targeted, queued, non-superseded,
		//    due runs ordered by created_at ASC, id ASC.
		claimable, err := wf.ListClaimableRunnerRuns(ctx, 50)
		if err != nil {
			t.Fatalf("ListClaimableRunnerRuns: %v", err)
		}
		claimableIDs := make([]string, len(claimable))
		for i, r := range claimable {
			claimableIDs[i] = r.ID
		}
		wantClaimable := []string{
			"run_pq_old_queued",      // -48h, next_attempt_at IS NULL
			"run_pq_claim_past_next", // -25m, next_attempt_at <= now()
		}
		if !slices.Equal(claimableIDs, wantClaimable) {
			t.Fatalf("ListClaimableRunnerRuns = %v, want %v", claimableIDs, wantClaimable)
		}

		// 5. Limit=1 returns the oldest claimable run first.
		claimOne, err := wf.ListClaimableRunnerRuns(ctx, 1)
		if err != nil {
			t.Fatalf("ListClaimableRunnerRuns(limit=1): %v", err)
		}
		if len(claimOne) != 1 || claimOne[0].ID != "run_pq_old_queued" {
			t.Fatalf("ListClaimableRunnerRuns(limit=1) = %+v, want [run_pq_old_queued]", claimOne)
		}
	})

	t.Run("ClaimAndStartDeadlineReset", func(t *testing.T) {
		seedRev := storage.WorkflowRevisionRecord{
			RevisionDigest:   "sha256:rev_dl_reset",
			AccountID:        "acct_dl",
			WorkflowID:       "src/dl-check",
			CompiledSpecJSON: `{"id":"src/dl-check","timeout_ms":900000}`,
			AuthorityDigest:  "sha256:auth_dl_reset",
		}
		if err := wf.PutRevision(ctx, seedRev); err != nil {
			t.Fatalf("PutRevision: %v", err)
		}
		evID := "ev_dl_reset_1"
		if _, _, err := wf.IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
			ID:             evID,
			AccountID:      "acct_dl",
			Kind:           "changeset.updated",
			RootEventID:    evID,
			TrustLevel:     "trusted",
			ActorSubjectID: "user_dl",
			PayloadJSON:    "{}",
		}, "", "test", "dl_reset_1", time.Hour); err != nil {
			t.Fatalf("IngestDeduplicatedEvent: %v", err)
		}

		makeInv := func(suffix string) string {
			t.Helper()
			inv, _, err := wf.CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
				ID:             "inv_dl_" + suffix,
				AccountID:      "acct_dl",
				WorkflowID:     "src/dl-check",
				EventID:        evID,
				InvocationKey:  "dl_key_" + suffix,
				RevisionDigest: seedRev.RevisionDigest,
				MaxAttempts:    1,
				TrustLevel:     "trusted",
				Status:         "active",
			})
			if err != nil {
				t.Fatalf("CreateOrGetInvocation(%s): %v", suffix, err)
			}
			return inv.ID
		}

		// 1. Queued runner run created 10m ago with a 15m budget (deadline = created_at + 15m = now + 5m).
		// ClaimRunnerRun must shift deadline forward to started_at + 15m (~now + 15m).
		now := time.Now().UTC().Truncate(time.Second)
		origCreated := now.Add(-10 * time.Minute)
		origDeadline := origCreated.Add(15 * time.Minute)
		if err := wf.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID:              "run_dl_runner",
			AccountID:       "acct_dl",
			WorkflowID:      "src/dl-check",
			InvocationID:    makeInv("runner"),
			ExecutionTarget: "runner",
			TrustClass:      "pool",
			Deadline:        &origDeadline,
		}); err != nil {
			t.Fatalf("CreateRootRun(runner): %v", err)
		}
		if _, err := db.SQLDB().ExecContext(ctx, `update workflow_runs set created_at = $2 where id = $1`, "run_dl_runner", origCreated); err != nil {
			t.Fatalf("backdate runner created_at: %v", err)
		}
		claimed, _, err := wf.ClaimRunnerRun(ctx, "run_dl_runner", r1.Id, "sess_dl", "wls_dl_runner", 0, time.Minute, 3*time.Minute)
		if err != nil {
			t.Fatalf("ClaimRunnerRun: %v", err)
		}
		if claimed.StartedAt == nil || claimed.Deadline == nil {
			t.Fatalf("claimed run missing started_at or deadline: %+v", claimed)
		}
		if budget := claimed.Deadline.Sub(*claimed.StartedAt); budget < 14*time.Minute || budget > 16*time.Minute {
			t.Fatalf("ClaimRunnerRun shifted budget = %s, want ~15m (started=%s deadline=%s)", budget, claimed.StartedAt, claimed.Deadline)
		}

		// SetRunDeadline updates active epoch and rejects stale epochs.
		customDL := claimed.StartedAt.Add(5 * time.Minute).Truncate(time.Second)
		if err := wf.SetRunDeadline(ctx, claimed.ID, claimed.ExecutionEpoch, &customDL); err != nil {
			t.Fatalf("SetRunDeadline(active): %v", err)
		}
		updated, err := wf.GetRun(ctx, claimed.ID)
		if err != nil || updated.Deadline == nil || !updated.Deadline.UTC().Truncate(time.Second).Equal(customDL) {
			t.Fatalf("GetRun after SetRunDeadline = (%v, %v), want %s", updated.Deadline, err, customDL)
		}
		if err := wf.SetRunDeadline(ctx, claimed.ID, claimed.ExecutionEpoch-1, &customDL); err == nil {
			t.Fatalf("SetRunDeadline(stale epoch) expected error, got nil")
		}

		// 2. Queued hosted run created 12m ago with a 20m budget -> StartHostedRun shifts to started_at + 20m.
		hostedCreated := now.Add(-12 * time.Minute)
		hostedDeadline := hostedCreated.Add(20 * time.Minute)
		if err := wf.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID:              "run_dl_hosted",
			AccountID:       "acct_dl",
			WorkflowID:      "src/dl-check",
			InvocationID:    makeInv("hosted"),
			ExecutionTarget: "hosted",
			TrustClass:      "hosted",
			Deadline:        &hostedDeadline,
		}); err != nil {
			t.Fatalf("CreateRootRun(hosted): %v", err)
		}
		if _, err := db.SQLDB().ExecContext(ctx, `update workflow_runs set created_at = $2 where id = $1`, "run_dl_hosted", hostedCreated); err != nil {
			t.Fatalf("backdate hosted created_at: %v", err)
		}
		started, _, err := wf.StartHostedRun(ctx, "run_dl_hosted", "wls_dl_hosted", 0, 5*time.Minute)
		if err != nil {
			t.Fatalf("StartHostedRun: %v", err)
		}
		if started.StartedAt == nil || started.Deadline == nil {
			t.Fatalf("started hosted run missing started_at or deadline: %+v", started)
		}
		if budget := started.Deadline.Sub(*started.StartedAt); budget < 19*time.Minute || budget > 21*time.Minute {
			t.Fatalf("StartHostedRun shifted budget = %s, want ~20m (started=%s deadline=%s)", budget, started.StartedAt, started.Deadline)
		}

		// 3. Queued runner run with nil Deadline keeps nil Deadline on ClaimRunnerRun.
		if err := wf.CreateRootRun(ctx, storage.WorkflowRunRecord{
			ID:              "run_dl_nil",
			AccountID:       "acct_dl",
			WorkflowID:      "src/dl-check",
			InvocationID:    makeInv("nil"),
			ExecutionTarget: "runner",
			TrustClass:      "pool",
		}); err != nil {
			t.Fatalf("CreateRootRun(nil): %v", err)
		}
		claimedNil, _, err := wf.ClaimRunnerRun(ctx, "run_dl_nil", r1.Id, "sess_dl_nil", "wls_dl_nil", 0, time.Minute, 3*time.Minute)
		if err != nil {
			t.Fatalf("ClaimRunnerRun(nil): %v", err)
		}
		if claimedNil.Deadline != nil {
			t.Fatalf("ClaimRunnerRun(nil deadline) got %v, want nil", claimedNil.Deadline)
		}
	})
}
