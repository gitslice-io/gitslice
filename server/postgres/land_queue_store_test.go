package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestLandQueueStoreSQLDialectsAndReadDBRouting(t *testing.T) {
	registerTestRecordingDriver()
	ctx := context.Background()
	t.Setenv("GITSLICE_DB_MAX_OPEN_CONNS", "2")
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	cols := []string{
		"id", "account", "slice_name", "target_ref", "changeset_id", "expected_patchset_id",
		"edited_paths_json", "submitted_by", "state", "batch_id", "commit_id",
		"failure_reason", "last_error", "validation_attempts", "infra_attempts",
		"created_at", "updated_at", "finished_at",
	}
	sampleRow := []driver.Value{
		"land-1", "acme", "payment", DefaultTargetRef, "cs-1", "ps-1",
		`["/acme/payment/a.go"]`, "user_alice", storage.LandQueueStateQueued, "", "",
		"", "", int64(0), int64(0),
		now, now, nil,
	}

	// 1. Postgres dialect: Upsert uses ON CONFLICT, Get/List hit read replica,
	//    ListActive and Prune hit primary, and Get falls back to primary on replica miss.
	testRecordingDriver.reset()
	pgDB, err := OpenWithDialectAndOptions(ctx, testRecordingDialect{Dialect: defaultDialect}, "primary", DBOptions{
		ReadDatabaseURL: "replica",
	})
	if err != nil {
		t.Fatalf("open pg recording db: %v", err)
	}
	defer func() { _ = pgDB.Close() }()

	if pgDB.Backend().LandQueue() == nil {
		t.Fatal("expected Backend().LandQueue() to be non-nil")
	}

	// Validation error on missing required fields.
	if err := pgDB.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{ID: "land-bad"}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("UpsertLandQueueEntry(invalid) = %v, want ErrInvalid", err)
	}

	// Upsert -> primary with ON CONFLICT (id) DO UPDATE.
	testRecordingDriver.reset()
	if err := pgDB.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID:                 "land-1",
		Account:            "acme",
		SliceName:          "payment",
		TargetRef:          DefaultTargetRef,
		ChangesetID:        "cs-1",
		ExpectedPatchsetID: "ps-1",
		EditedPaths:        []string{"/acme/payment/a.go"},
		SubmittedBy:        "user_alice",
		State:              storage.LandQueueStateQueued,
		CreatedAt:          now,
		UpdatedAt:          now,
	}); err != nil {
		t.Fatalf("UpsertLandQueueEntry(pg): %v", err)
	}
	ops := testRecordingDriver.snapshot()
	if len(ops) != 3 || ops[0].dsn != "primary" || ops[0].kind != "begin" ||
		ops[1].dsn != "primary" || ops[1].kind != "query" || !strings.Contains(strings.ToLower(ops[1].query), "from accounts") ||
		ops[2].dsn != "primary" || ops[2].kind != "exec" {
		t.Fatalf("unexpected pg upsert ops: %+v", ops)
	}
	if !strings.Contains(strings.ToLower(ops[2].query), "on conflict (id) do update set") {
		t.Fatalf("expected postgres ON CONFLICT upsert, got: %s", ops[2].query)
	}

	// GetLandQueueEntry -> replica hit (zero primary load).
	testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn == "replica" {
			return &cannedSQLRows{cols: cols, rows: [][]driver.Value{sampleRow}}, true
		}
		return nil, false
	})
	got, err := pgDB.LandQueue().GetLandQueueEntry(ctx, "land-1")
	if err != nil {
		t.Fatalf("GetLandQueueEntry(replica hit): %v", err)
	}
	if got.ID != "land-1" || got.ChangesetID != "cs-1" || len(got.EditedPaths) != 1 || got.EditedPaths[0] != "/acme/payment/a.go" {
		t.Fatalf("unexpected GetLandQueueEntry result: %+v", got)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 1 || ops[0].dsn != "replica" {
		t.Fatalf("expected single replica query on Get hit, got ops=%+v", ops)
	}

	// GetLandQueueEntry -> replica miss falls back to primary.
	testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn == "primary" {
			return &cannedSQLRows{cols: cols, rows: [][]driver.Value{sampleRow}}, true
		}
		return nil, false
	})
	got, err = pgDB.LandQueue().GetLandQueueEntry(ctx, "land-1")
	if err != nil || got.ID != "land-1" {
		t.Fatalf("GetLandQueueEntry(fallback) = %+v, err=%v", got, err)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 2 || ops[0].dsn != "replica" || ops[1].dsn != "primary" {
		t.Fatalf("expected replica->primary fallback, got ops=%+v", ops)
	}

	// GetLatestLandQueueEntryByChangeset -> replica hit.
	testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn == "replica" {
			return &cannedSQLRows{cols: cols, rows: [][]driver.Value{sampleRow}}, true
		}
		return nil, false
	})
	got, err = pgDB.LandQueue().GetLatestLandQueueEntryByChangeset(ctx, "cs-1")
	if err != nil || got.ChangesetID != "cs-1" {
		t.Fatalf("GetLatestLandQueueEntryByChangeset = %+v, err=%v", got, err)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 1 || ops[0].dsn != "replica" {
		t.Fatalf("expected replica query for GetLatestLandQueueEntryByChangeset, got ops=%+v", ops)
	}

	// ListLandQueueEntries -> replica.
	testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn == "replica" {
			return &cannedSQLRows{cols: cols, rows: [][]driver.Value{sampleRow}}, true
		}
		return nil, false
	})
	listed, err := pgDB.LandQueue().ListLandQueueEntries(ctx, "acme", "payment", DefaultTargetRef, false, 10)
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListLandQueueEntries = %+v, err=%v", listed, err)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 1 || ops[0].dsn != "replica" {
		t.Fatalf("expected replica query for ListLandQueueEntries, got ops=%+v", ops)
	}

	// ListActiveLandQueueEntries -> primary (linearizable crash recovery).
	testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn == "primary" {
			return &cannedSQLRows{cols: cols, rows: [][]driver.Value{sampleRow}}, true
		}
		return nil, false
	})
	active, err := pgDB.LandQueue().ListActiveLandQueueEntries(ctx)
	if err != nil || len(active) != 1 {
		t.Fatalf("ListActiveLandQueueEntries = %+v, err=%v", active, err)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 1 || ops[0].dsn != "primary" {
		t.Fatalf("expected primary query for ListActiveLandQueueEntries, got ops=%+v", ops)
	}

	// PruneTerminalLandQueueEntries -> primary select + chunked delete.
	testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn == "primary" {
			return &cannedSQLRows{cols: []string{"id"}, rows: [][]driver.Value{{"land-old-1"}, {"land-old-2"}}}, true
		}
		return nil, false
	})
	if _, err := pgDB.LandQueue().PruneTerminalLandQueueEntries(ctx, now, 50); err != nil {
		t.Fatalf("PruneTerminalLandQueueEntries: %v", err)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 2 || ops[0].dsn != "primary" || ops[1].dsn != "primary" || ops[1].kind != "exec" {
		t.Fatalf("expected primary select+delete for PruneTerminalLandQueueEntries, got ops=%+v", ops)
	}

	// 2. MySQL dialect: Upsert uses ON DUPLICATE KEY UPDATE.
	testRecordingDriver.reset()
	myDB, err := OpenWithDialectAndOptions(ctx, testRecordingDialect{Dialect: mysqlDialect}, "mysql-primary", DBOptions{})
	if err != nil {
		t.Fatalf("open mysql recording db: %v", err)
	}
	defer func() { _ = myDB.Close() }()

	testRecordingDriver.reset()
	if err := myDB.LandQueue().UpsertLandQueueEntry(ctx, storage.LandQueueEntry{
		ID:          "land-my-1",
		Account:     "acme",
		SliceName:   "payment",
		TargetRef:   DefaultTargetRef,
		ChangesetID: "cs-my-1",
		State:       storage.LandQueueStateQueued,
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		t.Fatalf("UpsertLandQueueEntry(mysql): %v", err)
	}
	ops = testRecordingDriver.snapshot()
	if len(ops) != 3 || ops[0].kind != "begin" || ops[1].kind != "query" || ops[2].kind != "exec" ||
		!strings.Contains(strings.ToLower(ops[2].query), "on duplicate key update") {
		t.Fatalf("expected guarded mysql ON DUPLICATE KEY UPDATE upsert, got ops=%+v", ops)
	}
}

func TestMemoryLandQueueStoreCRUDActiveAndPruning(t *testing.T) {
	runLandQueueStoreContractTest(t, memory.NewLandQueueStore())
}

func TestPostgresLandQueueStoreCRUDActiveAndPruning(t *testing.T) {
	_, store := newPostgresTestStore(t)
	runLandQueueStoreContractTest(t, store.LandQueue())
}

func runLandQueueStoreContractTest(t *testing.T, store storage.LandQueueStore) {
	t.Helper()
	ctx := context.Background()
	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)

	t1 := base
	t2 := base.Add(1 * time.Minute)
	t3 := base.Add(2 * time.Minute)
	t4 := base.Add(3 * time.Minute)
	finOld := base.Add(-40 * 24 * time.Hour)
	finRecent := base.Add(-5 * 24 * time.Hour)

	// 1. Create and read back.
	e1 := storage.LandQueueEntry{
		ID:                 "lq-1",
		Account:            "acme",
		SliceName:          "payment",
		TargetRef:          DefaultTargetRef,
		ChangesetID:        "cs-1",
		ExpectedPatchsetID: "ps-1",
		EditedPaths:        []string{"/acme/payment/a.go", "/acme/payment/b.go"},
		SubmittedBy:        "user_alice",
		State:              storage.LandQueueStateQueued,
		CreatedAt:          t1,
		UpdatedAt:          t1,
	}
	if err := store.UpsertLandQueueEntry(ctx, e1); err != nil {
		t.Fatalf("Upsert(e1): %v", err)
	}
	got, err := store.GetLandQueueEntry(ctx, "lq-1")
	if err != nil {
		t.Fatalf("Get(lq-1): %v", err)
	}
	if got.ID != "lq-1" || got.ChangesetID != "cs-1" || got.State != storage.LandQueueStateQueued ||
		len(got.EditedPaths) != 2 || got.EditedPaths[0] != "/acme/payment/a.go" || got.FinishedAt != nil {
		t.Fatalf("Get(lq-1) mismatch: %+v", got)
	}

	// Missing ID returns storage.ErrNotFound.
	if _, err := store.GetLandQueueEntry(ctx, "lq-missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get(missing) = %v, want ErrNotFound", err)
	}

	// 2. Update via Upsert (transition queued -> validating -> landed).
	e1.State = storage.LandQueueStateValidating
	e1.BatchID = "acme/payment@refs/heads/main#b1"
	e1.ValidationAttempts = 1
	e1.UpdatedAt = t2
	if err := store.UpsertLandQueueEntry(ctx, e1); err != nil {
		t.Fatalf("Upsert(e1 validating): %v", err)
	}
	e1.State = storage.LandQueueStateLanded
	e1.CommitID = "commit-1"
	e1.UpdatedAt = finOld
	e1.FinishedAt = &finOld
	if err := store.UpsertLandQueueEntry(ctx, e1); err != nil {
		t.Fatalf("Upsert(e1 landed): %v", err)
	}
	got, err = store.GetLandQueueEntry(ctx, "lq-1")
	if err != nil || got.State != storage.LandQueueStateLanded || got.CommitID != "commit-1" || got.ValidationAttempts != 1 || got.FinishedAt == nil {
		t.Fatalf("Get(lq-1 after update) = %+v, err=%v", got, err)
	}

	// 3. Seed more entries across lanes and states (including a newer attempt for cs-1).
	seed := []storage.LandQueueEntry{
		{
			ID:          "lq-2",
			Account:     "acme",
			SliceName:   "payment",
			TargetRef:   DefaultTargetRef,
			ChangesetID: "cs-2",
			EditedPaths: []string{"/acme/payment/c.go"},
			SubmittedBy: "user_bob",
			State:       storage.LandQueueStateValidating,
			BatchID:     "acme/payment@refs/heads/main#b2",
			CreatedAt:   t3,
			UpdatedAt:   t3,
		},
		{
			ID:          "lq-3",
			Account:     "acme",
			SliceName:   "payment",
			TargetRef:   DefaultTargetRef,
			ChangesetID: "cs-1", // newer attempt for cs-1
			SubmittedBy: "user_alice",
			State:       storage.LandQueueStateQueued,
			CreatedAt:   t2,
			UpdatedAt:   t2,
		},
		{
			ID:            "lq-4",
			Account:       "acme",
			SliceName:     "backend",
			TargetRef:     DefaultTargetRef,
			ChangesetID:   "cs-4",
			SubmittedBy:   "user_alice",
			State:         storage.LandQueueStateEvicted,
			FailureReason: "test failed",
			CreatedAt:     t4,
			UpdatedAt:     finRecent,
			FinishedAt:    &finRecent,
		},
		{
			ID:          "lq-5",
			Account:     "acme",
			SliceName:   "payment",
			TargetRef:   DefaultTargetRef,
			ChangesetID: "cs-5",
			SubmittedBy: "user_bob",
			State:       storage.LandQueueStateCanceled,
			CreatedAt:   t4,
			UpdatedAt:   finOld.Add(time.Hour),
			FinishedAt:  ptrTime(finOld.Add(time.Hour)),
		},
	}
	for _, entry := range seed {
		if err := store.UpsertLandQueueEntry(ctx, entry); err != nil {
			t.Fatalf("Upsert(%s): %v", entry.ID, err)
		}
	}

	// 4. GetLatestLandQueueEntryByChangeset returns newest attempt (lq-3 over lq-1).
	latestCS1, err := store.GetLatestLandQueueEntryByChangeset(ctx, "cs-1")
	if err != nil || latestCS1.ID != "lq-3" {
		t.Fatalf("GetLatestLandQueueEntryByChangeset(cs-1) = %+v, err=%v (want lq-3)", latestCS1, err)
	}

	// 5. ListActiveLandQueueEntries returns non-terminal ordered by created_at asc, id asc.
	active, err := store.ListActiveLandQueueEntries(ctx)
	if err != nil {
		t.Fatalf("ListActiveLandQueueEntries: %v", err)
	}
	if len(active) != 2 || active[0].ID != "lq-3" || active[1].ID != "lq-2" {
		t.Fatalf("ListActiveLandQueueEntries = %+v, want [lq-3 lq-2]", active)
	}

	// 6. ListLandQueueEntries respects lane filters, includeTerminal, and limit.
	payActive, err := store.ListLandQueueEntries(ctx, "acme", "payment", DefaultTargetRef, false, 0)
	if err != nil || len(payActive) != 2 || payActive[0].ID != "lq-3" || payActive[1].ID != "lq-2" {
		t.Fatalf("ListLandQueueEntries(payment, active) = %+v, err=%v", payActive, err)
	}
	payAll, err := store.ListLandQueueEntries(ctx, "acme", "payment", DefaultTargetRef, true, 0)
	if err != nil || len(payAll) != 4 {
		t.Fatalf("ListLandQueueEntries(payment, all) len=%d, want 4 (err=%v)", len(payAll), err)
	}
	payLimited, err := store.ListLandQueueEntries(ctx, "acme", "payment", DefaultTargetRef, true, 2)
	if err != nil || len(payLimited) != 2 || payLimited[0].ID != "lq-1" || payLimited[1].ID != "lq-3" {
		t.Fatalf("ListLandQueueEntries(payment, limit=2) = %+v, err=%v", payLimited, err)
	}

	// 7. PruneTerminalLandQueueEntries respects cutoff and limit, leaving active & recent terminal intact.
	cutoff := base.Add(-30 * 24 * time.Hour)
	pruned1, err := store.PruneTerminalLandQueueEntries(ctx, cutoff, 1)
	if err != nil || pruned1 != 1 {
		t.Fatalf("PruneTerminalLandQueueEntries(limit=1) = %d, err=%v (want 1)", pruned1, err)
	}
	if _, err := store.GetLandQueueEntry(ctx, "lq-1"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected oldest terminal lq-1 to be pruned first, err=%v", err)
	}
	pruned2, err := store.PruneTerminalLandQueueEntries(ctx, cutoff, 10)
	if err != nil || pruned2 != 1 {
		t.Fatalf("PruneTerminalLandQueueEntries(pass 2) = %d, err=%v (want 1)", pruned2, err)
	}
	if _, err := store.GetLandQueueEntry(ctx, "lq-5"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected second old terminal lq-5 to be pruned, err=%v", err)
	}
	// Recent terminal lq-4 and active lq-2, lq-3 must remain.
	for _, keepID := range []string{"lq-2", "lq-3", "lq-4"} {
		if _, err := store.GetLandQueueEntry(ctx, keepID); err != nil {
			t.Fatalf("expected %s to remain after pruning: %v", keepID, err)
		}
	}
	// Another prune pass is a no-op.
	pruned3, err := store.PruneTerminalLandQueueEntries(ctx, cutoff, 10)
	if err != nil || pruned3 != 0 {
		t.Fatalf("PruneTerminalLandQueueEntries(pass 3) = %d, err=%v (want 0)", pruned3, err)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
