package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestPostgresObjectGCUnitHelpers(t *testing.T) {
	t.Parallel()

	// Nil DB returns ErrInvalid cleanly.
	var nilDB *DB
	if _, err := nilDB.RunObjectGC(context.Background(), nil, storage.ObjectGCOptions{DryRun: true}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("nil DB RunObjectGC err = %v, want ErrInvalid", err)
	}

	// appendPatchsetToGCRoots extracts commit, tree, blob, content hash, and conflict references.
	var roots storage.ObjectGCRoots
	appendPatchsetToGCRoots(&roots, gcPatchsetRoot{
		ID:           "ps_1",
		BaseCommitID: "c_base",
		BaseTreeID:   "tree_base",
		ResultTreeID: "tree_result",
		FileEdits: []*corev1.FileEdit{
			{BlobId: "blob_edit", ContentHash: "sha256:edit"},
		},
		PathBases: []*corev1.PathBase{
			{BlobId: "blob_pb", ContentHash: "sha256:pb", TreeId: "tree_pb"},
		},
		Conflicts: []*corev1.PatchsetConflict{
			{BaseContentHash: "sha256:cb", LocalContentHash: "sha256:cl", RemoteContentHash: "sha256:cr"},
		},
	})
	if len(roots.CommitIDs) != 1 || roots.CommitIDs[0] != "c_base" {
		t.Fatalf("CommitIDs = %v, want [c_base]", roots.CommitIDs)
	}
	if len(roots.TreeIDs) != 3 {
		t.Fatalf("TreeIDs = %v, want 3 entries", roots.TreeIDs)
	}
	if len(roots.BlobIDs) != 2 {
		t.Fatalf("BlobIDs = %v, want 2 entries", roots.BlobIDs)
	}
	if len(roots.ContentHashes) != 5 {
		t.Fatalf("ContentHashes = %v, want 5 entries", roots.ContentHashes)
	}
}

func TestPostgresRunObjectGC_Integration(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)
	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)

	liveBlobID, liveContentHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCLive = true\n")
	createDraftPatchset(t, ctx, store, base.CommitId, "/acme/payment/object_gc_live.go", liveBlobID, liveContentHash)

	inflightBlobID, inflightHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCInflight = true\n")
	oldOrphanBlobID, oldOrphanHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCOldOrphan = true\n")
	extraBlobID, extraHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCExtraRoot = true\n")

	// Backdate oldOrphanBlobID and extraBlobID past the 24h grace window.
	if _, err := store.SQLDB().ExecContext(ctx, `
		update blobs set created_at = $1 where id in ($2, $3)
	`, oldTime, oldOrphanBlobID, extraBlobID); err != nil {
		t.Fatalf("backdate blobs: %v", err)
	}

	extraRoots := func(context.Context) ([]string, error) {
		return []string{extraBlobID}, nil
	}

	// Dry-run reports oldOrphanBlobID without deleting it, skips inflightBlobID.
	dryStats, err := store.RunObjectGC(ctx, objectStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      true,
		BatchSize:   10,
		ExtraRoots:  extraRoots,
	})
	if err != nil {
		t.Fatalf("dry-run RunObjectGC: %v", err)
	}
	if dryStats.ReclaimedObjects != 1 {
		t.Fatalf("dry-run ReclaimedObjects = %d, want 1 (stats=%+v)", dryStats.ReclaimedObjects, dryStats)
	}
	if dryStats.SkippedGraceWindow < 1 {
		t.Fatalf("dry-run SkippedGraceWindow = %d, want >= 1", dryStats.SkippedGraceWindow)
	}
	if _, err := objectStore.Get(ctx, objectstore.BlobKey(oldOrphanHash), 0, 0); err != nil {
		t.Fatalf("dry-run deleted old orphan object: %v", err)
	}

	// Apply deletes oldOrphanBlobID while preserving live, inflight, and extraRoot blobs.
	applyStats, err := store.RunObjectGC(ctx, objectStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      false,
		BatchSize:   10,
		ExtraRoots:  extraRoots,
	})
	if err != nil {
		t.Fatalf("apply RunObjectGC: %v", err)
	}
	if applyStats.ReclaimedObjects != 1 {
		t.Fatalf("apply ReclaimedObjects = %d, want 1 (stats=%+v)", applyStats.ReclaimedObjects, applyStats)
	}
	if _, err := store.Blobs().GetByID(ctx, oldOrphanBlobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected oldOrphanBlobID deleted from blobs table, err=%v", err)
	}
	if _, err := objectStore.Get(ctx, objectstore.BlobKey(oldOrphanHash), 0, 0); err == nil {
		t.Fatalf("expected oldOrphanBlobID deleted from object store")
	}
	for _, keepHash := range []string{liveContentHash, inflightHash, extraHash} {
		rc, err := objectStore.Get(ctx, objectstore.BlobKey(keepHash), 0, 0)
		if err != nil {
			t.Fatalf("expected %s to remain intact, err=%v", keepHash, err)
		}
		_ = rc.Close()
	}
	if _, err := store.Blobs().GetByID(ctx, inflightBlobID); err != nil {
		t.Fatalf("expected inflight blob metadata intact, err=%v", err)
	}
}
