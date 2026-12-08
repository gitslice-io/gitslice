package postgres

import (
	"errors"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestCodeIntelStorePostgres(t *testing.T) {
	ctx, store := newPostgresTestStore(t)
	ciStore := store.CodeIntel()

	rec1, err := ciStore.CreateCodeIntelIndex(ctx, storage.CreateCodeIntelIndexInput{
		SliceID:             "slice_pg_1",
		Slice:               &corev1.SliceRef{Account: "acme", Slice: "app"},
		CommitID:            "sha256:commit_a",
		IndexerName:         "scip-go",
		IndexerVersion:      "0.1.25",
		RootObjectKey:       "codeintel/slice_pg_1/ci_a",
		DocumentCount:       10,
		SymbolCount:         40,
		OccurrenceCount:     250,
		SizeBytes:           2048,
		UploadedBySubjectID: "user_alice",
	})
	if err != nil {
		t.Fatalf("CreateCodeIntelIndex(1): %v", err)
	}
	rec2, err := ciStore.CreateCodeIntelIndex(ctx, storage.CreateCodeIntelIndexInput{
		SliceID:             "slice_pg_1",
		Slice:               &corev1.SliceRef{Account: "acme", Slice: "app"},
		CommitID:            "sha256:commit_b",
		IndexerName:         "scip-typescript",
		IndexerVersion:      "0.3.1",
		RootObjectKey:       "codeintel/slice_pg_1/ci_b",
		DocumentCount:       5,
		SymbolCount:         20,
		OccurrenceCount:     100,
		SizeBytes:           1024,
		UploadedBySubjectID: "user_alice",
	})
	if err != nil {
		t.Fatalf("CreateCodeIntelIndex(2): %v", err)
	}

	got, err := ciStore.GetCodeIntelIndex(ctx, rec1.Index.GetId())
	if err != nil || got.RootObjectKey != "codeintel/slice_pg_1/ci_a" || got.Index.GetDocumentCount() != 10 {
		t.Fatalf("GetCodeIntelIndex: err=%v rec=%+v", err, got)
	}

	filtered, err := ciStore.ListCodeIntelIndexes(ctx, "slice_pg_1", "sha256:commit_a", 10)
	if err != nil || len(filtered) != 1 || filtered[0].Index.GetId() != rec1.Index.GetId() {
		t.Fatalf("ListCodeIntelIndexes(commit_a): err=%v got=%+v", err, filtered)
	}

	all, err := ciStore.ListCodeIntelIndexes(ctx, "slice_pg_1", "", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListCodeIntelIndexes(all): err=%v len=%d", err, len(all))
	}

	if err := ciStore.DeleteCodeIntelIndex(ctx, rec2.Index.GetId()); err != nil {
		t.Fatalf("DeleteCodeIntelIndex: %v", err)
	}
	if _, err := ciStore.GetCodeIntelIndex(ctx, rec2.Index.GetId()); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}
