package storage

import (
	"context"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
)

func TestRunObjectGCPreservesLiveCacheManifestFastCDCChunks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	liveChunk1 := []byte("live-fastcdc-chunk-one")
	liveChunk2 := []byte("live-fastcdc-chunk-two")
	deadChunk := []byte("expired-fastcdc-chunk-dead")
	fullBytes := append(append([]byte(nil), liveChunk1...), liveChunk2...)

	hChunk1 := objectid.RawContentHash(liveChunk1)
	hChunk2 := objectid.RawContentHash(liveChunk2)
	hDead := objectid.RawContentHash(deadChunk)
	hFull := objectid.RawContentHash(fullBytes)

	manifestBytes, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: []cachecfg.SnapshotManifestEntry{
			{
				Path:        "debug/river-pilot-daemon",
				Kind:        cachecfg.SnapshotEntryFile,
				ContentHash: hFull,
				Chunks: []cachecfg.SnapshotManifestChunk{
					{ContentHash: hChunk1, Size: int64(len(liveChunk1))},
					{ContentHash: hChunk2, Size: int64(len(liveChunk2))},
				},
				Mode: 0o755,
				Size: int64(len(fullBytes)),
			},
		},
	})
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest: %v", err)
	}
	manifestHash := objectid.RawContentHash(manifestBytes)

	objs := newFakeObjectStore()
	put := func(hash string, data []byte) ObjectGCCandidate {
		key := objectstore.BlobKey(hash)
		objs.putWithTime(key, data, oldTime)
		return ObjectGCCandidate{
			BlobID:          "blob_" + hash[7:15],
			ContentHash:     hash,
			StorageLocation: key,
			Size:            int64(len(data)),
			CreatedAt:       oldTime,
		}
	}

	cManifest := put(manifestHash, manifestBytes)
	cLive1 := put(hChunk1, liveChunk1)
	cLive2 := put(hChunk2, liveChunk2)
	cDead := put(hDead, deadChunk)

	src := newFakeGCSource()
	src.candidates = []ObjectGCCandidate{cManifest, cLive1, cLive2, cDead}

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
		ExtraRoots: func(context.Context) ([]string, error) {
			return []string{manifestHash}, nil
		},
	})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != 1 {
		t.Fatalf("ReclaimedObjects = %d, want 1 (only expired chunk)", stats.ReclaimedObjects)
	}
	for _, liveHash := range []string{manifestHash, hChunk1, hChunk2} {
		if _, ok := objs.objects[objectstore.BlobKey(liveHash)]; !ok {
			t.Fatalf("live FastCDC cache object %s was unexpectedly swept", liveHash)
		}
	}
	if _, ok := objs.objects[objectstore.BlobKey(hDead)]; ok {
		t.Fatalf("dead chunk %s should have been swept", hDead)
	}
}
