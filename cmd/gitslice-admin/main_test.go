package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/memory"
)

func TestAdminCommandsValidateFlagsAndConfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runMain([]string{"rebuild-indexes"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--yes") {
		t.Fatalf("rebuild-indexes without --yes: code=%d stderr=%q", code, stderr.String())
	}

	stderr.Reset()
	if code := runMain([]string{"gc", "--json"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "dry_run_required") {
		t.Fatalf("gc without --dry-run/--apply: code=%d stderr=%q", code, stderr.String())
	}

	stderr.Reset()
	if code := runMain([]string{"gc", "--dry-run", "--apply", "--json"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "conflicting_flags") {
		t.Fatalf("gc with both --dry-run and --apply: code=%d stderr=%q", code, stderr.String())
	}

	stderr.Reset()
	if code := runMain([]string{"gc", "--dry-run", "--grace", "0s", "--json"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "invalid_grace") {
		t.Fatalf("gc with zero --grace: code=%d stderr=%q", code, stderr.String())
	}

	stderr.Reset()
	if code := runMain([]string{"gc", "--dry-run", "--batch-size", "0", "--json"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "invalid_batch_size") {
		t.Fatalf("gc with zero --batch-size: code=%d stderr=%q", code, stderr.String())
	}

	var reportOut bytes.Buffer
	printAdminObjectGCStats(&reportOut, storage.ObjectGCStats{
		RootsScanned:       3,
		TreesVisited:       5,
		LiveBlobs:          4,
		CandidatesScanned:  6,
		ReclaimedObjects:   1,
		ReclaimedBytes:     128,
		SkippedGraceWindow: 1,
		DurationMs:         12,
		DryRun:             true,
	})
	got := reportOut.String()
	for _, want := range []string{
		"object store gc (dry-run)",
		"roots scanned: 3",
		"trees visited: 5",
		"live blobs: 4",
		"reclaimable: 1 object(s) (128 bytes)",
		"skipped (grace window): 1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("report output missing %q:\n%s", want, got)
		}
	}
}

func TestAdminGC_DryRunAndApplyEndToEnd(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-10 * time.Minute)

	putBlob := func(body string, createdAt time.Time) (blobID, hash, key string) {
		data := []byte(body)
		blobID = objectid.BlobID(data)
		hash = objectid.RawContentHash(data)
		key = objectstore.BlobKey(hash)
		if err := mem.Objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := mem.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), key); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		mem.SetBlobCreatedAt(blobID, createdAt)
		mem.SetObjectModTime(key, createdAt)
		return blobID, hash, key
	}

	liveID, liveHash, liveKey := putBlob("live commit content", oldTime)
	mem.PutCommitWithFiles("c_live", []storage.FileEntry{
		{Path: "/acme/app/live.txt", BlobID: liveID, ContentHash: liveHash, Mode: 0o644, Size: int64(len("live commit content"))},
	}, []string{"/acme/app/live.txt"})

	_, _, inflightKey := putBlob("inflight upload", recentTime)
	deadID, _, deadKey := putBlob("expired orphan blob", oldTime)

	prevOpener := openAdminGCBackend
	openAdminGCBackend = func(context.Context) (adminGCResources, error) {
		return adminGCResources{Backend: mem, Objects: mem.Objects, Caches: mem.Caches}, nil
	}
	t.Cleanup(func() { openAdminGCBackend = prevOpener })

	// 1. --dry-run --json reports 1 reclaimable object without deleting it.
	var stdout, stderr bytes.Buffer
	code := runMain([]string{"gc", "--dry-run", "--grace", "1h", "--batch-size", "10", "--json"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("gc --dry-run failed: code=%d stderr=%s", code, stderr.String())
	}
	var dryStats storage.ObjectGCStats
	if err := json.Unmarshal(stdout.Bytes(), &dryStats); err != nil {
		t.Fatalf("decode dry-run json: %v\noutput=%s", err, stdout.String())
	}
	if !dryStats.DryRun {
		t.Fatalf("expected dry_run=true, got %+v", dryStats)
	}
	if dryStats.ReclaimedObjects != 1 || dryStats.ReclaimedBytes != int64(len("expired orphan blob")) {
		t.Fatalf("dry-run stats = %+v, want 1 object (%d bytes)", dryStats, len("expired orphan blob"))
	}
	if dryStats.SkippedGraceWindow != 1 {
		t.Fatalf("dry-run skipped_grace_window = %d, want 1", dryStats.SkippedGraceWindow)
	}
	if _, err := mem.Objects.Get(ctx, deadKey, 0, 0); err != nil {
		t.Fatalf("dry-run must not delete deadKey: %v", err)
	}

	// 2. --apply deletes only the expired orphan blob and preserves live + grace-window blobs.
	stdout.Reset()
	stderr.Reset()
	code = runMain([]string{"gc", "--apply", "--grace", "1h", "--batch-size", "10"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("gc --apply failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "object store gc (apply)") || !strings.Contains(stdout.String(), "reclaimed: 1 object(s)") {
		t.Fatalf("unexpected apply text output:\n%s", stdout.String())
	}
	if _, err := mem.Objects.Get(ctx, deadKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected deadKey deleted, err=%v", err)
	}
	if _, err := mem.Blobs.GetByID(ctx, deadID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected deadID metadata deleted, err=%v", err)
	}
	if _, err := mem.Objects.Get(ctx, liveKey, 0, 0); err != nil {
		t.Fatalf("expected liveKey preserved, err=%v", err)
	}
	if _, err := mem.Objects.Get(ctx, inflightKey, 0, 0); err != nil {
		t.Fatalf("expected inflightKey preserved, err=%v", err)
	}
}

func TestAdminGC_PreservesLiveWarmCacheAndSweepsExpired(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)

	putBlob := func(data []byte, createdAt time.Time) (blobID, hash, key string) {
		blobID = objectid.BlobID(data)
		hash = objectid.RawContentHash(data)
		key = objectstore.BlobKey(hash)
		if err := mem.Objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if err := mem.Blobs.Upsert(ctx, blobID, hash, int64(len(data)), key); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		mem.SetBlobCreatedAt(blobID, createdAt)
		mem.SetObjectModTime(key, createdAt)
		return blobID, hash, key
	}

	// Live warm cache snapshot (expires in the future): both manifest & referenced blob must survive GC.
	_, liveArtifactHash, liveArtifactKey := putBlob([]byte("live rust artifact rlib"), oldTime)
	liveManifestBytes, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: []cachecfg.SnapshotManifestEntry{{
			Path:        "debug/libapp.rlib",
			Kind:        cachecfg.SnapshotEntryFile,
			ContentHash: liveArtifactHash,
			Mode:        0o644,
			Size:        int64(len("live rust artifact rlib")),
		}},
	})
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest live: %v", err)
	}
	_, liveManifestHash, liveManifestKey := putBlob(liveManifestBytes, oldTime)
	if _, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-live",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       liveManifestHash,
		TotalBytes:       int64(len("live rust artifact rlib")),
		FileCount:        1,
		RetentionSeconds: 3600,
		MaxSnapshots:     10,
		Now:              now,
	}); err != nil {
		t.Fatalf("CommitCacheSnapshot live: %v", err)
	}

	// Expired warm cache snapshot (created 48h ago with 1h TTL): manifest & artifact must be swept.
	_, expArtifactHash, expArtifactKey := putBlob([]byte("expired rust artifact rlib"), oldTime)
	expManifestBytes, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
		Entries: []cachecfg.SnapshotManifestEntry{{
			Path:        "debug/libold.rlib",
			Kind:        cachecfg.SnapshotEntryFile,
			ContentHash: expArtifactHash,
			Mode:        0o644,
			Size:        int64(len("expired rust artifact rlib")),
		}},
	})
	if err != nil {
		t.Fatalf("EncodeSnapshotManifest expired: %v", err)
	}
	_, expManifestHash, expManifestKey := putBlob(expManifestBytes, oldTime)
	if _, err := mem.Caches.CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_1",
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-expired",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       expManifestHash,
		TotalBytes:       int64(len("expired rust artifact rlib")),
		FileCount:        1,
		RetentionSeconds: 3600,
		MaxSnapshots:     10,
		Now:              oldTime,
	}); err != nil {
		t.Fatalf("CommitCacheSnapshot expired: %v", err)
	}

	prevOpener := openAdminGCBackend
	openAdminGCBackend = func(context.Context) (adminGCResources, error) {
		return adminGCResources{Backend: mem, Objects: mem.Objects, Caches: mem.Caches}, nil
	}
	t.Cleanup(func() { openAdminGCBackend = prevOpener })

	var stdout, stderr bytes.Buffer
	if code := runMain([]string{"gc", "--apply", "--grace", "1h", "--batch-size", "10", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("gc --apply failed: code=%d stderr=%s", code, stderr.String())
	}
	var stats storage.ObjectGCStats
	if err := json.Unmarshal(stdout.Bytes(), &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.ReclaimedObjects != 2 {
		t.Fatalf("reclaimed objects = %d, want 2 (expired manifest + expired artifact); stats=%+v", stats.ReclaimedObjects, stats)
	}
	if _, err := mem.Objects.Get(ctx, liveManifestKey, 0, 0); err != nil {
		t.Fatalf("expected live cache manifest preserved: %v", err)
	}
	if _, err := mem.Objects.Get(ctx, liveArtifactKey, 0, 0); err != nil {
		t.Fatalf("expected live cache artifact blob preserved: %v", err)
	}
	if _, err := mem.Objects.Get(ctx, expManifestKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected expired cache manifest swept, err=%v", err)
	}
	if _, err := mem.Objects.Get(ctx, expArtifactKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected expired cache artifact blob swept, err=%v", err)
	}
}
