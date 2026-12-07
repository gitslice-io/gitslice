package postgres

import (
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

type countingLogObjectStore struct {
	objectstore.Store
	gets atomic.Int64
	puts atomic.Int64
}

func (s *countingLogObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	s.puts.Add(1)
	return s.Store.Put(ctx, key, r)
}

func (s *countingLogObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.gets.Add(1)
	return s.Store.Get(ctx, key, offset, length)
}

func TestRunLogObjectStoreOffloadAndCompaction(t *testing.T) {
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)
	objStore := &countingLogObjectStore{Store: fsStore}

	head, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "test log offloading",
	})
	if err != nil {
		t.Fatalf("Create changeset: %v", err)
	}
	ps, err := store.Changesets().AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
		BaseCommitId: head.GetCommitId(),
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset: %v", err)
	}
	psID := ps.GetId()

	// 1. Seed pre-existing SQL check_run_logs & automation_run_logs BEFORE
	// SetLogObjectStore is enabled (simulating historical DB rows).
	legacyCheck, err := store.Checks().CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		CheckName:   "payment/legacy",
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun legacy: %v", err)
	}
	if _, err := store.Checks().AppendCheckRunLog(ctx, legacyCheck.GetId(), 1, "stdout", "legacy step 1\n"); err != nil {
		t.Fatalf("AppendCheckRunLog legacy 1: %v", err)
	}
	if _, err := store.Checks().AppendCheckRunLog(ctx, legacyCheck.GetId(), 2, "stderr", "legacy warn\n"); err != nil {
		t.Fatalf("AppendCheckRunLog legacy 2: %v", err)
	}
	if _, err := store.Checks().UpdateCheckRunStatus(ctx, legacyCheck.GetId(), "passed", 0, "ok"); err != nil {
		t.Fatalf("UpdateCheckRunStatus legacy: %v", err)
	}

	activeCheck, err := store.Checks().CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		CheckName:   "payment/active",
		Provenance:  "ci",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun active: %v", err)
	}
	if _, err := store.Checks().AppendCheckRunLog(ctx, activeCheck.GetId(), 1, "stdout", "still running...\n"); err != nil {
		t.Fatalf("AppendCheckRunLog active: %v", err)
	}

	createdAutos, err := store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:           "arun_legacy_done",
			Account:      "acme",
			AutomationID: "payment/ci",
			Folder:       "/acme/payment",
			Action:       "bash",
			EventID:      "evt_1",
			EventKind:    "push",
			Status:       storage.AutomationRunQueued,
			MaxAttempts:  1,
		},
		{
			ID:           "arun_active",
			Account:      "acme",
			AutomationID: "payment/deploy",
			Folder:       "/acme/payment",
			Action:       "bash",
			EventID:      "evt_2",
			EventKind:    "push",
			Status:       storage.AutomationRunQueued,
			MaxAttempts:  1,
		},
	})
	if err != nil || len(createdAutos) != 2 {
		t.Fatalf("CreateAutomationRuns: err=%v len=%d", err, len(createdAutos))
	}
	if _, err := store.Automations().AppendAutomationRunLog(ctx, "arun_legacy_done", "stdout", "auto line 1\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog legacy 1: %v", err)
	}
	if _, err := store.Automations().AppendAutomationRunLog(ctx, "arun_legacy_done", "stdout", "auto line 2\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog legacy 2: %v", err)
	}
	if _, err := store.Automations().UpdateAutomationRun(ctx, "arun_legacy_done", []string{storage.AutomationRunQueued}, storage.AutomationRunUpdate{
		Status: storage.AutomationRunSucceeded,
	}); err != nil {
		t.Fatalf("UpdateAutomationRun legacy: %v", err)
	}
	if _, err := store.Automations().AppendAutomationRunLog(ctx, "arun_active", "stdout", "auto running...\n"); err != nil {
		t.Fatalf("AppendAutomationRunLog active: %v", err)
	}

	// Enable object-store log archiving.
	store.SetLogObjectStore(objStore)

	// 2. CompactRunLogs archives legacy terminal runs and deletes their SQL rows,
	// while leaving active non-terminal runs untouched in SQL.
	stats, err := store.CompactRunLogs(ctx, 10)
	if err != nil {
		t.Fatalf("CompactRunLogs: %v", err)
	}
	if stats.CheckRunsCompacted != 1 || stats.CheckLogRowsDeleted != 2 {
		t.Fatalf("unexpected check compaction stats: %+v", stats)
	}
	if stats.AutomationRunsCompacted != 1 || stats.AutomationLogRowsDeleted != 2 {
		t.Fatalf("unexpected automation compaction stats: %+v", stats)
	}

	var legacyCheckSQLRows, activeCheckSQLRows, legacyAutoSQLRows, activeAutoSQLRows int
	_ = store.db.QueryRowContext(ctx, `select count(*) from check_run_logs where run_id = $1`, legacyCheck.GetId()).Scan(&legacyCheckSQLRows)
	_ = store.db.QueryRowContext(ctx, `select count(*) from check_run_logs where run_id = $1`, activeCheck.GetId()).Scan(&activeCheckSQLRows)
	_ = store.db.QueryRowContext(ctx, `select count(*) from automation_run_logs where run_id = $1`, "arun_legacy_done").Scan(&legacyAutoSQLRows)
	_ = store.db.QueryRowContext(ctx, `select count(*) from automation_run_logs where run_id = $1`, "arun_active").Scan(&activeAutoSQLRows)
	if legacyCheckSQLRows != 0 || activeCheckSQLRows != 1 || legacyAutoSQLRows != 0 || activeAutoSQLRows != 1 {
		t.Fatalf("SQL row counts after compaction = check(legacy=%d,active=%d) auto(legacy=%d,active=%d)",
			legacyCheckSQLRows, activeCheckSQLRows, legacyAutoSQLRows, activeAutoSQLRows)
	}

	// Verify compacted logs are still readable transparently via ListCheckRunLogs & ListAutomationRunLogs.
	legacyCheckLogs, err := store.Checks().ListCheckRunLogs(ctx, legacyCheck.GetId(), 0)
	if err != nil || len(legacyCheckLogs) != 2 || legacyCheckLogs[0].GetChunk() != "legacy step 1\n" || legacyCheckLogs[1].GetStream() != "stderr" {
		t.Fatalf("ListCheckRunLogs(legacy) = %+v, err=%v", legacyCheckLogs, err)
	}
	// Polling with afterSeq >= archivedSeq skips object store GET completely.
	getsBefore := objStore.gets.Load()
	tailLogs, err := store.Checks().ListCheckRunLogs(ctx, legacyCheck.GetId(), 2)
	if err != nil || len(tailLogs) != 0 {
		t.Fatalf("ListCheckRunLogs(legacy, afterSeq=2) = %+v, err=%v", tailLogs, err)
	}
	if objStore.gets.Load() != getsBefore {
		t.Fatalf("expected afterSeq >= archivedSeq to skip object-store GET")
	}

	legacyAutoLogs, err := store.Automations().ListAutomationRunLogs(ctx, "arun_legacy_done", 0, 100)
	if err != nil || len(legacyAutoLogs) != 2 || legacyAutoLogs[0].Chunk != "auto line 1\n" || legacyAutoLogs[1].Seq != 2 {
		t.Fatalf("ListAutomationRunLogs(legacy) = %+v, err=%v", legacyAutoLogs, err)
	}

	// 3. User-uploaded local container check run writes directly to object store
	// (0 rows ever touch check_run_logs).
	selfCheck, err := store.Checks().CreateCheckRun(ctx, storage.CheckRunInput{
		ChangesetID: cs.GetId(),
		PatchsetID:  psID,
		CheckName:   "payment/local-container",
		Provenance:  "self",
		Status:      "running",
	})
	if err != nil {
		t.Fatalf("CreateCheckRun self: %v", err)
	}
	if _, err := store.Checks().UpdateCheckRunStatus(ctx, selfCheck.GetId(), "passed", 0, "ok"); err != nil {
		t.Fatalf("UpdateCheckRunStatus self: %v", err)
	}
	inserted, err := store.Checks().AppendCheckRunLog(ctx, selfCheck.GetId(), 1, "stdout", "PASS local container\n")
	if err != nil || !inserted {
		t.Fatalf("AppendCheckRunLog self = (%v, %v), want (true, nil)", inserted, err)
	}
	// Duplicate seq=1 delivery is idempotent.
	dupInserted, err := store.Checks().AppendCheckRunLog(ctx, selfCheck.GetId(), 1, "stdout", "PASS local container\n")
	if err != nil || dupInserted {
		t.Fatalf("duplicate AppendCheckRunLog self = (%v, %v), want (false, nil)", dupInserted, err)
	}
	var selfSQLRows int
	_ = store.db.QueryRowContext(ctx, `select count(*) from check_run_logs where run_id = $1`, selfCheck.GetId()).Scan(&selfSQLRows)
	if selfSQLRows != 0 {
		t.Fatalf("expected 0 SQL rows for user-uploaded check run, got %d", selfSQLRows)
	}
	selfLogs, err := store.Checks().ListCheckRunLogs(ctx, selfCheck.GetId(), 0)
	if err != nil || len(selfLogs) != 1 || selfLogs[0].GetChunk() != "PASS local container\n" {
		t.Fatalf("ListCheckRunLogs(self) = %+v, err=%v", selfLogs, err)
	}

	// 4. Active hosted CI check run auto-compacts as soon as UpdateCheckRunStatus
	// transitions it to a terminal status.
	if _, err := store.Checks().UpdateCheckRunStatus(ctx, activeCheck.GetId(), "passed", 0, "done"); err != nil {
		t.Fatalf("UpdateCheckRunStatus active: %v", err)
	}
	_ = store.db.QueryRowContext(ctx, `select count(*) from check_run_logs where run_id = $1`, activeCheck.GetId()).Scan(&activeCheckSQLRows)
	if activeCheckSQLRows != 0 {
		t.Fatalf("expected inline compaction to remove activeCheck SQL rows on finish, got %d", activeCheckSQLRows)
	}
	activeLogs, err := store.Checks().ListCheckRunLogs(ctx, activeCheck.GetId(), 0)
	if err != nil || len(activeLogs) != 1 || activeLogs[0].GetChunk() != "still running...\n" {
		t.Fatalf("ListCheckRunLogs(active) = %+v, err=%v", activeLogs, err)
	}

	// 5. Late automation log appended after archival gets monotonic seq=3,
	// reads cleanly merged, and cleans up on next CompactRunLogs.
	lateSeq, err := store.Automations().AppendAutomationRunLog(ctx, "arun_legacy_done", "stderr", "late line 3\n")
	if err != nil || lateSeq != 3 {
		t.Fatalf("late AppendAutomationRunLog = (%d, %v), want (3, nil)", lateSeq, err)
	}
	mergedAutoLogs, err := store.Automations().ListAutomationRunLogs(ctx, "arun_legacy_done", 0, 100)
	if err != nil || len(mergedAutoLogs) != 3 || mergedAutoLogs[2].Seq != 3 || mergedAutoLogs[2].Chunk != "late line 3\n" {
		t.Fatalf("merged ListAutomationRunLogs = %+v, err=%v", mergedAutoLogs, err)
	}
	stats2, err := store.CompactRunLogs(ctx, 10)
	if err != nil || stats2.AutomationRunsCompacted != 1 || stats2.AutomationLogRowsDeleted != 1 {
		t.Fatalf("re-compaction stats = %+v, err=%v", stats2, err)
	}
	recompactedLogs, err := store.Automations().ListAutomationRunLogs(ctx, "arun_legacy_done", 0, 100)
	if err != nil || len(recompactedLogs) != 3 || recompactedLogs[2].Chunk != "late line 3\n" {
		t.Fatalf("recompacted ListAutomationRunLogs = %+v, err=%v", recompactedLogs, err)
	}

	// 6. PruneAutomationRuns removes expired archived objects from object store.
	if err := store.Automations().PruneAutomationRuns(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("PruneAutomationRuns: %v", err)
	}
	if _, err := fsStore.Get(ctx, storage.AutomationRunLogObjectKey("arun_legacy_done", 3), 0, 0); err == nil {
		t.Fatalf("expected PruneAutomationRuns to delete expired automation log object")
	}
}
