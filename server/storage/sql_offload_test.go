package storage

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	corev1 "gitslice.io/gitslice/proto/core/v1"
)

type memTestObjectStore struct {
	data     map[string][]byte
	putCalls int
}

func (m *memTestObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[key] = b
	m.putCalls++
	return nil
}

type conditionalMemTestObjectStore struct {
	memTestObjectStore
	putIfAbsentCalls int
	putIfAbsentHits  int
}

func (m *conditionalMemTestObjectStore) PutIfAbsent(_ context.Context, key string, r io.Reader) error {
	m.putIfAbsentCalls++
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	if _, exists := m.data[key]; exists {
		m.putIfAbsentHits++
		return nil
	}
	m.data[key] = b
	return nil
}

func (m *memTestObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	b, ok := m.data[key]
	if !ok {
		return nil, ErrNotFound
	}
	if offset > 0 && int(offset) < len(b) {
		b = b[offset:]
	}
	if length > 0 && int(length) < len(b) {
		b = b[:length]
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memTestObjectStore) Delete(_ context.Context, key string) error {
	delete(m.data, key)
	return nil
}

func TestPatchsetPayloadOffloadCodecs(t *testing.T) {
	ctx := context.Background()
	store := &memTestObjectStore{}

	// Empty patchset returns sentinel without writing to object store.
	emptyKey, rawBytes, compBytes, err := WriteArchivedPatchsetPayload(ctx, store, "ps_empty", ArchivedPatchsetPayload{})
	if err != nil || emptyKey != EmptyObjectKeySentinel || rawBytes != 0 || compBytes != 0 || len(store.data) != 0 {
		t.Fatalf("empty patchset = (%q, %d, %d, %v), objs=%d", emptyKey, rawBytes, compBytes, err, len(store.data))
	}

	// Tiny patchset (< MinOffloadPayloadBytes) stays inline without writing to object store.
	tinyPS := ArchivedPatchsetPayload{
		ChangedPaths: []string{"/acme/payment/a.go"},
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/a.go", BlobId: "blob_1", ContentHash: "sha256:aaa", Mode: 0o100644},
		},
	}
	tinyKey, rawBytes, compBytes, err := WriteArchivedPatchsetPayload(ctx, store, "ps_tiny", tinyPS)
	if err != nil || tinyKey != "" || rawBytes != 0 || compBytes != 0 || len(store.data) != 0 {
		t.Fatalf("tiny patchset = (%q, %d, %d, %v), objs=%d", tinyKey, rawBytes, compBytes, err, len(store.data))
	}

	// Patchset >= MinOffloadPayloadBytes offloads to object storage and round-trips cleanly.
	var largeChangedPaths []string
	var largeEdits []*corev1.FileEdit
	for i := 0; i < 32; i++ {
		p := "/acme/payment/pkg/file_" + strings.Repeat("x", 40) + "_" + string(rune('a'+i%26)) + ".go"
		largeChangedPaths = append(largeChangedPaths, p)
		largeEdits = append(largeEdits, &corev1.FileEdit{
			Op: "upsert", Path: p, BlobId: "blob_1", ContentHash: "sha256:aaa", Mode: 0o100644,
		})
	}
	psPayload := ArchivedPatchsetPayload{
		ChangedPaths: largeChangedPaths,
		FileEdits:    largeEdits,
		PathBases: []*corev1.PathBase{
			{Path: largeChangedPaths[0], BlobId: "blob_0", ContentHash: "sha256:000"},
		},
	}
	psKey, rawBytes, compBytes, err := WriteArchivedPatchsetPayload(ctx, store, "ps_1", psPayload)
	if err != nil || psKey != "patchsets/v1/ps_1.json.gz" || rawBytes < MinOffloadPayloadBytes || compBytes == 0 {
		t.Fatalf("WriteArchivedPatchsetPayload = (%q, %d, %d, %v)", psKey, rawBytes, compBytes, err)
	}
	gotPS, err := ReadArchivedPatchsetPayload(ctx, store, psKey)
	if err != nil || gotPS == nil || len(gotPS.FileEdits) != len(largeEdits) || gotPS.FileEdits[0].GetBlobId() != "blob_1" || len(gotPS.ChangedPaths) != len(largeChangedPaths) {
		t.Fatalf("ReadArchivedPatchsetPayload = %+v, err=%v", gotPS, err)
	}

	// Blame snapshot key is deterministic and commit-scoped.
	bk1 := BlameSnapshotObjectKey("sha256:abc", "/acme/payment/main.go")
	bk2 := BlameSnapshotObjectKey("sha256:abc", "/acme/payment/main.go")
	if bk1 != bk2 || !strings.HasPrefix(bk1, "blame/v1/sha256:abc/") {
		t.Fatalf("unexpected BlameSnapshotObjectKey: %q vs %q", bk1, bk2)
	}
}
