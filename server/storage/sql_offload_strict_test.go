package storage

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"gitslice.io/gitslice/core/objectstore/filesystem"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

func TestReadArchivedPatchsetPayloadStrict(t *testing.T) {
	ctx := context.Background()
	store, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}

	// 1. Inline ("") and EmptyObjectKeySentinel ("empty") are valid non-error no-ops.
	if payload, err := ReadArchivedPatchsetPayloadStrict(ctx, store, ""); err != nil || payload != nil {
		t.Fatalf("empty key = (%+v, %v), want (nil, nil)", payload, err)
	}
	if payload, err := ReadArchivedPatchsetPayloadStrict(ctx, store, EmptyObjectKeySentinel); err != nil || payload != nil {
		t.Fatalf("sentinel key = (%+v, %v), want (nil, nil)", payload, err)
	}

	// 2. Nil reader with a real object key fails strictly.
	if _, err := ReadArchivedPatchsetPayloadStrict(ctx, nil, "patchsets/v1/ps_1.json.gz"); !errors.Is(err, ErrArchivedPayloadMissing) {
		t.Fatalf("nil reader err = %v, want ErrArchivedPayloadMissing", err)
	}

	// 3. Missing object fails strictly (never silently returns nil, nil).
	if _, err := ReadArchivedPatchsetPayloadStrict(ctx, store, "patchsets/v1/missing.json.gz"); !errors.Is(err, ErrArchivedPayloadMissing) {
		t.Fatalf("missing object err = %v, want ErrArchivedPayloadMissing", err)
	}

	// 4. Zero-byte object fails strictly.
	if err := store.Put(ctx, "patchsets/v1/zero.json.gz", bytes.NewReader(nil)); err != nil {
		t.Fatalf("Put zero: %v", err)
	}
	if _, err := ReadArchivedPatchsetPayloadStrict(ctx, store, "patchsets/v1/zero.json.gz"); !errors.Is(err, ErrArchivedPayloadMissing) {
		t.Fatalf("zero object err = %v, want ErrArchivedPayloadMissing", err)
	}

	// 5. Corrupt gzip fails strictly.
	if err := store.Put(ctx, "patchsets/v1/corrupt.json.gz", bytes.NewReader([]byte("not-gzip-data"))); err != nil {
		t.Fatalf("Put corrupt: %v", err)
	}
	if _, err := ReadArchivedPatchsetPayloadStrict(ctx, store, "patchsets/v1/corrupt.json.gz"); err == nil {
		t.Fatalf("expected error for corrupt gzip object")
	}

	// 6. Valid archived payload round-trips cleanly.
	var edits []*corev1.FileEdit
	for i := 0; i < 40; i++ {
		edits = append(edits, &corev1.FileEdit{
			Op:          "upsert",
			Path:        "/acme/file_" + string(rune('a'+i%26)) + ".txt",
			BlobId:      "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			ContentHash: "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
			Mode:        0o100644,
		})
	}
	key, _, _, err := WriteArchivedPatchsetPayload(ctx, store, "ps_valid", ArchivedPatchsetPayload{
		ChangedPaths: []string{"/acme/file_a.txt"},
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatalf("WriteArchivedPatchsetPayload: %v", err)
	}
	if key == "" || key == EmptyObjectKeySentinel {
		t.Fatalf("expected offloaded key, got %q", key)
	}
	got, err := ReadArchivedPatchsetPayloadStrict(ctx, store, key)
	if err != nil {
		t.Fatalf("ReadArchivedPatchsetPayloadStrict: %v", err)
	}
	if got == nil || len(got.FileEdits) != len(edits) {
		t.Fatalf("got %d edits, want %d", len(got.GetFileEditsSafe()), len(edits))
	}
}

func (p *ArchivedPatchsetPayload) GetFileEditsSafe() []*corev1.FileEdit {
	if p == nil {
		return nil
	}
	return p.FileEdits
}
