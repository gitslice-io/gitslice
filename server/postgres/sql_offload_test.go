package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestSQLStorageOffloadAndQueuePruning(t *testing.T) {
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)

	head, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}

	// Upload a blob so patchset edits + GC verification use a real blob.
	blobBytes := []byte("package payment\nconst Version = 1\n")
	sum := sha256.Sum256(blobBytes)
	blobHash := "sha256:" + hex.EncodeToString(sum[:])
	if err := fsStore.Put(ctx, objectstore.BlobKey(blobHash), bytes.NewReader(blobBytes)); err != nil {
		t.Fatalf("Put blob: %v", err)
	}
	if err := store.Blobs().Upsert(ctx, "blob_offload_1", blobHash, int64(len(blobBytes)), objectstore.BlobKey(blobHash)); err != nil {
		t.Fatalf("Upsert blob: %v", err)
	}

	// 1. Seed pre-existing SQL rows BEFORE SetLogObjectStore is enabled.
	// 1a. Outbox: old processed (prune), old dead-lettered (prune), recent processed (keep), recent dead-lettered (keep), unprocessed (keep).
	now := time.Now().UTC()
	oldTime := now.Add(-10 * 24 * time.Hour)
	recentTime := now.Add(-12 * time.Hour)
	if _, err := store.db.ExecContext(ctx, `
		insert into outbox (kind, target_ref, payload, created_at, processed_at, failed_at)
		values
			('commit_published', $1, '{"old":true}', $2, $2, null),
			('commit_published', $1, '{"old_dead":true}', $2, null, $2),
			('commit_published', $1, '{"recent":true}', $3, $3, null),
			('commit_published', $1, '{"recent_dead":true}', $3, null, $3),
			('commit_published', $1, '{"pending":true}', $2, null, null)
	`, DefaultTargetRef, oldTime, recentTime); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}

	// 1b. Patchsets seeded in SQL before object-store offload: one >= 2 KiB
	// (should offload) and one tiny < 2 KiB (should remain inline).
	csLegacy, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "legacy patchset",
	})
	if err != nil {
		t.Fatalf("Create legacy changeset: %v", err)
	}
	largePaths := make([]string, 0, 32)
	largeEdits := make([]*corev1.FileEdit, 0, 32)
	for i := 0; i < 32; i++ {
		p := fmt.Sprintf("/acme/payment/generated_module_%02d_%s.go", i, strings.Repeat("x", 32))
		largePaths = append(largePaths, p)
		largeEdits = append(largeEdits, &corev1.FileEdit{
			Op: "upsert", Path: p, BlobId: "blob_offload_1", ContentHash: blobHash, Mode: 0o100644,
		})
	}
	psLegacy, err := store.Changesets().AddPatchset(ctx, csLegacy.GetId(), "", &corev1.Patchset{
		BaseCommitId: head.GetCommitId(),
		Author:       "user_alice",
		ChangedPaths: largePaths,
		FileEdits:    largeEdits,
	})
	if err != nil {
		t.Fatalf("AddPatchset legacy: %v", err)
	}
	csTiny, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "tiny patchset",
	})
	if err != nil {
		t.Fatalf("Create tiny changeset: %v", err)
	}
	psTiny, err := store.Changesets().AddPatchset(ctx, csTiny.GetId(), "", &corev1.Patchset{
		BaseCommitId: head.GetCommitId(),
		Author:       "user_alice",
		ChangedPaths: []string{"/acme/payment/tiny.go"},
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/tiny.go", BlobId: "blob_offload_1", ContentHash: blobHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatalf("AddPatchset tiny: %v", err)
	}

	// 1c. pending_publish: old published (prune), recent published (keep), active pending (keep).
	// pending_publish has a unique constraint on changeset_id, so use three distinct changesets.
	csRecentPP, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "recent published pending_publish",
	})
	if err != nil {
		t.Fatalf("Create csRecentPP: %v", err)
	}
	psRecentPP, err := store.Changesets().AddPatchset(ctx, csRecentPP.GetId(), "", &corev1.Patchset{
		BaseCommitId: head.GetCommitId(),
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset psRecentPP: %v", err)
	}
	csActivePP, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "active pending_publish",
	})
	if err != nil {
		t.Fatalf("Create csActivePP: %v", err)
	}
	psActivePP, err := store.Changesets().AddPatchset(ctx, csActivePP.GetId(), "", &corev1.Patchset{
		BaseCommitId: head.GetCommitId(),
		Author:       "user_alice",
	})
	if err != nil {
		t.Fatalf("AddPatchset psActivePP: %v", err)
	}
	oldPendingTime := now.Add(-40 * 24 * time.Hour)
	if _, err := store.db.ExecContext(ctx, `
		insert into pending_publish (id, changeset_id, patchset_id, target_ref, base_ref_commit_id, status, created_at, updated_at, published_at)
		values
			('pp_old_pub', $1, $2, $3, $4, 'published', $5, $5, $5),
			('pp_recent_pub', $6, $7, $3, $4, 'published', $8, $8, $8),
			('pp_active', $9, $10, $3, $4, 'pending', $5, $5, null)
	`, csLegacy.GetId(), psLegacy.GetId(), DefaultTargetRef, head.GetCommitId(), oldPendingTime,
		csRecentPP.GetId(), psRecentPP.GetId(), recentTime,
		csActivePP.GetId(), psActivePP.GetId()); err != nil {
		t.Fatalf("seed pending_publish: %v", err)
	}

	// 1d. Historical blame_snapshots row stored inline in SQL bytea.
	legacyBlame := storage.BlameSnapshot{
		CommitID:    "sha256:legacy_blame_commit",
		Path:        "/acme/payment/version.go",
		ContentHash: blobHash,
		Owners:      []string{"sha256:legacy_blame_commit", "sha256:legacy_blame_commit"},
	}
	if err := store.Blames().PutBlameSnapshot(ctx, legacyBlame); err != nil {
		t.Fatalf("PutBlameSnapshot legacy: %v", err)
	}

	// 1e. Historical automation_runs rows sharing an identical spec.
	sharedSpec := []byte(`{"id":"payment/test","action":{"bash":{"run":"go test ./..."}}}`)
	runPayload := []byte(`{"event":"changeset.updated","paths":["/acme/payment/version.go"],"detail":"` + strings.Repeat("payload-chunk-", 200) + `"}`)
	tinyRunPayload := []byte(`{"event":"changeset.updated","paths":["/acme/payment/tiny.go"]}`)
	_, err = store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{
		{
			ID:           "arun_offload_done_1",
			Account:      "acme",
			AutomationID: "payment/test",
			Folder:       "/acme/payment",
			Action:       "bash",
			EventID:      "evt_offload_1",
			EventKind:    "changeset.updated",
			Spec:         sharedSpec,
			Payload:      runPayload,
			State:        []byte(`{"attempt":1}`),
			Outputs:      map[string]string{"result": "pass"},
			Status:       storage.AutomationRunSucceeded,
			MaxAttempts:  1,
		},
		{
			ID:           "arun_offload_done_2",
			Account:      "acme",
			AutomationID: "payment/test",
			Folder:       "/acme/payment",
			Action:       "bash",
			EventID:      "evt_offload_2",
			EventKind:    "changeset.updated",
			Spec:         sharedSpec,
			Payload:      runPayload,
			Status:       storage.AutomationRunFailed,
			MaxAttempts:  1,
		},
		{
			ID:           "arun_offload_tiny",
			Account:      "acme",
			AutomationID: "payment/test",
			Folder:       "/acme/payment",
			Action:       "bash",
			EventID:      "evt_offload_tiny",
			EventKind:    "changeset.updated",
			Spec:         sharedSpec,
			Payload:      tinyRunPayload,
			Status:       storage.AutomationRunSucceeded,
			MaxAttempts:  1,
		},
		{
			ID:           "arun_offload_active",
			Account:      "acme",
			AutomationID: "payment/test",
			Folder:       "/acme/payment",
			Action:       "bash",
			EventID:      "evt_offload_3",
			EventKind:    "changeset.updated",
			Spec:         sharedSpec,
			Payload:      runPayload,
			Status:       storage.AutomationRunQueued,
			MaxAttempts:  1,
		},
	})
	if err != nil {
		t.Fatalf("CreateAutomationRuns legacy: %v", err)
	}

	// 1f. Check runs: old terminal (>90d) with archived log object + SQL log row,
	// recent terminal (<90d), and active running check run.
	oldCheckTime := now.Add(-100 * 24 * time.Hour)
	oldCheckLogKey := "check-logs/v1/run_old_terminal.ndjson.gz"
	if err := fsStore.Put(ctx, oldCheckLogKey, bytes.NewReader([]byte("old log"))); err != nil {
		t.Fatalf("Put old check log: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into check_runs (id, changeset_id, patchset_id, check_name, provenance, attempt, status, started_at, finished_at, created_at, log_object_key)
		values
			('run_old_terminal', 'cs_missing_orphan', 'ps_missing_orphan', 'unit', 'ci', 1, 'passed', $3, $3, $3, $4),
			('run_recent_terminal', $1, $2, 'lint', 'ci', 1, 'failed', $5, $5, $5, ''),
			('run_active', $1, $2, 'build', 'ci', 1, 'running', $3, null, $3, '')
	`, csLegacy.GetId(), psLegacy.GetId(), oldCheckTime, oldCheckLogKey, recentTime); err != nil {
		t.Fatalf("seed check_runs: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into check_run_logs (id, run_id, seq, stream, chunk)
		values ('log_old_1', 'run_old_terminal', 1, 'stdout', 'ok')
	`); err != nil {
		t.Fatalf("seed check_run_logs: %v", err)
	}

	// 2. Enable object-store offload and run CompactSQLStorage.
	store.SetLogObjectStore(fsStore)
	stats, err := store.CompactSQLStorage(ctx, 100, now.Add(-7*24*time.Hour), now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("CompactSQLStorage: %v", err)
	}
	if stats.OutboxRowsDeleted != 2 {
		t.Fatalf("OutboxRowsDeleted = %d, want 2 (1 processed + 1 dead-letter; stats=%+v)", stats.OutboxRowsDeleted, stats)
	}
	if stats.PendingPublishRowsDeleted != 1 {
		t.Fatalf("PendingPublishRowsDeleted = %d, want 1 (stats=%+v)", stats.PendingPublishRowsDeleted, stats)
	}
	if stats.BlameSnapshotsOffloaded != 1 {
		t.Fatalf("BlameSnapshotsOffloaded = %d, want 1", stats.BlameSnapshotsOffloaded)
	}
	if stats.PatchsetsOffloaded != 1 {
		t.Fatalf("PatchsetsOffloaded = %d, want 1 (tiny patchset must stay inline)", stats.PatchsetsOffloaded)
	}
	if stats.AutomationSpecsOffloaded != 4 {
		t.Fatalf("AutomationSpecsOffloaded = %d, want 4", stats.AutomationSpecsOffloaded)
	}
	if stats.AutomationDataOffloaded != 2 {
		t.Fatalf("AutomationDataOffloaded = %d, want 2 (active queued and tiny runs must stay inline)", stats.AutomationDataOffloaded)
	}
	var remainingCheckRuns int
	if err := store.db.QueryRowContext(ctx, `select count(*) from check_runs where id in ('run_old_terminal', 'run_recent_terminal', 'run_active')`).Scan(&remainingCheckRuns); err != nil || remainingCheckRuns != 2 {
		t.Fatalf("remaining seeded check_runs = %d (err=%v), want 2 (run_old_terminal pruned)", remainingCheckRuns, err)
	}
	if _, err := fsStore.Get(ctx, oldCheckLogKey, 0, 0); err == nil {
		t.Fatalf("expected pruned check_run log object %q to be deleted", oldCheckLogKey)
	}

	// Verify SQL columns were actually cleared/pruned for large payloads and kept inline for tiny ones.
	var blameDataLen int
	if err := store.db.QueryRowContext(ctx, `select octet_length(data) from blame_snapshots where commit_id = $1 and path = $2`,
		legacyBlame.CommitID, legacyBlame.Path).Scan(&blameDataLen); err != nil || blameDataLen != 0 {
		t.Fatalf("expected blame_snapshots.data cleared to 0 bytes, got len=%d err=%v", blameDataLen, err)
	}
	var psEditsJSON, psPayloadKey string
	if err := store.db.QueryRowContext(ctx, `select file_edits::text, payload_object_key from patchsets where id = $1`,
		psLegacy.GetId()).Scan(&psEditsJSON, &psPayloadKey); err != nil || strings.TrimSpace(psEditsJSON) != "[]" || !strings.HasPrefix(psPayloadKey, "patchsets/v1/") {
		t.Fatalf("expected patchset JSONB cleared & offloaded, got edits=%q key=%q err=%v", psEditsJSON, psPayloadKey, err)
	}
	var tinyEditsJSON, tinyPayloadKey string
	if err := store.db.QueryRowContext(ctx, `select file_edits::text, payload_object_key from patchsets where id = $1`,
		psTiny.GetId()).Scan(&tinyEditsJSON, &tinyPayloadKey); err != nil || strings.TrimSpace(tinyEditsJSON) == "[]" || tinyPayloadKey != "" {
		t.Fatalf("expected tiny patchset to stay inline in SQL, got edits=%q key=%q err=%v", tinyEditsJSON, tinyPayloadKey, err)
	}
	var doneSpecKey, doneDataKey, tinyDataKey, activeDataKey string
	_ = store.db.QueryRowContext(ctx, `select spec_object_key, data_object_key from automation_runs where id = 'arun_offload_done_1'`).Scan(&doneSpecKey, &doneDataKey)
	_ = store.db.QueryRowContext(ctx, `select data_object_key from automation_runs where id = 'arun_offload_tiny'`).Scan(&tinyDataKey)
	_ = store.db.QueryRowContext(ctx, `select data_object_key from automation_runs where id = 'arun_offload_active'`).Scan(&activeDataKey)
	if !strings.HasPrefix(doneSpecKey, "automation-specs/v1/") || !strings.HasPrefix(doneDataKey, "automation-data/v1/") || tinyDataKey != "" || activeDataKey != "" {
		t.Fatalf("unexpected automation keys: doneSpec=%q doneData=%q tinyData=%q activeData=%q", doneSpecKey, doneDataKey, tinyDataKey, activeDataKey)
	}

	// Verify transparent reads return identical data.
	blames, err := store.Blames().BlameSnapshots(ctx, []string{legacyBlame.CommitID})
	if err != nil || blames[legacyBlame.CommitID][legacyBlame.Path] == nil || len(blames[legacyBlame.CommitID][legacyBlame.Path].Owners) != 2 {
		t.Fatalf("BlameSnapshots after offload = %+v, err=%v", blames, err)
	}
	gotCS, err := store.Changesets().Get(ctx, csLegacy.GetId())
	if err != nil || len(gotCS.GetPatchsets()) != 1 || len(gotCS.GetPatchsets()[0].GetFileEdits()) != len(largeEdits) || gotCS.GetPatchsets()[0].GetFileEdits()[0].GetBlobId() != "blob_offload_1" {
		t.Fatalf("Changesets().Get after offload = %+v, err=%v", gotCS, err)
	}
	gotTinyCS, err := store.Changesets().Get(ctx, csTiny.GetId())
	if err != nil || len(gotTinyCS.GetPatchsets()) != 1 || len(gotTinyCS.GetPatchsets()[0].GetFileEdits()) != 1 {
		t.Fatalf("Changesets().Get(tiny) = %+v, err=%v", gotTinyCS, err)
	}
	// GC still marks blobs referenced by offloaded patchsets as reachable!
	gcReport, err := store.ReportUnreachable(ctx, fsStore, storage.GCOptions{})
	if err != nil {
		t.Fatalf("ReportUnreachable: %v", err)
	}
	if gcReport.OrphanBlobCount != 0 {
		t.Fatalf("expected blob_offload_1 to remain reachable after patchset offload, got gcReport=%+v", gcReport)
	}
	gotRun, err := store.Automations().GetAutomationRun(ctx, "arun_offload_done_1")
	if err != nil || !jsonEqual(gotRun.Spec, sharedSpec) || !jsonEqual(gotRun.Payload, runPayload) || gotRun.Outputs["result"] != "pass" {
		t.Fatalf("GetAutomationRun after offload = %+v, err=%v", gotRun, err)
	}
	gotTinyRun, err := store.Automations().GetAutomationRun(ctx, "arun_offload_tiny")
	if err != nil || !jsonEqual(gotTinyRun.Spec, sharedSpec) || !jsonEqual(gotTinyRun.Payload, tinyRunPayload) {
		t.Fatalf("GetAutomationRun(tiny) = %+v, err=%v", gotTinyRun, err)
	}

	// Second compaction pass must be a no-op (no infinite loop).
	stats2, err := store.CompactSQLStorage(ctx, 100, now.Add(-7*24*time.Hour), now.Add(-30*24*time.Hour))
	if err != nil || stats2.TotalItemsProcessed() != 0 {
		t.Fatalf("expected second CompactSQLStorage pass to be a no-op, got %+v err=%v", stats2, err)
	}

	// 3. Verify NEW writes go directly to object storage with 0 SQL blob/JSONB payload.
	newBlame := storage.BlameSnapshot{
		CommitID:    "sha256:new_blame_commit",
		Path:        "/acme/payment/new.go",
		ContentHash: blobHash,
		Owners:      []string{"sha256:new_blame_commit"},
	}
	if err := store.Blames().PutBlameSnapshot(ctx, newBlame); err != nil {
		t.Fatalf("PutBlameSnapshot new: %v", err)
	}
	_ = store.db.QueryRowContext(ctx, `select octet_length(data) from blame_snapshots where commit_id = $1 and path = $2`,
		newBlame.CommitID, newBlame.Path).Scan(&blameDataLen)
	if blameDataLen != 0 {
		t.Fatalf("expected direct PutBlameSnapshot to store 0 bytes in SQL, got %d", blameDataLen)
	}
	newBlames, err := store.Blames().BlameSnapshots(ctx, []string{newBlame.CommitID})
	if err != nil || newBlames[newBlame.CommitID][newBlame.Path] == nil {
		t.Fatalf("BlameSnapshots(new) = %+v, err=%v", newBlames, err)
	}

	// Completing the active automation run auto-offloads its data inline.
	if _, err := store.Automations().UpdateAutomationRun(ctx, "arun_offload_active", []string{storage.AutomationRunQueued}, storage.AutomationRunUpdate{
		Status: storage.AutomationRunSucceeded,
	}); err != nil {
		t.Fatalf("UpdateAutomationRun active->succeeded: %v", err)
	}
	_ = store.db.QueryRowContext(ctx, `select data_object_key from automation_runs where id = 'arun_offload_active'`).Scan(&activeDataKey)
	if !strings.HasPrefix(activeDataKey, "automation-data/v1/") {
		t.Fatalf("expected inline automation data offload on finish, got %q", activeDataKey)
	}

	// Pruning deletes per-run data_object_key while preserving shared content-addressed spec_object_key!
	if err := store.Automations().PruneAutomationRuns(ctx, now.Add(time.Hour)); err != nil {
		t.Fatalf("PruneAutomationRuns: %v", err)
	}
	if _, err := fsStore.Get(ctx, doneDataKey, 0, 0); err == nil {
		t.Fatalf("expected PruneAutomationRuns to delete per-run data object %q", doneDataKey)
	}
	if rc, err := fsStore.Get(ctx, doneSpecKey, 0, 0); err != nil {
		t.Fatalf("expected PruneAutomationRuns to preserve shared content-addressed spec object %q: %v", doneSpecKey, err)
	} else {
		_ = rc.Close()
	}
}

func TestMigration0104ScalabilityIndexesValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	const filename = "0106_scalability_indexes_and_retention.sql"
	pg := findMigration(loadMigrationsFor(defaultDialect), filename)
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"idx_blame_snapshots_inline_data",
		"idx_patchsets_unoffloaded_payload",
		"idx_automation_runs_unoffloaded_spec",
		"idx_automation_runs_unoffloaded_data",
		"idx_automation_runs_finished_at",
		"idx_pending_publish_finished_updated_at",
		"idx_webhook_events_fanned_out_at",
		"idx_outbox_ref_unprocessed",
		"idx_outbox_processed_at",
		"idx_outbox_failed_at",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres %s missing %q:\n%s", filename, want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), filename)
	if len(my.statements) == 0 {
		t.Fatalf("mysql %s has no statements", filename)
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql %s statement %d is comment-only: %q", filename, i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.Contains(upperSQL, "IF NOT EXISTS") {
			t.Fatalf("mysql %s uses unsupported IF NOT EXISTS: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, " WHERE ") {
			t.Fatalf("mysql %s uses unsupported partial index WHERE clause: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, " GIN ") || strings.Contains(upperSQL, "USING GIN") {
			t.Fatalf("mysql %s uses unsupported GIN index: %s", filename, stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"idx_blame_snapshots_unoffloaded",
		"idx_patchsets_unoffloaded_payload",
		"idx_automation_runs_unoffloaded_spec",
		"idx_automation_runs_unoffloaded_data",
		"idx_automation_runs_finished_at",
		"idx_pending_publish_finished_updated_at",
		"idx_webhook_events_fanned_out_at",
		"idx_outbox_processed_at",
		"idx_outbox_failed_at",
		"idx_check_runs_finished_at",
	} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql %s missing %q:\n%s", filename, want, myJoined)
		}
	}
}

func jsonEqual(a, b []byte) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	na, _ := json.Marshal(va)
	nb, _ := json.Marshal(vb)
	return bytes.Equal(na, nb)
}

func TestMigration0105SQLPruningIndexesValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	pg := findMigration(loadMigrationsFor(defaultDialect), "0105_sql_pruning_indexes.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"idx_sessions_expires_at",
		"idx_notifications_created_at",
		"idx_notifications_read_created_at",
		"idx_check_runs_finished_at",
		"idx_check_runs_superseded_by_run_id",
		"idx_check_results_updated_at",
		"idx_blame_snapshots_created_at",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0105_sql_pruning_indexes.sql missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0105_sql_pruning_indexes.sql")
	if len(my.statements) == 0 {
		t.Fatal("mysql 0105_sql_pruning_indexes.sql has no statements")
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql 0105_sql_pruning_indexes.sql statement %d is comment-only: %q", i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.Contains(upperSQL, "IF NOT EXISTS") {
			t.Fatalf("mysql 0105_sql_pruning_indexes.sql uses unsupported IF NOT EXISTS: %s", stmt)
		}
		if strings.Contains(upperSQL, " WHERE ") {
			t.Fatalf("mysql 0105_sql_pruning_indexes.sql uses unsupported partial index WHERE clause: %s", stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"idx_sessions_expires_at",
		"idx_notifications_created_at",
		"idx_check_runs_finished_at",
		"idx_check_runs_superseded_by_run_id",
		"idx_check_results_updated_at",
		"idx_blame_snapshots_created_at",
	} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql 0105_sql_pruning_indexes.sql missing %q:\n%s", want, myJoined)
		}
	}
}

func TestMigration0105SQLPruningIndexesApplied(t *testing.T) {
	ctx, store := newPostgresTestStore(t)

	for _, name := range []string{
		"idx_sessions_expires_at",
		"idx_notifications_created_at",
		"idx_notifications_read_created_at",
		"idx_check_runs_finished_at",
		"idx_check_runs_superseded_by_run_id",
		"idx_check_results_updated_at",
		"idx_blame_snapshots_created_at",
	} {
		var exists bool
		err := store.db.QueryRowContext(ctx, `
			select exists(
				select 1
				from pg_indexes
				where schemaname = current_schema()
				  and indexname = $1
			)
		`, name).Scan(&exists)
		if err != nil {
			t.Fatalf("check index %s: %v", name, err)
		}
		if !exists {
			t.Fatalf("expected index %s to exist after Migrate()", name)
		}
	}
}

func TestCompactSQLStorage_OperationalTablePruning(t *testing.T) {
	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)

	head, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	now := time.Now().UTC()
	old100d := now.Add(-100 * 24 * time.Hour)
	old101d := now.Add(-101 * 24 * time.Hour)
	old95d := now.Add(-95 * 24 * time.Hour)
	old45d := now.Add(-45 * 24 * time.Hour)
	old40d := now.Add(-40 * 24 * time.Hour)
	recent10d := now.Add(-10 * 24 * time.Hour)

	// --- 1. Sessions: expired vs active ---
	if _, err := store.db.ExecContext(ctx, `
		insert into sessions (id, subject_id, token_hash, expires_at, revoked_at, created_at)
		values
			('sess_expired_active', 'user_alice', 'tok_exp_1', $1, null, $2),
			('sess_expired_revoked', 'user_alice', 'tok_exp_2', $1, $2, $2),
			('sess_active_future', 'user_alice', 'tok_act_1', $3, null, $4),
			('sess_revoked_future', 'user_alice', 'tok_act_2', $3, $4, $4)
	`, now.Add(-2*time.Hour), now.Add(-48*time.Hour), now.Add(24*time.Hour), now.Add(-1*time.Hour)); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	// --- 2. Notifications: read >30d, read <30d, unread 45d (keep), unread >90d (delete), read >90d (delete) ---
	if _, err := store.db.ExecContext(ctx, `
		insert into notifications (id, recipient_subject_id, kind, title, read_at, created_at)
		values
			('ntf_read_40d', 'user_alice', 'approval', 'read 40d', $1, $2),
			('ntf_read_10d', 'user_alice', 'approval', 'read 10d', $3, $4),
			('ntf_unread_45d', 'user_alice', 'approval', 'unread 45d', null, $5),
			('ntf_unread_95d', 'user_alice', 'approval', 'unread 95d', null, $6),
			('ntf_read_95d', 'user_alice', 'approval', 'read 95d', $1, $6),
			('ntf_unread_10d', 'user_alice', 'approval', 'unread 10d', null, $4)
	`, now.Add(-20*24*time.Hour), old40d, now.Add(-5*24*time.Hour), recent10d, old45d, old95d); err != nil {
		t.Fatalf("seed notifications: %v", err)
	}

	// --- 3. Check runs & check results across open, draft, pending_publish, submitted, abandoned, terminal_discarded, orphaned ---
	createCSWithStatus := func(title, status string) (string, string) {
		t.Helper()
		cs, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
			TargetRef:      DefaultTargetRef,
			BaseCommitId:   head.GetCommitId(),
			Title:          title,
		})
		if err != nil {
			t.Fatalf("Create changeset %s: %v", title, err)
		}
		ps, err := store.Changesets().AddPatchset(ctx, cs.GetId(), "", &corev1.Patchset{
			BaseCommitId: head.GetCommitId(),
			Author:       "user_alice",
		})
		if err != nil {
			t.Fatalf("AddPatchset %s: %v", title, err)
		}
		if _, err := store.db.ExecContext(ctx, `update changesets set status = $1 where id = $2`, status, cs.GetId()); err != nil {
			t.Fatalf("set changeset status %s=%s: %v", cs.GetId(), status, err)
		}
		return cs.GetId(), ps.GetId()
	}

	csOpen, psOpen := createCSWithStatus("open cs", "open")
	csDraft, psDraft := createCSWithStatus("draft cs", "draft")
	csPending, psPending := createCSWithStatus("pending cs", "pending_publish")
	csSubmitted, psSubmitted := createCSWithStatus("submitted cs", "submitted")
	csAbandoned, psAbandoned := createCSWithStatus("abandoned cs", "abandoned")
	csDiscarded, psDiscarded := createCSWithStatus("discarded cs", "terminal_discarded")

	putObj := func(key, content string) {
		t.Helper()
		if err := fsStore.Put(ctx, key, strings.NewReader(content)); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	openLogKey := storage.CheckRunLogObjectKey("run_open_old", 1)
	draftLogKey := storage.CheckRunLogObjectKey("run_draft_old", 1)
	subOldLogKey := storage.CheckRunLogObjectKey("run_sub_old", 1)
	subRecentLogKey := storage.CheckRunLogObjectKey("run_sub_recent", 1)
	abandonedMissingLogKey := storage.CheckRunLogObjectKey("run_aband_old_missing_r2", 1)
	orphanLogKey := storage.CheckRunLogObjectKey("run_orphan_old", 1)

	putObj(openLogKey, "open check logs")
	putObj(draftLogKey, "draft check logs")
	putObj(subOldLogKey, "submitted old check logs")
	putObj(subRecentLogKey, "submitted recent check logs")
	putObj(orphanLogKey, "orphan old check logs")
	// Deliberately do NOT write abandonedMissingLogKey to fsStore to test NotFound resilience.

	insertCheckRun := func(id, csID, psID, checkName string, attempt int, status string, finishedAt *time.Time, updatedAt time.Time, logKey string) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `
			insert into check_runs (id, changeset_id, patchset_id, check_name, attempt, status, finished_at, created_at, updated_at, log_object_key)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9)
		`, id, csID, psID, checkName, attempt, status, finishedAt, updatedAt, logKey); err != nil {
			t.Fatalf("insert check_run %s: %v", id, err)
		}
	}

	// Open/draft/pending_publish >90d MUST NOT be pruned.
	insertCheckRun("run_open_old", csOpen, psOpen, "test", 1, "passed", &old100d, old100d, openLogKey)
	insertCheckRun("run_draft_old", csDraft, psDraft, "test", 1, "failed", &old100d, old100d, draftLogKey)
	insertCheckRun("run_pending_old", csPending, psPending, "test", 1, "passed", &old100d, old100d, "")

	// Submitted: old terminal (prune), recent terminal (keep), old non-terminal running (keep).
	insertCheckRun("run_sub_old", csSubmitted, psSubmitted, "unit", 1, "passed", &old100d, old100d, subOldLogKey)
	insertCheckRun("run_sub_recent", csSubmitted, psSubmitted, "lint", 1, "passed", &recent10d, recent10d, subRecentLogKey)
	insertCheckRun("run_sub_running_old", csSubmitted, psSubmitted, "stuck", 1, "running", nil, old100d, "")

	// Submitted superseded chain >90d (attempt 1 queued superseded by attempt 2 passed, plus an unarchived check_run_logs row).
	insertCheckRun("run_sub_superseded_q", csSubmitted, psSubmitted, "retry_check", 1, "queued", nil, old101d, "")
	insertCheckRun("run_sub_superseding", csSubmitted, psSubmitted, "retry_check", 2, "passed", &old100d, old100d, "")
	if _, err := store.db.ExecContext(ctx, `update check_runs set superseded_by_run_id = 'run_sub_superseding' where id = 'run_sub_superseded_q'`); err != nil {
		t.Fatalf("link superseded_by_run_id: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into check_run_logs (id, run_id, seq, stream, chunk, created_at)
		values ('log_sub_superseding_1', 'run_sub_superseding', 1, 'stdout', 'still in sql', $1)
	`, old100d); err != nil {
		t.Fatalf("seed check_run_logs: %v", err)
	}

	// Abandoned: terminal with finished_at = NULL, updated_at > 90d, and missing R2 object (prune via coalesce fallback).
	insertCheckRun("run_aband_old_null_fin", csAbandoned, psAbandoned, "test", 1, "failed", nil, old100d, abandonedMissingLogKey)
	// Terminal discarded: old terminal (prune).
	insertCheckRun("run_discarded_old", csDiscarded, psDiscarded, "test", 1, "canceled", &old100d, old100d, "")
	// Orphaned check_run whose changeset does not exist: old terminal (prune + delete R2).
	insertCheckRun("run_orphan_old", "cs_missing_orphan", "ps_missing_orphan", "test", 1, "errored", &old100d, old100d, orphanLogKey)

	insertCheckResult := func(csID, psID, checkName, status string, updatedAt time.Time) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `
			insert into check_results (changeset_id, patchset_id, check_name, status, reported_by, created_at, updated_at)
			values ($1, $2, $3, $4, 'ci_bot', $5, $5)
		`, csID, psID, checkName, status, updatedAt); err != nil {
			t.Fatalf("insert check_result %s/%s: %v", csID, checkName, err)
		}
	}
	insertCheckResult(csOpen, psOpen, "test", "pass", old100d)
	insertCheckResult(csDraft, psDraft, "test", "fail", old100d)
	insertCheckResult(csPending, psPending, "test", "pass", old100d)
	insertCheckResult(csSubmitted, psSubmitted, "old_unit", "pass", old100d)
	insertCheckResult(csSubmitted, psSubmitted, "recent_lint", "pass", recent10d)
	insertCheckResult(csAbandoned, psAbandoned, "old_abandoned", "fail", old100d)
	insertCheckResult(csDiscarded, psDiscarded, "old_discarded", "pass", old100d)

	// --- 4. Blame snapshots: old offloaded (exists in R2), old offloaded (already expired in R2), old inline, recent offloaded ---
	oldBlameKey := storage.BlameSnapshotObjectKey("sha256:blame_old_offloaded", "/acme/payment/old.go")
	oldBlameMissingKey := storage.BlameSnapshotObjectKey("sha256:blame_old_missing_r2", "/acme/payment/expired.go")
	recentBlameKey := storage.BlameSnapshotObjectKey("sha256:blame_recent", "/acme/payment/recent.go")
	putObj(oldBlameKey, "gzip-blame-old")
	putObj(recentBlameKey, "gzip-blame-recent")
	// Deliberately omit oldBlameMissingKey from fsStore to simulate R2 lifecycle expiration.

	if _, err := store.db.ExecContext(ctx, `
		insert into blame_snapshots (commit_id, path, object_key, data, created_at)
		values
			('sha256:blame_old_offloaded', '/acme/payment/old.go', $1, $2, $3),
			('sha256:blame_old_missing_r2', '/acme/payment/expired.go', $4, $2, $3),
			('sha256:blame_old_inline', '/acme/payment/inline.go', '', $5, $3),
			('sha256:blame_recent', '/acme/payment/recent.go', $6, $2, $7)
	`, oldBlameKey, []byte{}, old100d, oldBlameMissingKey, []byte("legacy-inline-bytes"), recentBlameKey, recent10d); err != nil {
		t.Fatalf("seed blame_snapshots: %v", err)
	}

	// Enable object store and drain CompactSQLStorage until no work remains.
	store.SetLogObjectStore(fsStore)
	var total storage.SQLCompactionStats
	for pass := 0; pass < 5; pass++ {
		stats, err := store.CompactSQLStorage(ctx, 100, time.Time{}, time.Time{})
		if err != nil {
			t.Fatalf("CompactSQLStorage pass %d: %v", pass, err)
		}
		total.Add(stats)
		if stats.TotalItemsProcessed() == 0 {
			break
		}
	}

	if total.SessionsDeleted != 2 {
		t.Fatalf("SessionsDeleted = %d, want 2 (total=%+v)", total.SessionsDeleted, total)
	}
	if total.NotificationsDeleted != 3 {
		t.Fatalf("NotificationsDeleted = %d, want 3 (total=%+v)", total.NotificationsDeleted, total)
	}
	// Pruned check_runs: run_sub_old, run_sub_superseding, run_sub_superseded_q (canceled+pruned on pass 2),
	// run_aband_old_null_fin, run_discarded_old, run_orphan_old = 6.
	if total.CheckRunsDeleted != 6 {
		t.Fatalf("CheckRunsDeleted = %d, want 6 (total=%+v)", total.CheckRunsDeleted, total)
	}
	if total.CheckResultsDeleted != 3 {
		t.Fatalf("CheckResultsDeleted = %d, want 3 (total=%+v)", total.CheckResultsDeleted, total)
	}
	if total.BlameSnapshotsDeleted != 3 {
		t.Fatalf("BlameSnapshotsDeleted = %d, want 3 (total=%+v)", total.BlameSnapshotsDeleted, total)
	}
	if total.BlameSnapshotsOffloaded != 0 {
		t.Fatalf("BlameSnapshotsOffloaded = %d, want 0 (old inline blame should be pruned before offload)", total.BlameSnapshotsOffloaded)
	}
	if wantTotal := int64(2 + 3 + 6 + 3 + 3); total.TotalItemsProcessed() != wantTotal {
		t.Fatalf("TotalItemsProcessed() = %d, want %d (total=%+v)", total.TotalItemsProcessed(), wantTotal, total)
	}

	// Verify exact remaining IDs in each table.
	assertRemainingIDs := func(table, col string, want []string) {
		t.Helper()
		got, err := querySlice(ctx, store.db, scanString, `select `+col+` from `+table+` order by `+col+` asc`)
		if err != nil {
			t.Fatalf("query remaining %s: %v", table, err)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("remaining %s = %v, want %v", table, got, want)
		}
	}
	assertRemainingIDs("sessions", "id", []string{"sess_active_future", "sess_revoked_future"})
	assertRemainingIDs("notifications", "id", []string{"ntf_read_10d", "ntf_unread_10d", "ntf_unread_45d"})
	assertRemainingIDs("check_runs", "id", []string{"run_draft_old", "run_open_old", "run_pending_old", "run_sub_recent", "run_sub_running_old"})
	assertRemainingIDs("check_run_logs", "id", nil)
	assertRemainingIDs("check_results", "check_name", []string{"recent_lint", "test", "test", "test"})
	assertRemainingIDs("blame_snapshots", "commit_id", []string{"sha256:blame_recent"})

	// Verify open/draft/pending check_results are all still intact.
	var openDraftPendingResults int
	if err := store.db.QueryRowContext(ctx, `
		select count(*) from check_results where changeset_id in ($1, $2, $3)
	`, csOpen, csDraft, csPending).Scan(&openDraftPendingResults); err != nil || openDraftPendingResults != 3 {
		t.Fatalf("open/draft/pending check_results count = %d (err=%v), want 3", openDraftPendingResults, err)
	}

	// Verify R2 object deletions vs preservations.
	assertObjExists := func(key string, wantExists bool) {
		t.Helper()
		rc, err := fsStore.Get(ctx, key, 0, 0)
		if err == nil {
			_ = rc.Close()
		}
		exists := err == nil
		if exists != wantExists {
			t.Fatalf("object %q exists = %v (err=%v), want %v", key, exists, err, wantExists)
		}
	}
	assertObjExists(openLogKey, true)
	assertObjExists(draftLogKey, true)
	assertObjExists(subRecentLogKey, true)
	assertObjExists(subOldLogKey, false)
	assertObjExists(orphanLogKey, false)
	assertObjExists(oldBlameKey, false)
	assertObjExists(recentBlameKey, true)

	// Next pass must be a no-op.
	noopStats, err := store.CompactSQLStorage(ctx, 100, time.Time{}, time.Time{})
	if err != nil || noopStats.TotalItemsProcessed() != 0 {
		t.Fatalf("expected post-drain CompactSQLStorage to be a no-op, got %+v err=%v", noopStats, err)
	}
}

type trackingSingleDeleteStore struct {
	mu           sync.Mutex
	objects      map[string][]byte
	deleteCalls  []string
	failDelete   error
	strictDelete bool
}

func (s *trackingSingleDeleteStore) Put(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.objects == nil {
		s.objects = map[string][]byte{}
	}
	s.objects[key] = b
	return nil
}

func (s *trackingSingleDeleteStore) Get(_ context.Context, key string, _, _ int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *trackingSingleDeleteStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls = append(s.deleteCalls, key)
	if s.failDelete != nil {
		return s.failDelete
	}
	if _, ok := s.objects[key]; !ok && s.strictDelete {
		return storage.ErrNotFound
	}
	delete(s.objects, key)
	return nil
}

type trackingBatchDeleteStore struct {
	trackingSingleDeleteStore
	batchCalls [][]string
}

var _ storage.ObjectBatchDeleter = (*trackingBatchDeleteStore)(nil)

func (s *trackingBatchDeleteStore) DeleteBatch(_ context.Context, keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := append([]string(nil), keys...)
	s.batchCalls = append(s.batchCalls, cp)
	if s.failDelete != nil {
		return s.failDelete
	}
	for _, k := range keys {
		delete(s.objects, k)
	}
	return nil
}

func TestCompactSQLStorage_ObjectBatchDeleterAndBoundedBatches(t *testing.T) {
	ctx, store := newPostgresTestStore(t)

	head, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	cs, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		TargetRef:      DefaultTargetRef,
		BaseCommitId:   head.GetCommitId(),
		Title:          "submitted batch test",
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
	if _, err := store.db.ExecContext(ctx, `update changesets set status = 'submitted' where id = $1`, cs.GetId()); err != nil {
		t.Fatalf("mark submitted: %v", err)
	}

	old100d := time.Now().UTC().Add(-100 * 24 * time.Hour)
	batchStore := &trackingBatchDeleteStore{
		trackingSingleDeleteStore: trackingSingleDeleteStore{
			objects: map[string][]byte{},
		},
	}

	// Seed 5 old check runs and 5 old blame snapshots; test batchSize=2 bounds each pass.
	for i := 0; i < 5; i++ {
		runID := fmt.Sprintf("run_batch_%d", i)
		logKey := storage.CheckRunLogObjectKey(runID, 1)
		if i < 4 {
			batchStore.objects[logKey] = []byte("logs")
		}
		if _, err := store.db.ExecContext(ctx, `
			insert into check_runs (id, changeset_id, patchset_id, check_name, attempt, status, finished_at, created_at, updated_at, log_object_key)
			values ($1, $2, $3, $4, 1, 'passed', $5, $5, $5, $6)
		`, runID, cs.GetId(), ps.GetId(), fmt.Sprintf("chk_%d", i), old100d.Add(time.Duration(i)*time.Minute), logKey); err != nil {
			t.Fatalf("seed check_run %d: %v", i, err)
		}

		commitID := fmt.Sprintf("sha256:blame_batch_%d", i)
		blamePath := fmt.Sprintf("/acme/payment/f%d.go", i)
		blameKey := storage.BlameSnapshotObjectKey(commitID, blamePath)
		if i < 4 {
			batchStore.objects[blameKey] = []byte("blame")
		}
		if _, err := store.db.ExecContext(ctx, `
			insert into blame_snapshots (commit_id, path, object_key, data, created_at)
			values ($1, $2, $3, $4, $5)
		`, commitID, blamePath, blameKey, []byte{}, old100d.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("seed blame_snapshot %d: %v", i, err)
		}
	}

	// 1. Non-NotFound object store error must fail closed without deleting SQL rows.
	batchStore.failDelete = errors.New("r2 503 unavailable")
	store.SetLogObjectStore(batchStore)
	if _, err := store.CompactSQLStorage(ctx, 2, time.Time{}, time.Time{}); err == nil {
		t.Fatal("expected CompactSQLStorage to fail on non-NotFound R2 delete error")
	}
	var remainingRuns int
	if err := store.db.QueryRowContext(ctx, `select count(*) from check_runs`).Scan(&remainingRuns); err != nil || remainingRuns != 5 {
		t.Fatalf("remaining check_runs after R2 error = %d (err=%v), want 5", remainingRuns, err)
	}

	// 2. Recover R2 and verify bounded batchSize=2 uses DeleteBatch (zero single Deletes).
	batchStore.failDelete = nil
	batchStore.batchCalls = nil
	stats1, err := store.CompactSQLStorage(ctx, 2, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("CompactSQLStorage pass 1: %v", err)
	}
	if stats1.CheckRunsDeleted != 2 || stats1.BlameSnapshotsDeleted != 2 {
		t.Fatalf("pass 1 stats = %+v, want CheckRunsDeleted=2 BlameSnapshotsDeleted=2", stats1)
	}
	if len(batchStore.deleteCalls) != 0 || len(batchStore.batchCalls) != 2 {
		t.Fatalf("expected DeleteBatch path only (single=%d batch=%d)", len(batchStore.deleteCalls), len(batchStore.batchCalls))
	}

	// 3. Switch to a strict single-delete store returning ErrNotFound for missing keys
	//    and drain the remaining 3 rows per table (including the 5th row whose R2 key is absent).
	singleStore := &trackingSingleDeleteStore{
		objects:      batchStore.objects,
		strictDelete: true,
	}
	store.SetLogObjectStore(singleStore)
	var drained storage.SQLCompactionStats
	for i := 0; i < 4; i++ {
		st, err := store.CompactSQLStorage(ctx, 2, time.Time{}, time.Time{})
		if err != nil {
			t.Fatalf("drain pass %d: %v", i, err)
		}
		drained.Add(st)
		if st.TotalItemsProcessed() == 0 {
			break
		}
	}
	if drained.CheckRunsDeleted != 3 || drained.BlameSnapshotsDeleted != 3 {
		t.Fatalf("drained stats = %+v, want CheckRunsDeleted=3 BlameSnapshotsDeleted=3", drained)
	}
	if len(singleStore.objects) != 0 {
		t.Fatalf("expected all R2 objects deleted, remaining: %v", singleStore.objects)
	}
	if len(singleStore.deleteCalls) != 6 {
		t.Fatalf("expected 6 fallback single Delete calls, got %d", len(singleStore.deleteCalls))
	}
}

func TestDeleteArchivedObjectsChunkingAndSQLCompactionStats(t *testing.T) {
	ctx := context.Background()

	// 1. Verify DeleteArchivedObjects deduplicates, skips empty/sentinel keys,
	//    and chunks ObjectBatchDeleter calls to <= 1000 keys.
	batchStore := &trackingBatchDeleteStore{
		trackingSingleDeleteStore: trackingSingleDeleteStore{objects: map[string][]byte{}},
	}
	keys := make([]string, 0, 1010)
	keys = append(keys, "", "   ", storage.EmptyObjectKeySentinel)
	for i := 0; i < 1005; i++ {
		keys = append(keys, fmt.Sprintf("blame/v1/c/%04d.gz", i))
	}
	keys = append(keys, "blame/v1/c/0000.gz", "blame/v1/c/0001.gz") // duplicates
	if err := storage.DeleteArchivedObjects(ctx, batchStore, keys); err != nil {
		t.Fatalf("DeleteArchivedObjects(batch): %v", err)
	}
	if len(batchStore.deleteCalls) != 0 {
		t.Fatalf("expected 0 single Delete calls, got %d", len(batchStore.deleteCalls))
	}
	if len(batchStore.batchCalls) != 2 || len(batchStore.batchCalls[0]) != storage.DefaultObjectGCBatchDeleteLimit || len(batchStore.batchCalls[1]) != 5 {
		t.Fatalf("unexpected DeleteBatch chunking: calls=%d sizes=[%d, %d]",
			len(batchStore.batchCalls), len(batchStore.batchCalls[0]), len(batchStore.batchCalls[1]))
	}

	// 2. Verify NotFound / NoSuchKey errors are ignored while real errors propagate.
	batchStore.failDelete = fmt.Errorf("s3 NoSuchKey")
	if err := storage.DeleteArchivedObjects(ctx, batchStore, []string{"blame/v1/missing.gz"}); err != nil {
		t.Fatalf("expected NoSuchKey to be ignored, got %v", err)
	}
	batchStore.failDelete = errors.New("NotFound")
	if err := storage.DeleteArchivedObjects(ctx, batchStore, []string{"blame/v1/missing2.gz"}); err != nil {
		t.Fatalf("expected NotFound to be ignored, got %v", err)
	}
	batchStore.failDelete = errors.New("AccessDenied")
	if err := storage.DeleteArchivedObjects(ctx, batchStore, []string{"blame/v1/denied.gz"}); err == nil {
		t.Fatal("expected AccessDenied error to propagate")
	}

	// 3. Verify SQLCompactionStats.Add and TotalItemsProcessed cover all fields.
	var acc storage.SQLCompactionStats
	acc.Add(storage.SQLCompactionStats{
		OutboxRowsDeleted:         1,
		PendingPublishRowsDeleted: 2,
		SessionsDeleted:           3,
		NotificationsDeleted:      4,
		CheckRunsDeleted:          5,
		CheckResultsDeleted:       6,
		BlameSnapshotsDeleted:     7,
		BlameSnapshotsOffloaded:   8,
		PatchsetsOffloaded:        9,
		AutomationSpecsOffloaded:  10,
		AutomationDataOffloaded:   11,
		RawBytesOffloaded:         100,
		CompressedBytesWritten:    40,
	})
	if got, want := acc.TotalItemsProcessed(), int64(1+2+3+4+5+6+7+8+9+10+11); got != want {
		t.Fatalf("TotalItemsProcessed() = %d, want %d (stats=%+v)", got, want, acc)
	}
}

func TestMigration0107LandQueueEntriesValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	const filename = "0107_land_queue_entries.sql"
	wantSymbols := []string{
		"land_queue_entries",
		"expected_patchset_id",
		"edited_paths_json",
		"submitted_by",
		"validation_attempts",
		"infra_attempts",
		"finished_at",
		"idx_land_queue_entries_lane_state",
		"idx_land_queue_entries_changeset",
		"idx_land_queue_entries_finished_at",
	}

	pg := findMigration(loadMigrationsFor(defaultDialect), filename)
	if len(pg.statements) == 0 {
		t.Fatalf("postgres %s has no statements", filename)
	}
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range wantSymbols {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres %s missing %q:\n%s", filename, want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), filename)
	if len(my.statements) == 0 {
		t.Fatalf("mysql %s has no statements", filename)
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql %s statement %d is comment-only: %q", filename, i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.HasPrefix(upperSQL, "CREATE INDEX") {
			if strings.Contains(upperSQL, "IF NOT EXISTS") {
				t.Fatalf("mysql %s CREATE INDEX uses unsupported IF NOT EXISTS: %s", filename, stmt)
			}
			if strings.Contains(upperSQL, " WHERE ") {
				t.Fatalf("mysql %s CREATE INDEX uses unsupported partial WHERE clause: %s", filename, stmt)
			}
		}
		if strings.Contains(upperSQL, " GIN ") || strings.Contains(upperSQL, "USING GIN") {
			t.Fatalf("mysql %s uses unsupported GIN index: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, "JSONB") {
			t.Fatalf("mysql %s uses unsupported JSONB type: %s", filename, stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range wantSymbols {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql %s missing %q:\n%s", filename, want, myJoined)
		}
	}
}

func TestMigration0108DropPathIntentsValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	const filename = "0108_drop_path_intents.sql"
	for _, tc := range []struct {
		name       string
		migrations []sqlMigration
	}{
		{name: "postgres", migrations: loadMigrationsFor(defaultDialect)},
		{name: "mysql", migrations: loadMigrationsFor(mysqlDialect)},
	} {
		m := findMigration(tc.migrations, filename)
		if len(m.statements) == 0 {
			t.Fatalf("%s %s has no statements", tc.name, filename)
		}
		joined := strings.Join(m.statements, ";\n")
		if !strings.Contains(strings.ToUpper(joined), "DROP TABLE IF EXISTS PATH_INTENTS") {
			t.Fatalf("%s %s missing DROP TABLE IF EXISTS path_intents:\n%s", tc.name, filename, joined)
		}
	}
}

func TestCompactSQLStorage_LandQueueRetention(t *testing.T) {
	ctx, store := newPostgresTestStore(t)

	now := time.Now().UTC().Truncate(time.Microsecond)
	old40d := now.Add(-40 * 24 * time.Hour)
	recent10d := now.Add(-10 * 24 * time.Hour)

	seed := []storage.LandQueueEntry{
		{
			ID:          "lq_old_landed",
			Account:     "acme",
			SliceName:   "payment",
			TargetRef:   DefaultTargetRef,
			ChangesetID: "cs_old_landed",
			State:       storage.LandQueueStateLanded,
			CommitID:    "c_old",
			CreatedAt:   old40d,
			UpdatedAt:   old40d,
			FinishedAt:  &old40d,
		},
		{
			ID:          "lq_recent_evicted",
			Account:     "acme",
			SliceName:   "payment",
			TargetRef:   DefaultTargetRef,
			ChangesetID: "cs_recent_evicted",
			State:       storage.LandQueueStateEvicted,
			CreatedAt:   recent10d,
			UpdatedAt:   recent10d,
			FinishedAt:  &recent10d,
		},
		{
			ID:          "lq_old_active",
			Account:     "acme",
			SliceName:   "payment",
			TargetRef:   DefaultTargetRef,
			ChangesetID: "cs_old_active",
			State:       storage.LandQueueStateQueued,
			CreatedAt:   old40d,
			UpdatedAt:   old40d,
		},
	}
	for _, entry := range seed {
		if err := store.LandQueue().UpsertLandQueueEntry(ctx, entry); err != nil {
			t.Fatalf("UpsertLandQueueEntry(%s): %v", entry.ID, err)
		}
	}

	if _, err := store.CompactSQLStorage(ctx, 100, time.Time{}, time.Time{}); err != nil {
		t.Fatalf("CompactSQLStorage: %v", err)
	}

	remaining, err := store.LandQueue().ListLandQueueEntries(ctx, "acme", "payment", DefaultTargetRef, true, 0)
	if err != nil {
		t.Fatalf("ListLandQueueEntries: %v", err)
	}
	var ids []string
	for _, e := range remaining {
		ids = append(ids, e.ID)
	}
	if strings.Join(ids, ",") != "lq_old_active,lq_recent_evicted" {
		t.Fatalf("remaining land_queue_entries = %v, want [lq_old_active lq_recent_evicted]", ids)
	}
}
