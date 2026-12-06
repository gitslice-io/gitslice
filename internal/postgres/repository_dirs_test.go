package postgres

import (
	"errors"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestRepositoryStoreEnsureDirectories(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)
	requireMaterializedHead(t, ctx, store, base.CommitId)

	created, err := store.Repository().EnsureDirectories(ctx, "user_alice", []string{"/acme/payment/apps/glassbox"}, "Create directory for slice acme:glassbox")
	if err != nil {
		t.Fatalf("EnsureDirectories failed: %v", err)
	}
	if len(created) != 3 || created[0] != "/acme/payment" || created[1] != "/acme/payment/apps" || created[2] != "/acme/payment/apps/glassbox" {
		t.Fatalf("created = %v, want [/acme/payment /acme/payment/apps /acme/payment/apps/glassbox]", created)
	}

	head := getTestRef(t, ctx, store)
	if head.CommitId == base.CommitId {
		t.Fatalf("expected ref to advance after EnsureDirectories")
	}
	entry, err := store.Repository().GetEntry(ctx, head.CommitId, "/acme/payment/apps/glassbox")
	if err != nil || entry.Kind != "directory" {
		t.Fatalf("GetEntry(/acme/payment/apps/glassbox) = %#v, %v, want directory", entry, err)
	}

	// Re-running on existing directories is a no-op with no new commit.
	again, err := store.Repository().EnsureDirectories(ctx, "user_alice", []string{"/acme/payment/apps/glassbox"}, "noop")
	if err != nil {
		t.Fatalf("second EnsureDirectories failed: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("expected no created dirs on repeat call, got %v", again)
	}
	if after := getTestRef(t, ctx, store); after.CommitId != head.CommitId {
		t.Fatalf("ref advanced on no-op EnsureDirectories: %s -> %s", head.CommitId, after.CommitId)
	}

	// Trying to create a directory through an existing file fails with ErrInvalid.
	blobID, contentHash := upsertTestBlob(t, ctx, store, "hello\n")
	publishRepositoryTestEdits(t, ctx, store, head.CommitId, []*corev1.FileEdit{{
		Op:          "upsert",
		Path:        "/acme/payment/apps/glassbox/readme.md",
		BlobId:      blobID,
		ContentHash: contentHash,
		Mode:        0o100644,
	}})
	if _, err := store.Repository().EnsureDirectories(ctx, "user_alice", []string{"/acme/payment/apps/glassbox/readme.md/child"}, "conflict"); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("EnsureDirectories under file err = %v, want ErrInvalid", err)
	}
}

func TestRepositoryStoreCommitEditsOnRefAndListAllSlices(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)
	requireMaterializedHead(t, ctx, store, base.CommitId)

	// Verify ListAllSlices works against PostgreSQL schema (deleted_at / archived_at).
	slices, err := store.Slices().ListAllSlices(ctx, true)
	if err != nil {
		t.Fatalf("ListAllSlices failed: %v", err)
	}
	if len(slices) == 0 {
		t.Fatalf("expected seeded slices from ListAllSlices, got 0")
	}

	// Upsert a slice manifest via CommitEditsOnRef and verify tree, path_heads, and outbox.
	content := "version: 1\ndescription: Payment service\npaths:\n  - /acme/payment\n"
	blobID, contentHash := upsertTestBlob(t, ctx, store, content)
	manifestPath := "/acme/.gitslice/slices/payment.yaml"
	commitID, err := store.Repository().CommitEditsOnRef(ctx, storage.DefaultTargetRef, "system", []storage.DirectFileEdit{{
		Op:          "upsert",
		Path:        manifestPath,
		BlobID:      blobID,
		ContentHash: contentHash,
		Size:        int64(len(content)),
		Mode:        0o100644,
	}}, "Migrate acme slice settings to .gitslice/ config files")
	if err != nil {
		t.Fatalf("CommitEditsOnRef upsert failed: %v", err)
	}
	if commitID == "" || commitID == base.CommitId {
		t.Fatalf("expected new commit id, got %q (base %q)", commitID, base.CommitId)
	}

	entry, err := store.Repository().GetEntry(ctx, commitID, manifestPath)
	if err != nil || entry.Kind != "file" || entry.ContentHash != contentHash {
		t.Fatalf("GetEntry(%s) = %#v, %v", manifestPath, entry, err)
	}
	var headFingerprint string
	if err := store.SQLDB().QueryRowContext(ctx, `select entry_fingerprint from path_heads where target_ref = $1 and path = $2`, storage.DefaultTargetRef, manifestPath).Scan(&headFingerprint); err != nil || headFingerprint == MissingEntryFingerprint() {
		t.Fatalf("path_heads(%s) = %q, %v", manifestPath, headFingerprint, err)
	}

	// Process the outbox row emitted by CommitEditsOnRef so derived indexes stay healthy.
	res, err := store.Changesets().ProcessOutbox(ctx, 10)
	if err != nil {
		t.Fatalf("ProcessOutbox failed: %v", err)
	}
	if res.Processed == 0 {
		t.Fatalf("expected outbox row from CommitEditsOnRef to be processed, got %+v", res)
	}

	// Delete the manifest via CommitEditsOnRef and confirm removal.
	deleteCommitID, err := store.Repository().CommitEditsOnRef(ctx, storage.DefaultTargetRef, "system", []storage.DirectFileEdit{{
		Op:   "delete",
		Path: manifestPath,
	}}, "Remove slice manifest")
	if err != nil {
		t.Fatalf("CommitEditsOnRef delete failed: %v", err)
	}
	if _, err := store.Repository().GetEntry(ctx, deleteCommitID, manifestPath); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
