package postgres

import (
	"errors"
	"testing"

	"gitslice.io/gitslice/internal/storage"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestRepositoryStoreEnsureDirectories(t *testing.T) {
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
