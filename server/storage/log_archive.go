package storage

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gitslice.io/gitslice/core/objectstore"
)

const (
	// maxArchivedLogDecompressedBytes caps decompressed archive reads to defend
	// against corrupt or adversarial gzip payloads.
	maxArchivedLogDecompressedBytes = 64 << 20 // 64 MiB
)

// LogCompactionStats reports work performed by a single CompactRunLogs pass.
type LogCompactionStats struct {
	CheckRunsCompacted       int   `json:"check_runs_compacted"`
	CheckLogRowsDeleted      int64 `json:"check_log_rows_deleted"`
	AutomationRunsCompacted  int   `json:"automation_runs_compacted"`
	AutomationLogRowsDeleted int64 `json:"automation_log_rows_deleted"`
	RawBytesArchived         int64 `json:"raw_bytes_archived"`
	CompressedBytesWritten   int64 `json:"compressed_bytes_written"`
}

// Add merges delta into s.
func (s *LogCompactionStats) Add(delta LogCompactionStats) {
	s.CheckRunsCompacted += delta.CheckRunsCompacted
	s.CheckLogRowsDeleted += delta.CheckLogRowsDeleted
	s.AutomationRunsCompacted += delta.AutomationRunsCompacted
	s.AutomationLogRowsDeleted += delta.AutomationLogRowsDeleted
	s.RawBytesArchived += delta.RawBytesArchived
	s.CompressedBytesWritten += delta.CompressedBytesWritten
}

// TotalRunsCompacted returns the total number of runs compacted in this pass.
func (s LogCompactionStats) TotalRunsCompacted() int {
	return s.CheckRunsCompacted + s.AutomationRunsCompacted
}

// LogArchiver is optionally implemented by storage backends that offload
// completed check_run_logs and automation_run_logs to object storage and clean
// up the corresponding SQL rows.
type LogArchiver interface {
	SetLogObjectStore(store objectstore.Store)
	CompactRunLogs(ctx context.Context, batchSize int) (LogCompactionStats, error)
}

// ArchivedLogEntry is one serialized log chunk stored inside a gzipped JSONL
// log archive in object storage.
type ArchivedLogEntry struct {
	Seq       int64     `json:"seq"`
	Stream    string    `json:"stream"`
	Chunk     string    `json:"chunk"`
	CreatedAt time.Time `json:"created_at,omitempty"`
}

// CheckRunLogObjectKey returns the dedicated immutable object-store key for a
// check run's archived logs through archivedSeq. Including archivedSeq makes
// every archive object immutable so object caches and write-once stores never
// serve stale bytes if a late chunk triggers re-compaction.
func CheckRunLogObjectKey(runID string, archivedSeq int64) string {
	return "check-logs/v1/" + strings.TrimSpace(runID) + "-s" + strconv.FormatInt(archivedSeq, 10) + ".jsonl.gz"
}

// AutomationRunLogObjectKey returns the dedicated immutable object-store key
// for an automation run's archived logs through archivedSeq.
func AutomationRunLogObjectKey(runID string, archivedSeq int64) string {
	return "automation-logs/v1/" + strings.TrimSpace(runID) + "-s" + strconv.FormatInt(archivedSeq, 10) + ".jsonl.gz"
}

// MergeArchivedLogEntries merges two slices of log entries by Seq, preferring
// entries from overlay on duplicate sequence numbers and sorting ascending.
func MergeArchivedLogEntries(base, overlay []ArchivedLogEntry) []ArchivedLogEntry {
	if len(base) == 0 && len(overlay) == 0 {
		return nil
	}
	bySeq := make(map[int64]ArchivedLogEntry, len(base)+len(overlay))
	for _, entry := range base {
		if entry.Seq <= 0 {
			continue
		}
		bySeq[entry.Seq] = entry
	}
	for _, entry := range overlay {
		if entry.Seq <= 0 {
			continue
		}
		bySeq[entry.Seq] = entry
	}
	out := make([]ArchivedLogEntry, 0, len(bySeq))
	for _, entry := range bySeq {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Seq < out[j].Seq
	})
	return out
}

// EncodeArchivedLogs compresses entries as gzipped JSON Lines, returning the
// compressed payload and raw uncompressed byte size.
func EncodeArchivedLogs(entries []ArchivedLogEntry) ([]byte, int64, error) {
	var rawBuf bytes.Buffer
	enc := json.NewEncoder(&rawBuf)
	enc.SetEscapeHTML(false)
	for _, entry := range entries {
		if err := enc.Encode(entry); err != nil {
			return nil, 0, fmt.Errorf("encode archived log seq %d: %w", entry.Seq, err)
		}
	}
	rawBytes := int64(rawBuf.Len())
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(rawBuf.Bytes()); err != nil {
		_ = gw.Close()
		return nil, 0, fmt.Errorf("compress archived logs: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, 0, fmt.Errorf("finalize compressed archived logs: %w", err)
	}
	return gzBuf.Bytes(), rawBytes, nil
}

// DecodeArchivedLogs decompresses a gzipped JSON Lines log archive.
func DecodeArchivedLogs(compressed []byte) ([]ArchivedLogEntry, error) {
	if len(compressed) == 0 {
		return nil, nil
	}
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("open gzip archived logs: %w", err)
	}
	defer gr.Close()

	limited := io.LimitReader(gr, maxArchivedLogDecompressedBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read gzip archived logs: %w", err)
	}
	if int64(len(raw)) > maxArchivedLogDecompressedBytes {
		return nil, fmt.Errorf("archived log exceeds %d byte limit", maxArchivedLogDecompressedBytes)
	}

	var out []ArchivedLogEntry
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	// Support individual chunks up to 8 MiB (user-uploaded logs cap at 4 MiB).
	scanner.Buffer(make([]byte, 64*1024), 8<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry ArchivedLogEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, fmt.Errorf("decode archived log line: %w", err)
		}
		out = append(out, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan archived logs: %w", err)
	}
	return out, nil
}

// WriteArchivedLogs encodes and stores entries at key in store.
func WriteArchivedLogs(ctx context.Context, store objectstore.Store, key string, entries []ArchivedLogEntry) (rawBytes, compressedBytes int64, err error) {
	if store == nil {
		return 0, 0, fmt.Errorf("object store is not configured")
	}
	payload, rawBytes, err := EncodeArchivedLogs(entries)
	if err != nil {
		return 0, 0, err
	}
	if err := store.Put(ctx, key, bytes.NewReader(payload)); err != nil {
		return 0, 0, fmt.Errorf("put archived logs %s: %w", key, err)
	}
	return rawBytes, int64(len(payload)), nil
}

// ReadArchivedLogs loads and decodes entries from key in store. Returns nil, nil
// when the object does not exist.
func ReadArchivedLogs(ctx context.Context, store objectstore.Store, key string) ([]ArchivedLogEntry, error) {
	if store == nil || strings.TrimSpace(key) == "" {
		return nil, nil
	}
	rc, err := store.Get(ctx, key, 0, 0)
	if err != nil {
		if isLogObjectNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get archived logs %s: %w", key, err)
	}
	data, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read archived logs %s: %w", key, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close archived logs %s: %w", key, closeErr)
	}
	return DecodeArchivedLogs(data)
}

func isLogObjectNotFound(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "nosuchkey")
}
