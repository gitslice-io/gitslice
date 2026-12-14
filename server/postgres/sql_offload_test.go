package postgres

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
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
	// 1a. Outbox: old processed (should prune), recent processed (keep), unprocessed (keep).
	now := time.Now().UTC()
	oldTime := now.Add(-10 * 24 * time.Hour)
	recentTime := now.Add(-12 * time.Hour)
	if _, err := store.db.ExecContext(ctx, `
		insert into outbox (kind, target_ref, payload, created_at, processed_at)
		values
			('commit_published', $1, '{"old":true}', $2, $2),
			('commit_published', $1, '{"recent":true}', $3, $3),
			('commit_published', $1, '{"pending":true}', $2, null)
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

	// 2. Enable object-store offload and run CompactSQLStorage.
	store.SetLogObjectStore(fsStore)
	stats, err := store.CompactSQLStorage(ctx, 100, now.Add(-7*24*time.Hour), now.Add(-30*24*time.Hour))
	if err != nil {
		t.Fatalf("CompactSQLStorage: %v", err)
	}
	if stats.OutboxRowsDeleted != 1 {
		t.Fatalf("OutboxRowsDeleted = %d, want 1 (stats=%+v)", stats.OutboxRowsDeleted, stats)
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
