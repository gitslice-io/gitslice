package storage

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
)

const (
	// EmptyObjectKeySentinel marks rows whose offloaded fields were empty so
	// background compaction does not re-select them on every sweep.
	EmptyObjectKeySentinel = "empty"

	// maxArchivedPayloadDecompressedBytes bounds gzip decompression for
	// offloaded patchset and automation payloads.
	maxArchivedPayloadDecompressedBytes = 64 << 20 // 64 MiB

	// DefaultProcessedOutboxRetention is how long processed outbox rows are
	// retained before background pruning deletes them.
	DefaultProcessedOutboxRetention = 7 * 24 * time.Hour

	// DefaultFinishedPendingPublishRetention is how long published/failed
	// pending_publish rows are retained before background pruning deletes them.
	DefaultFinishedPendingPublishRetention = 30 * 24 * time.Hour

	// DefaultReadNotificationRetention is how long read notifications are
	// retained before background pruning deletes them.
	DefaultReadNotificationRetention = 30 * 24 * time.Hour

	// DefaultUnreadNotificationRetention is how long unread notifications are
	// retained before background pruning deletes them.
	DefaultUnreadNotificationRetention = 90 * 24 * time.Hour

	// DefaultCheckRunRetention is how long terminal check_runs and check_results
	// for closed or orphaned changesets are retained before background pruning
	// deletes them along with archived check log objects.
	DefaultCheckRunRetention = 90 * 24 * time.Hour

	// DefaultBlameSnapshotRetention is how long blame_snapshots rows and their
	// offloaded object-store payloads are retained before background pruning
	// deletes them (matching the 90d R2 lifecycle TTL on blame/v1/).
	DefaultBlameSnapshotRetention = 90 * 24 * time.Hour

	// MinOffloadPayloadBytes is the minimum uncompressed JSON payload size for
	// offloading patchsets and automation-data to object storage. Smaller
	// payloads stay inline in SQL to avoid Class A Put amplification and
	// thousands of tiny objects.
	MinOffloadPayloadBytes = 2 << 10 // 2 KiB
)

// ConditionalPutter is optionally implemented by objectstore.Store
// implementations that support conditional create-if-absent writes
// (e.g., S3/R2 PutObject with If-None-Match: *).
type ConditionalPutter interface {
	PutIfAbsent(ctx context.Context, key string, r io.Reader) error
}

// SQLCompactionStats reports work performed by a single CompactSQLStorage pass.
type SQLCompactionStats struct {
	OutboxRowsDeleted         int64 `json:"outbox_rows_deleted"`
	PendingPublishRowsDeleted int64 `json:"pending_publish_rows_deleted"`
	SessionsDeleted           int64 `json:"sessions_deleted"`
	NotificationsDeleted      int64 `json:"notifications_deleted"`
	CheckRunsDeleted          int64 `json:"check_runs_deleted"`
	CheckResultsDeleted       int64 `json:"check_results_deleted"`
	BlameSnapshotsDeleted     int64 `json:"blame_snapshots_deleted"`
	BlameSnapshotsOffloaded   int   `json:"blame_snapshots_offloaded"`
	PatchsetsOffloaded        int   `json:"patchsets_offloaded"`
	AutomationSpecsOffloaded  int   `json:"automation_specs_offloaded"`
	AutomationDataOffloaded   int   `json:"automation_data_offloaded"`
	RawBytesOffloaded         int64 `json:"raw_bytes_offloaded"`
	CompressedBytesWritten    int64 `json:"compressed_bytes_written"`
}

// Add merges delta into s.
func (s *SQLCompactionStats) Add(delta SQLCompactionStats) {
	s.OutboxRowsDeleted += delta.OutboxRowsDeleted
	s.PendingPublishRowsDeleted += delta.PendingPublishRowsDeleted
	s.SessionsDeleted += delta.SessionsDeleted
	s.NotificationsDeleted += delta.NotificationsDeleted
	s.CheckRunsDeleted += delta.CheckRunsDeleted
	s.CheckResultsDeleted += delta.CheckResultsDeleted
	s.BlameSnapshotsDeleted += delta.BlameSnapshotsDeleted
	s.BlameSnapshotsOffloaded += delta.BlameSnapshotsOffloaded
	s.PatchsetsOffloaded += delta.PatchsetsOffloaded
	s.AutomationSpecsOffloaded += delta.AutomationSpecsOffloaded
	s.AutomationDataOffloaded += delta.AutomationDataOffloaded
	s.RawBytesOffloaded += delta.RawBytesOffloaded
	s.CompressedBytesWritten += delta.CompressedBytesWritten
}

// TotalItemsProcessed returns the total rows deleted or offloaded in this pass.
func (s SQLCompactionStats) TotalItemsProcessed() int64 {
	return s.OutboxRowsDeleted +
		s.PendingPublishRowsDeleted +
		s.SessionsDeleted +
		s.NotificationsDeleted +
		s.CheckRunsDeleted +
		s.CheckResultsDeleted +
		s.BlameSnapshotsDeleted +
		int64(s.BlameSnapshotsOffloaded) +
		int64(s.PatchsetsOffloaded) +
		int64(s.AutomationSpecsOffloaded) +
		int64(s.AutomationDataOffloaded)
}

// SQLStorageMaintainer is optionally implemented by SQL backends that prune
// processed queue rows and offload heavy binary/JSONB columns to object storage.
type SQLStorageMaintainer interface {
	CompactSQLStorage(ctx context.Context, batchSize int, outboxBefore, pendingBefore time.Time) (SQLCompactionStats, error)
}

// BlameSnapshotObjectKey returns the dedicated immutable object-store key for a
// blame snapshot's gzipped payload.
func BlameSnapshotObjectKey(commitID, filePath string) string {
	sum := sha256.Sum256([]byte(filePath))
	cleanCommit := strings.ReplaceAll(strings.TrimSpace(commitID), "/", "_")
	return "blame/v1/" + cleanCommit + "/" + hex.EncodeToString(sum[:]) + ".gz"
}

// PatchsetPayloadObjectKey returns the dedicated immutable object-store key for
// a patchset's heavy edit/diff metadata payload.
func PatchsetPayloadObjectKey(patchsetID string) string {
	return "patchsets/v1/" + strings.TrimSpace(patchsetID) + ".json.gz"
}

// AutomationSpecObjectKey returns the content-addressed object-store key for a
// resolved automation spec JSON payload (deduplicated across runs).
func AutomationSpecObjectKey(specJSON []byte) string {
	sum := sha256.Sum256(specJSON)
	return "automation-specs/v1/" + hex.EncodeToString(sum[:]) + ".json.gz"
}

// AutomationDataObjectKey returns the per-run object-store key for a completed
// automation run's payload, state, and outputs.
func AutomationDataObjectKey(runID string) string {
	return "automation-data/v1/" + strings.TrimSpace(runID) + ".json.gz"
}

// ArchivedPatchsetPayload holds the heavy JSONB columns offloaded from a
// patchsets SQL row.
type ArchivedPatchsetPayload struct {
	ChangedPaths []string                   `json:"changed_paths,omitempty"`
	FileEdits    []*corev1.FileEdit         `json:"file_edits,omitempty"`
	Coverage     []*corev1.PathCoverage     `json:"coverage,omitempty"`
	PathBases    []*corev1.PathBase         `json:"path_bases,omitempty"`
	ReadSet      []*corev1.PathSetEntry     `json:"read_set,omitempty"`
	WriteSet     []*corev1.PathSetEntry     `json:"write_set,omitempty"`
	Conflicts    []*corev1.PatchsetConflict `json:"conflicts,omitempty"`
}

// IsEmpty reports whether every offloaded patchset field is empty.
func (p ArchivedPatchsetPayload) IsEmpty() bool {
	return len(p.ChangedPaths) == 0 &&
		len(p.FileEdits) == 0 &&
		len(p.Coverage) == 0 &&
		len(p.PathBases) == 0 &&
		len(p.ReadSet) == 0 &&
		len(p.WriteSet) == 0 &&
		len(p.Conflicts) == 0
}

// ArchivedAutomationData holds the per-run payload, state, and outputs
// offloaded from a completed automation_runs SQL row.
type ArchivedAutomationData struct {
	Payload json.RawMessage   `json:"payload,omitempty"`
	State   json.RawMessage   `json:"state,omitempty"`
	Outputs map[string]string `json:"outputs,omitempty"`
}

// IsEmpty reports whether payload, state, and outputs are all empty.
func (d ArchivedAutomationData) IsEmpty() bool {
	return IsEmptyJSONBytes(d.Payload) && IsEmptyJSONBytes(d.State) && len(d.Outputs) == 0
}

// IsEmptyJSONBytes reports whether raw is empty, null, {}, or [].
func IsEmptyJSONBytes(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	return bytes.Equal(trimmed, []byte("null")) ||
		bytes.Equal(trimmed, []byte("{}")) ||
		bytes.Equal(trimmed, []byte("[]"))
}

func gzipBytes(key string, raw []byte) ([]byte, error) {
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		return nil, fmt.Errorf("compress %s: %w", key, err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("finalize compressed %s: %w", key, err)
	}
	return gzBuf.Bytes(), nil
}

// WriteGzippedBytes compresses raw with gzip and writes it to key in store.
func WriteGzippedBytes(ctx context.Context, store objectstore.Store, key string, raw []byte) (rawBytes, compressedBytes int64, err error) {
	if store == nil {
		return 0, 0, fmt.Errorf("object store is not configured")
	}
	payload, err := gzipBytes(key, raw)
	if err != nil {
		return 0, 0, err
	}
	if err := store.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		return 0, 0, fmt.Errorf("put %s: %w", key, err)
	}
	return int64(len(raw)), int64(len(payload)), nil
}

// WriteGzippedBytesIfAbsent compresses raw with gzip and writes it to key in
// store using PutIfAbsent when supported, falling back to Put otherwise.
func WriteGzippedBytesIfAbsent(ctx context.Context, store objectstore.Store, key string, raw []byte) (rawBytes, compressedBytes int64, err error) {
	if store == nil {
		return 0, 0, fmt.Errorf("object store is not configured")
	}
	payload, err := gzipBytes(key, raw)
	if err != nil {
		return 0, 0, err
	}
	if cp, ok := store.(ConditionalPutter); ok {
		if err := cp.PutIfAbsent(ctx, key, bytes.NewReader(payload)); err != nil {
			return 0, 0, fmt.Errorf("put-if-absent %s: %w", key, err)
		}
		return int64(len(raw)), int64(len(payload)), nil
	}
	if err := store.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		return 0, 0, fmt.Errorf("put %s: %w", key, err)
	}
	return int64(len(raw)), int64(len(payload)), nil
}

// ErrArchivedPayloadMissing is returned by strict archived-payload readers
// when a non-empty payload object key cannot be found or is empty in object
// storage.
var ErrArchivedPayloadMissing = errors.New("archived payload missing")

// ReadGzippedBytes reads and decompresses a gzipped object from reader.
// Returns nil, nil when the object does not exist.
func ReadGzippedBytes(ctx context.Context, reader ObjectReader, key string) ([]byte, error) {
	if reader == nil || strings.TrimSpace(key) == "" || key == EmptyObjectKeySentinel {
		return nil, nil
	}
	return readGzippedBytes(ctx, reader, key, false)
}

// ReadGzippedBytesStrict reads and decompresses a required gzipped object from
// reader. Legitimate inline ("") and empty-sentinel ("empty") keys return
// (nil, nil); any other key that cannot be loaded or decompresses to empty
// bytes returns an error wrapping ErrArchivedPayloadMissing.
func ReadGzippedBytesStrict(ctx context.Context, reader ObjectReader, key string) ([]byte, error) {
	key = strings.TrimSpace(key)
	if key == "" || key == EmptyObjectKeySentinel {
		return nil, nil
	}
	if reader == nil {
		return nil, fmt.Errorf("%w: object store is not configured for %s", ErrArchivedPayloadMissing, key)
	}
	return readGzippedBytes(ctx, reader, key, true)
}

func readGzippedBytes(ctx context.Context, reader ObjectReader, key string, strict bool) ([]byte, error) {
	rc, err := reader.Get(ctx, key, 0, 0)
	if err != nil {
		if isLogObjectNotFound(err) {
			if strict {
				return nil, fmt.Errorf("%w: %s", ErrArchivedPayloadMissing, key)
			}
			return nil, nil
		}
		return nil, fmt.Errorf("get %s: %w", key, err)
	}
	compressed, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read %s: %w", key, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close %s: %w", key, closeErr)
	}
	if len(compressed) == 0 {
		if strict {
			return nil, fmt.Errorf("%w: empty object %s", ErrArchivedPayloadMissing, key)
		}
		return nil, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("open gzip %s: %w", key, err)
	}
	defer gr.Close()
	raw, err := io.ReadAll(io.LimitReader(gr, maxArchivedPayloadDecompressedBytes+1))
	if err != nil {
		return nil, fmt.Errorf("decompress %s: %w", key, err)
	}
	if int64(len(raw)) > maxArchivedPayloadDecompressedBytes {
		return nil, fmt.Errorf("archived object %s exceeds %d byte limit", key, maxArchivedPayloadDecompressedBytes)
	}
	if strict && len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty decompressed payload %s", ErrArchivedPayloadMissing, key)
	}
	return raw, nil
}

// WriteArchivedPatchsetPayload encodes and stores a patchset's heavy fields in store.
// Payloads smaller than MinOffloadPayloadBytes are left inline in SQL (returning
// an empty key with no object-store write).
func WriteArchivedPatchsetPayload(ctx context.Context, store objectstore.Store, patchsetID string, payload ArchivedPatchsetPayload) (key string, rawBytes, compressedBytes int64, err error) {
	if payload.IsEmpty() {
		return EmptyObjectKeySentinel, 0, 0, nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", 0, 0, fmt.Errorf("marshal patchset payload %s: %w", patchsetID, err)
	}
	if len(raw) < MinOffloadPayloadBytes {
		return "", 0, 0, nil
	}
	key = PatchsetPayloadObjectKey(patchsetID)
	rawBytes, compressedBytes, err = WriteGzippedBytes(ctx, store, key, raw)
	if err != nil {
		return "", 0, 0, err
	}
	return key, rawBytes, compressedBytes, nil
}

// ReadArchivedPatchsetPayload loads and decodes a patchset's heavy fields from reader.
func ReadArchivedPatchsetPayload(ctx context.Context, reader ObjectReader, key string) (*ArchivedPatchsetPayload, error) {
	if reader == nil || strings.TrimSpace(key) == "" || key == EmptyObjectKeySentinel {
		return nil, nil
	}
	raw, err := ReadGzippedBytes(ctx, reader, key)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var payload ArchivedPatchsetPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("unmarshal patchset payload %s: %w", key, err)
	}
	return &payload, nil
}

// ReadArchivedPatchsetPayloadStrict loads and decodes a required archived
// patchset payload. Inline ("") and EmptyObjectKeySentinel keys return (nil, nil).
// Missing, empty, or corrupt archived objects return an error instead of
// silently returning empty file edits.
func ReadArchivedPatchsetPayloadStrict(ctx context.Context, reader ObjectReader, key string) (*ArchivedPatchsetPayload, error) {
	key = strings.TrimSpace(key)
	if key == "" || key == EmptyObjectKeySentinel {
		return nil, nil
	}
	raw, err := ReadGzippedBytesStrict(ctx, reader, key)
	if err != nil {
		return nil, err
	}
	var payload ArchivedPatchsetPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("unmarshal patchset payload %s: %w", key, err)
	}
	return &payload, nil
}

// WriteArchivedAutomationSpec writes a content-addressed automation spec to store
// using PutIfAbsent when supported to avoid redundant overwrites.
func WriteArchivedAutomationSpec(ctx context.Context, store objectstore.Store, specJSON []byte) (key string, rawBytes, compressedBytes int64, err error) {
	if IsEmptyJSONBytes(specJSON) {
		return EmptyObjectKeySentinel, 0, 0, nil
	}
	key = AutomationSpecObjectKey(specJSON)
	rawBytes, compressedBytes, err = WriteGzippedBytesIfAbsent(ctx, store, key, specJSON)
	if err != nil {
		return "", 0, 0, err
	}
	return key, rawBytes, compressedBytes, nil
}

// ReadArchivedAutomationSpec loads an archived automation spec from reader.
func ReadArchivedAutomationSpec(ctx context.Context, reader ObjectReader, key string) ([]byte, error) {
	if reader == nil || strings.TrimSpace(key) == "" || key == EmptyObjectKeySentinel {
		return nil, nil
	}
	return ReadGzippedBytes(ctx, reader, key)
}

// WriteArchivedAutomationData encodes and stores a completed automation run's
// payload, state, and outputs in store. Payloads smaller than
// MinOffloadPayloadBytes are left inline in SQL (returning an empty key with no
// object-store write).
func WriteArchivedAutomationData(ctx context.Context, store objectstore.Store, runID string, data ArchivedAutomationData) (key string, rawBytes, compressedBytes int64, err error) {
	if data.IsEmpty() {
		return EmptyObjectKeySentinel, 0, 0, nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return "", 0, 0, fmt.Errorf("marshal automation data %s: %w", runID, err)
	}
	if len(raw) < MinOffloadPayloadBytes {
		return "", 0, 0, nil
	}
	key = AutomationDataObjectKey(runID)
	rawBytes, compressedBytes, err = WriteGzippedBytes(ctx, store, key, raw)
	if err != nil {
		return "", 0, 0, err
	}
	return key, rawBytes, compressedBytes, nil
}

// ReadArchivedAutomationData loads and decodes a completed automation run's
// payload, state, and outputs from reader.
func ReadArchivedAutomationData(ctx context.Context, reader ObjectReader, key string) (*ArchivedAutomationData, error) {
	if reader == nil || strings.TrimSpace(key) == "" || key == EmptyObjectKeySentinel {
		return nil, nil
	}
	raw, err := ReadGzippedBytes(ctx, reader, key)
	if err != nil || len(raw) == 0 {
		return nil, err
	}
	var data ArchivedAutomationData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("unmarshal automation data %s: %w", key, err)
	}
	return &data, nil
}

func isArchivedObjectNotFound(err error) bool {
	if err == nil {
		return false
	}
	if isLogObjectNotFound(err) {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "notfound")
}

// DeleteArchivedObjects removes archived SQL offload/log object keys from store,
// using ObjectBatchDeleter.DeleteBatch (chunked up to DefaultObjectGCBatchDeleteLimit
// keys per call) when supported and falling back to per-key Delete otherwise.
// Empty keys, EmptyObjectKeySentinel, and not-found errors are ignored so cleanup
// stays idempotent even if bucket lifecycle rules already expired the objects.
func DeleteArchivedObjects(ctx context.Context, store objectstore.Store, keys []string) error {
	if store == nil || len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	cleaned := make([]string, 0, len(keys))
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" || key == EmptyObjectKeySentinel {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		cleaned = append(cleaned, key)
	}
	if len(cleaned) == 0 {
		return nil
	}
	if bd, ok := store.(ObjectBatchDeleter); ok {
		for start := 0; start < len(cleaned); start += DefaultObjectGCBatchDeleteLimit {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := start + DefaultObjectGCBatchDeleteLimit
			if end > len(cleaned) {
				end = len(cleaned)
			}
			if err := bd.DeleteBatch(ctx, cleaned[start:end]); err != nil && !isArchivedObjectNotFound(err) {
				return fmt.Errorf("delete archived objects batch [%d:%d]: %w", start, end, err)
			}
		}
		return nil
	}
	for _, key := range cleaned {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := store.Delete(ctx, key); err != nil && !isArchivedObjectNotFound(err) {
			return fmt.Errorf("delete archived object %s: %w", key, err)
		}
	}
	return nil
}
