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
	data map[string][]byte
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

func TestPatchsetAndAutomationPayloadOffloadCodecs(t *testing.T) {
	ctx := context.Background()
	store := &memTestObjectStore{}

	// Empty patchset returns sentinel without writing to object store.
	emptyKey, rawBytes, compBytes, err := WriteArchivedPatchsetPayload(ctx, store, "ps_empty", ArchivedPatchsetPayload{})
	if err != nil || emptyKey != EmptyObjectKeySentinel || rawBytes != 0 || compBytes != 0 || len(store.data) != 0 {
		t.Fatalf("empty patchset = (%q, %d, %d, %v), objs=%d", emptyKey, rawBytes, compBytes, err, len(store.data))
	}

	psPayload := ArchivedPatchsetPayload{
		ChangedPaths: []string{"/acme/payment/a.go", "/acme/payment/b.go"},
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/a.go", BlobId: "blob_1", ContentHash: "sha256:aaa", Mode: 0o100644},
		},
		PathBases: []*corev1.PathBase{
			{Path: "/acme/payment/a.go", BlobId: "blob_0", ContentHash: "sha256:000"},
		},
	}
	psKey, rawBytes, compBytes, err := WriteArchivedPatchsetPayload(ctx, store, "ps_1", psPayload)
	if err != nil || psKey != "patchsets/v1/ps_1.json.gz" || rawBytes == 0 || compBytes == 0 {
		t.Fatalf("WriteArchivedPatchsetPayload = (%q, %d, %d, %v)", psKey, rawBytes, compBytes, err)
	}
	gotPS, err := ReadArchivedPatchsetPayload(ctx, store, psKey)
	if err != nil || gotPS == nil || len(gotPS.FileEdits) != 1 || gotPS.FileEdits[0].GetBlobId() != "blob_1" || len(gotPS.ChangedPaths) != 2 {
		t.Fatalf("ReadArchivedPatchsetPayload = %+v, err=%v", gotPS, err)
	}

	// Content-addressed automation spec deduplicates identical specs.
	spec := []byte(`{"id":"src/test","action":{"bash":{"run":"` + strings.Repeat("go test ./... && ", 20) + `true"}}}`)
	specKey1, rawSpec, compSpec, err := WriteArchivedAutomationSpec(ctx, store, spec)
	if err != nil || !strings.HasPrefix(specKey1, "automation-specs/v1/") || rawSpec <= compSpec {
		t.Fatalf("WriteArchivedAutomationSpec = (%q, raw=%d, comp=%d, err=%v)", specKey1, rawSpec, compSpec, err)
	}
	specKey2 := AutomationSpecObjectKey(spec)
	if specKey1 != specKey2 {
		t.Fatalf("spec keys differ: %q vs %q", specKey1, specKey2)
	}
	gotSpec, err := ReadArchivedAutomationSpec(ctx, store, specKey1)
	if err != nil || !bytes.Equal(gotSpec, spec) {
		t.Fatalf("ReadArchivedAutomationSpec = %q, err=%v", string(gotSpec), err)
	}

	// Automation run data round-trip.
	autoData := ArchivedAutomationData{
		Payload: []byte(`{"event":"push","paths":["/a"]}`),
		State:   []byte(`{"step":2}`),
		Outputs: map[string]string{"url": "https://example.com"},
	}
	dataKey, _, _, err := WriteArchivedAutomationData(ctx, store, "arun_1", autoData)
	if err != nil || dataKey != "automation-data/v1/arun_1.json.gz" {
		t.Fatalf("WriteArchivedAutomationData = (%q, %v)", dataKey, err)
	}
	gotData, err := ReadArchivedAutomationData(ctx, store, dataKey)
	if err != nil || gotData == nil || string(gotData.Payload) != string(autoData.Payload) || gotData.Outputs["url"] != "https://example.com" {
		t.Fatalf("ReadArchivedAutomationData = %+v, err=%v", gotData, err)
	}

	// Blame snapshot key is deterministic and commit-scoped.
	bk1 := BlameSnapshotObjectKey("sha256:abc", "/acme/payment/main.go")
	bk2 := BlameSnapshotObjectKey("sha256:abc", "/acme/payment/main.go")
	if bk1 != bk2 || !strings.HasPrefix(bk1, "blame/v1/sha256:abc/") {
		t.Fatalf("unexpected BlameSnapshotObjectKey: %q vs %q", bk1, bk2)
	}
}
