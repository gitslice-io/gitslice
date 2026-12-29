package postgres

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore"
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

	if err := store.Workflows().PutRevision(ctx, storage.WorkflowRevisionRecord{
		RevisionDigest:   "sha256:log_archive_rev",
		AccountID:        "acme",
		WorkflowID:       "payment/ci",
		CompiledSpecJSON: `{"id":"payment/ci"}`,
		AuthorityDigest:  "sha256:log_archive_auth",
	}); err != nil {
		t.Fatalf("PutRevision: %v", err)
	}

	evDone, _, err := store.Workflows().IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "evt_log_done", AccountID: "acme", Kind: "push", RootEventID: "evt_log_done", TrustLevel: "trusted",
	}, "", "", "", 0)
	if err != nil {
		t.Fatalf("IngestDeduplicatedEvent done: %v", err)
	}
	// 1. Seed completed and active workflow runs with SQL logs BEFORE SetLogObjectStore is enabled.
	if _, _, err := store.Workflows().CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "inv_log_done",
		AccountID:      "acme",
		WorkflowID:     "payment/ci",
		EventID:        evDone,
		RevisionDigest: "sha256:log_archive_rev",
		InvocationKey:  "log-done",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation done: %v", err)
	}
	if err := store.Workflows().CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_done",
		InvocationID:    "inv_log_done",
		AccountID:       "acme",
		WorkflowID:      "payment/ci",
		Folder:          "/acme/payment",
		Action:          "bash",
		ExecutionTarget: "hosted",
		TrustClass:      "hosted",
	}); err != nil {
		t.Fatalf("CreateRootRun done: %v", err)
	}
	if _, _, err := store.Workflows().StartHostedRun(ctx, "wrun_done", "lease_done", 0, time.Minute); err != nil {
		t.Fatalf("StartHostedRun done: %v", err)
	}
	if _, _, err := store.Workflows().AppendRunLog(ctx, "wrun_done", 1, 0, "stdout", "line 1\n"); err != nil {
		t.Fatalf("AppendRunLog done 1: %v", err)
	}
	if _, _, err := store.Workflows().AppendRunLog(ctx, "wrun_done", 1, 0, "stderr", "warn 2\n"); err != nil {
		t.Fatalf("AppendRunLog done 2: %v", err)
	}
	exit0 := 0
	if _, err := store.Workflows().FinishRunAndPromoteStaged(ctx, "wrun_done", 1, "success", "none", &exit0); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged done: %v", err)
	}

	evActive, _, err := store.Workflows().IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
		ID: "evt_log_active", AccountID: "acme", Kind: "push", RootEventID: "evt_log_active", TrustLevel: "trusted",
	}, "", "", "", 0)
	if err != nil {
		t.Fatalf("IngestDeduplicatedEvent active: %v", err)
	}
	if _, _, err := store.Workflows().CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
		ID:             "inv_log_active",
		AccountID:      "acme",
		WorkflowID:     "payment/ci",
		EventID:        evActive,
		RevisionDigest: "sha256:log_archive_rev",
		InvocationKey:  "log-active",
		TrustLevel:     "trusted",
		MaxAttempts:    1,
	}); err != nil {
		t.Fatalf("CreateOrGetInvocation active: %v", err)
	}
	if err := store.Workflows().CreateRootRun(ctx, storage.WorkflowRunRecord{
		ID:              "wrun_active",
		InvocationID:    "inv_log_active",
		AccountID:       "acme",
		WorkflowID:      "payment/ci",
		Folder:          "/acme/payment",
		Action:          "bash",
		ExecutionTarget: "hosted",
		TrustClass:      "hosted",
	}); err != nil {
		t.Fatalf("CreateRootRun active: %v", err)
	}
	if _, _, err := store.Workflows().StartHostedRun(ctx, "wrun_active", "lease_active", 0, time.Minute); err != nil {
		t.Fatalf("StartHostedRun active: %v", err)
	}
	if _, _, err := store.Workflows().AppendRunLog(ctx, "wrun_active", 1, 0, "stdout", "still running...\n"); err != nil {
		t.Fatalf("AppendRunLog active: %v", err)
	}

	// Enable object-store log archiving.
	store.SetLogObjectStore(objStore)

	// 2. CompactRunLogs archives completed runs and deletes their SQL rows,
	// while leaving active non-terminal runs untouched in SQL.
	stats, err := store.CompactRunLogs(ctx, 10)
	if err != nil {
		t.Fatalf("CompactRunLogs: %v", err)
	}
	if stats.WorkflowRunsCompacted != 1 || stats.WorkflowLogRowsDeleted != 2 {
		t.Fatalf("unexpected workflow compaction stats: %+v", stats)
	}

	var doneSQLRows, activeSQLRows int
	_ = store.db.QueryRowContext(ctx, `select count(*) from workflow_run_logs where run_id = $1`, "wrun_done").Scan(&doneSQLRows)
	_ = store.db.QueryRowContext(ctx, `select count(*) from workflow_run_logs where run_id = $1`, "wrun_active").Scan(&activeSQLRows)
	if doneSQLRows != 0 || activeSQLRows != 1 {
		t.Fatalf("SQL row counts after compaction = (done=%d, active=%d), want (0, 1)", doneSQLRows, activeSQLRows)
	}

	// Verify compacted logs are still readable transparently via ListRunLogs.
	doneLogs, _, archivedSeq, _, err := store.Workflows().ListRunLogs(ctx, "wrun_done", 0, 100)
	if err != nil || archivedSeq != 2 || len(doneLogs) != 2 || doneLogs[0].Chunk != "line 1\n" || doneLogs[1].Stream != "stderr" {
		t.Fatalf("ListRunLogs(done) = (%+v, archivedSeq=%d, err=%v)", doneLogs, archivedSeq, err)
	}
	// Polling with afterSeq >= archivedSeq skips object store GET completely.
	getsBefore := objStore.gets.Load()
	tailLogs, _, _, _, err := store.Workflows().ListRunLogs(ctx, "wrun_done", 2, 100)
	if err != nil || len(tailLogs) != 0 {
		t.Fatalf("ListRunLogs(done, afterSeq=2) = %+v, err=%v", tailLogs, err)
	}
	if objStore.gets.Load() != getsBefore {
		t.Fatalf("expected afterSeq >= archivedSeq to skip object-store GET")
	}

	// 3. Late AppendRunLog after FinishRunAndPromoteStaged MUST fail closed with ErrStaleEpoch (lease released).
	if _, _, err := store.Workflows().AppendRunLog(ctx, "wrun_done", 1, 0, "stderr", "late rejected\n"); !errors.Is(err, storage.ErrStaleEpoch) {
		t.Fatalf("post-finish AppendRunLog err = %v, want ErrStaleEpoch", err)
	}
	// Finishing wrun_active allows the next CompactRunLogs pass to archive its SQL log cleanly.
	if _, err := store.Workflows().FinishRunAndPromoteStaged(ctx, "wrun_active", 1, "success", "none", &exit0); err != nil {
		t.Fatalf("FinishRunAndPromoteStaged active: %v", err)
	}
	stats2, err := store.CompactRunLogs(ctx, 10)
	if err != nil || stats2.WorkflowRunsCompacted != 1 || stats2.WorkflowLogRowsDeleted != 1 {
		t.Fatalf("second compaction stats = %+v, err=%v", stats2, err)
	}
	activeLogs, _, _, _, err := store.Workflows().ListRunLogs(ctx, "wrun_active", 0, 100)
	if err != nil || len(activeLogs) != 1 || activeLogs[0].Chunk != "still running...\n" {
		t.Fatalf("archived ListRunLogs(active) = %+v, err=%v", activeLogs, err)
	}

	// 4. CompactSQLStorage prunes expired workflow runs and removes their archived log objects.
	oldTime := time.Now().UTC().Add(-100 * 24 * time.Hour)
	if _, err := store.db.ExecContext(ctx, `update workflow_runs set finished_at = $1, updated_at = $1 where id = $2`, oldTime, "wrun_done"); err != nil {
		t.Fatalf("age wrun_done: %v", err)
	}
	sqlStats, err := store.CompactSQLStorage(ctx, 10, time.Time{}, time.Time{})
	if err != nil || sqlStats.WorkflowRunsDeleted != 1 {
		t.Fatalf("CompactSQLStorage = %+v, err=%v", sqlStats, err)
	}
	if _, err := fsStore.Get(ctx, storage.WorkflowRunLogObjectKey("wrun_done", 2), 0, 0); err == nil {
		t.Fatalf("expected CompactSQLStorage to delete expired workflow log object")
	}
}
