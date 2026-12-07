package storage

import (
	"strings"
	"testing"
	"time"
)

func TestArchivedLogsEncodeDecodeAndMerge(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 21, 0, 0, 0, time.UTC)
	entries := []ArchivedLogEntry{
		{Seq: 1, Stream: "stdout", Chunk: "line 1\n" + strings.Repeat("ok test package\n", 100), CreatedAt: t0},
		{Seq: 2, Stream: "stderr", Chunk: "warn: something\n", CreatedAt: t0.Add(time.Second)},
	}

	compressed, rawBytes, err := EncodeArchivedLogs(entries)
	if err != nil {
		t.Fatalf("EncodeArchivedLogs: %v", err)
	}
	if rawBytes <= int64(len(compressed)) {
		t.Fatalf("expected gzip compression to shrink repetitive logs: raw=%d compressed=%d", rawBytes, len(compressed))
	}

	decoded, err := DecodeArchivedLogs(compressed)
	if err != nil {
		t.Fatalf("DecodeArchivedLogs: %v", err)
	}
	if len(decoded) != 2 {
		t.Fatalf("decoded len = %d, want 2", len(decoded))
	}
	if decoded[0].Seq != 1 || decoded[0].Stream != "stdout" || decoded[0].Chunk != entries[0].Chunk || !decoded[0].CreatedAt.Equal(t0) {
		t.Fatalf("decoded[0] = %+v", decoded[0])
	}
	if decoded[1].Seq != 2 || decoded[1].Stream != "stderr" || decoded[1].Chunk != entries[1].Chunk {
		t.Fatalf("decoded[1] = %+v", decoded[1])
	}

	merged := MergeArchivedLogEntries(decoded, []ArchivedLogEntry{
		{Seq: 2, Stream: "stderr", Chunk: "updated\n"},
		{Seq: 3, Stream: "stdout", Chunk: "done\n"},
	})
	if len(merged) != 3 || merged[1].Chunk != "updated\n" || merged[2].Seq != 3 {
		t.Fatalf("merged = %+v", merged)
	}
}
