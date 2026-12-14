package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/contracts/cachecfg"
	"gitslice.io/gitslice/core/cdc"
	"gitslice.io/gitslice/core/objectstore"
)

type fakeGCSource struct {
	roots          ObjectGCRoots
	rootsErr       error
	commits        map[string]ObjectGCCommitInfo
	trees          map[string][]ObjectGCTreeEntry // keyed by treeID (or rootTreeID+":"+dirPath)
	treeReadCounts map[string]int
	treeErrAt      string
	candidates     []ObjectGCCandidate
	candidatesErr  error
	deleteBatches  [][]string
	deleteErr      error
	deletedBlobIDs map[string]bool
	lastCutoff     time.Time
	mu             sync.Mutex
}

func newFakeGCSource() *fakeGCSource {
	return &fakeGCSource{
		commits:        map[string]ObjectGCCommitInfo{},
		trees:          map[string][]ObjectGCTreeEntry{},
		treeReadCounts: map[string]int{},
		deletedBlobIDs: map[string]bool{},
	}
}

func (f *fakeGCSource) CollectGCRoots(_ context.Context, _ objectstore.Store, cutoff time.Time) (ObjectGCRoots, error) {
	f.mu.Lock()
	f.lastCutoff = cutoff
	f.mu.Unlock()
	if f.rootsErr != nil {
		return ObjectGCRoots{}, f.rootsErr
	}
	return f.roots, nil
}

func (f *fakeGCSource) GetGCCommit(_ context.Context, commitID string) (ObjectGCCommitInfo, error) {
	info, ok := f.commits[commitID]
	if !ok {
		return ObjectGCCommitInfo{}, ErrNotFound
	}
	return info, nil
}

func (f *fakeGCSource) ListGCTreeNode(_ context.Context, rootTreeID, dirPath, dirTreeID string) ([]ObjectGCTreeEntry, error) {
	key := dirTreeID
	if key == "" {
		key = rootTreeID
	}
	if f.treeErrAt != "" && key == f.treeErrAt {
		return nil, errors.New("simulated tree read failure")
	}
	entries, ok := f.trees[key]
	if !ok {
		entries, ok = f.trees[rootTreeID+":"+dirPath]
	}
	if !ok {
		return nil, ErrNotFound
	}
	f.mu.Lock()
	f.treeReadCounts[key]++
	f.mu.Unlock()
	return entries, nil
}

func (f *fakeGCSource) ListGCBlobCandidates(_ context.Context) ([]ObjectGCCandidate, error) {
	if f.candidatesErr != nil {
		return nil, f.candidatesErr
	}
	out := make([]ObjectGCCandidate, 0, len(f.candidates))
	for _, c := range f.candidates {
		if f.deletedBlobIDs[c.BlobID] {
			continue
		}
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeGCSource) DeleteGCBlobs(_ context.Context, blobIDs []string) error {
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := append([]string(nil), blobIDs...)
	f.deleteBatches = append(f.deleteBatches, cp)
	for _, id := range cp {
		f.deletedBlobIDs[id] = true
	}
	return nil
}

type fakeObjectStore struct {
	mu          sync.Mutex
	objects     map[string][]byte
	modTimes    map[string]time.Time
	deletedKeys []string
	failDelete  map[string]error
}

func newFakeObjectStore() *fakeObjectStore {
	return &fakeObjectStore{
		objects:    map[string][]byte{},
		modTimes:   map[string]time.Time{},
		failDelete: map[string]error{},
	}
}

func (s *fakeObjectStore) putWithTime(key string, data []byte, modTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = append([]byte(nil), data...)
	s.modTimes[key] = modTime
}

func (s *fakeObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.putWithTime(key, data, time.Now().UTC())
	return nil
}

func (s *fakeObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (s *fakeObjectStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.failDelete[key]; err != nil {
		return err
	}
	if _, ok := s.objects[key]; !ok {
		return ErrNotFound
	}
	delete(s.objects, key)
	delete(s.modTimes, key)
	s.deletedKeys = append(s.deletedKeys, key)
	return nil
}

// listingFakeObjectStore wraps fakeObjectStore and implements ObjectLister.
type listingFakeObjectStore struct {
	*fakeObjectStore
	listErr error
}

func (s *listingFakeObjectStore) ListObjects(_ context.Context, prefix string) ([]ObjectInfo, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ObjectInfo
	for key, data := range s.objects {
		if strings.HasPrefix(key, prefix) {
			out = append(out, ObjectInfo{
				Key:          key,
				Size:         int64(len(data)),
				LastModified: s.modTimes[key],
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func TestRunObjectGC_MarkMemoizationGraceWindowDryRunAndBatchedSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-2 * time.Hour)

	src := newFakeGCSource()
	objs := newFakeObjectStore() // intentionally does NOT implement ObjectLister

	// Commit DAG: c2 -> c1. Both share the same "tree_shared_sub" subtree!
	src.roots = ObjectGCRoots{
		RootCount: 1,
		CommitIDs: []string{"c2"},
	}
	src.commits["c2"] = ObjectGCCommitInfo{CommitID: "c2", ParentIDs: []string{"c1"}, RootTreeID: "tree_c2"}
	src.commits["c1"] = ObjectGCCommitInfo{CommitID: "c1", RootTreeID: "tree_c1"}

	src.trees["tree_c2"] = []ObjectGCTreeEntry{
		{Path: "/app", Kind: "directory", TreeID: "tree_shared_sub"},
		{Path: "/new.txt", Kind: "file", BlobID: "blob_c2", ContentHash: "sha256:c2"},
	}
	src.trees["tree_c1"] = []ObjectGCTreeEntry{
		{Path: "/app", Kind: "directory", TreeID: "tree_shared_sub"},
		{Path: "/old_live.txt", Kind: "file", BlobID: "blob_c1", ContentHash: "sha256:c1"},
	}
	src.trees["tree_shared_sub"] = []ObjectGCTreeEntry{
		{Path: "/app/lib.go", Kind: "file", BlobID: "blob_shared", ContentHash: "sha256:shared"},
	}

	// Build-cache / extra root tree protecting blob_extra.
	src.trees["tree_cache_head"] = []ObjectGCTreeEntry{
		{Path: "/target/a.rlib", Kind: "file", BlobID: "blob_extra", ContentHash: "sha256:extra"},
	}

	addCandidate := func(blobID, hash string, size int64, createdAt time.Time) {
		loc := objectstore.BlobKey(hash)
		objs.putWithTime(loc, make([]byte, size), createdAt)
		src.candidates = append(src.candidates, ObjectGCCandidate{
			BlobID:          blobID,
			ContentHash:     hash,
			StorageLocation: loc,
			Size:            size,
			CreatedAt:       createdAt,
		})
	}

	// Live blobs (old enough to be swept if they weren't live).
	addCandidate("blob_c2", "sha256:c2", 100, oldTime)
	addCandidate("blob_c1", "sha256:c1", 200, oldTime)
	addCandidate("blob_shared", "sha256:shared", 300, oldTime)
	addCandidate("blob_extra", "sha256:extra", 400, oldTime)

	// Unreachable blobs inside grace window (must be skipped!).
	addCandidate("blob_inflight", "sha256:inflight", 500, recentTime)
	addCandidate("blob_zero_ts", "sha256:zerots", 600, time.Time{})

	// Unreachable blobs outside grace window (must be reclaimed!).
	addCandidate("blob_dead_1", "sha256:dead1", 1000, now.Add(-72*time.Hour))
	addCandidate("blob_dead_2", "sha256:dead2", 2000, now.Add(-48*time.Hour))
	addCandidate("blob_dead_3", "sha256:dead3", 3000, now.Add(-25*time.Hour))

	extraRoots := func(context.Context) ([]string, error) {
		return []string{"tree_cache_head"}, nil
	}

	// 1. Dry-run pass: verifies counts and ensures ZERO deletions.
	dryStats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		DryRun:     true,
		BatchSize:  2,
		ExtraRoots: extraRoots,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("dry-run RunObjectGC: %v", err)
	}
	if !dryStats.DryRun {
		t.Fatalf("expected DryRun=true")
	}
	if dryStats.RootsScanned != 2 { // 1 commit root + 1 extra root
		t.Fatalf("RootsScanned = %d, want 2", dryStats.RootsScanned)
	}
	// Trees visited: tree_c2, tree_c1, tree_shared_sub (ONCE!), tree_cache_head = 4
	if dryStats.TreesVisited != 4 {
		t.Fatalf("TreesVisited = %d, want 4", dryStats.TreesVisited)
	}
	if got := src.treeReadCounts["tree_shared_sub"]; got != 1 {
		t.Fatalf("shared subtree was read %d times, want 1 (memoized)", got)
	}
	if dryStats.LiveBlobs != 4 {
		t.Fatalf("LiveBlobs = %d, want 4", dryStats.LiveBlobs)
	}
	if dryStats.CandidatesScanned != 9 {
		t.Fatalf("CandidatesScanned = %d, want 9", dryStats.CandidatesScanned)
	}
	if dryStats.SkippedGraceWindow != 2 {
		t.Fatalf("SkippedGraceWindow = %d, want 2", dryStats.SkippedGraceWindow)
	}
	if dryStats.ReclaimedObjects != 3 || dryStats.ReclaimedBytes != 6000 {
		t.Fatalf("dry-run reclaimed = (%d objects, %d bytes), want (3, 6000)", dryStats.ReclaimedObjects, dryStats.ReclaimedBytes)
	}
	if len(objs.deletedKeys) != 0 || len(src.deleteBatches) != 0 {
		t.Fatalf("dry-run must not delete anything; deletedKeys=%v batches=%v", objs.deletedKeys, src.deleteBatches)
	}
	// Verify default 24h grace cutoff was passed to CollectGCRoots.
	if !src.lastCutoff.Equal(now.Add(-DefaultObjectGCGracePeriod)) {
		t.Fatalf("cutoff = %v, want %v", src.lastCutoff, now.Add(-DefaultObjectGCGracePeriod))
	}

	// 2. Apply pass with BatchSize=2: verifies batched deletion (2 + 1) and retention of live/grace blobs.
	src.treeReadCounts = map[string]int{}
	applyStats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		DryRun:     false,
		BatchSize:  2,
		ExtraRoots: extraRoots,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("apply RunObjectGC: %v", err)
	}
	if applyStats.DryRun {
		t.Fatalf("expected DryRun=false")
	}
	if applyStats.ReclaimedObjects != 3 || applyStats.ReclaimedBytes != 6000 {
		t.Fatalf("apply reclaimed = (%d objects, %d bytes), want (3, 6000)", applyStats.ReclaimedObjects, applyStats.ReclaimedBytes)
	}
	if len(src.deleteBatches) != 2 || len(src.deleteBatches[0]) != 2 || len(src.deleteBatches[1]) != 1 {
		t.Fatalf("deleteBatches = %v, want 2 batches of sizes [2, 1]", src.deleteBatches)
	}
	// Verify dead blobs are gone from object store and metadata, while live + grace blobs remain.
	for _, dead := range []string{"sha256:dead1", "sha256:dead2", "sha256:dead3"} {
		if _, err := objs.Get(ctx, objectstore.BlobKey(dead), 0, 0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected %s to be deleted, err=%v", dead, err)
		}
	}
	for _, keep := range []string{"sha256:c2", "sha256:c1", "sha256:shared", "sha256:extra", "sha256:inflight", "sha256:zerots"} {
		if _, err := objs.Get(ctx, objectstore.BlobKey(keep), 0, 0); err != nil {
			t.Fatalf("expected %s to remain intact, err=%v", keep, err)
		}
	}
}

func TestRunObjectGC_MaxObjectsSweepsOldestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	src := newFakeGCSource()
	objs := newFakeObjectStore()

	addDead := func(id, hash string, size int64, age time.Duration) {
		loc := objectstore.BlobKey(hash)
		ts := now.Add(-age)
		objs.putWithTime(loc, make([]byte, size), ts)
		src.candidates = append(src.candidates, ObjectGCCandidate{
			BlobID: id, ContentHash: hash, StorageLocation: loc, Size: size, CreatedAt: ts,
		})
	}
	addDead("b_mid", "sha256:mid", 20, 40*time.Hour)
	addDead("b_oldest", "sha256:oldest", 10, 72*time.Hour)
	addDead("b_newer", "sha256:newer", 30, 30*time.Hour)

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		MaxObjects:  2,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != 2 || stats.ReclaimedBytes != 30 {
		t.Fatalf("reclaimed = (%d, %d), want (2, 30)", stats.ReclaimedObjects, stats.ReclaimedBytes)
	}
	if !src.deletedBlobIDs["b_oldest"] || !src.deletedBlobIDs["b_mid"] || src.deletedBlobIDs["b_newer"] {
		t.Fatalf("expected oldest 2 swept, got deleted=%v", src.deletedBlobIDs)
	}
}

func TestRunObjectGC_ObjectListerSweepsLooseOrphanBlobsOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-1 * time.Hour)

	src := newFakeGCSource()
	objs := &listingFakeObjectStore{fakeObjectStore: newFakeObjectStore()}

	// Tracked live blob
	liveKey := objectstore.BlobKey("sha256:live")
	objs.putWithTime(liveKey, make([]byte, 50), oldTime)
	src.roots.BlobIDs = []string{"blob_live"}
	src.candidates = append(src.candidates, ObjectGCCandidate{
		BlobID: "blob_live", ContentHash: "sha256:live", StorageLocation: liveKey, Size: 50, CreatedAt: oldTime,
	})

	// Untracked loose blob older than grace window -> MUST be swept!
	looseOldKey := objectstore.BlobKey("sha256:looseold")
	objs.putWithTime(looseOldKey, make([]byte, 77), oldTime)

	// Untracked loose blob within grace window -> MUST be skipped!
	looseRecentKey := objectstore.BlobKey("sha256:looserecent")
	objs.putWithTime(looseRecentKey, make([]byte, 88), recentTime)

	// Non-blob object (e.g., release asset / archived log) -> MUST NEVER be touched!
	objs.putWithTime("releases/v1/app.tar.gz", make([]byte, 999), oldTime)
	objs.putWithTime("check-logs/v1/run1-s1.jsonl.gz", make([]byte, 123), oldTime)

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	// CandidatesScanned: 1 metadata candidate + 2 loose untracked blobs = 3 (liveKey not double-counted!)
	if stats.CandidatesScanned != 3 {
		t.Fatalf("CandidatesScanned = %d, want 3", stats.CandidatesScanned)
	}
	if stats.ReclaimedObjects != 1 || stats.ReclaimedBytes != 77 {
		t.Fatalf("reclaimed = (%d, %d), want (1, 77)", stats.ReclaimedObjects, stats.ReclaimedBytes)
	}
	if stats.SkippedGraceWindow != 1 {
		t.Fatalf("SkippedGraceWindow = %d, want 1", stats.SkippedGraceWindow)
	}
	if _, err := objs.Get(ctx, looseOldKey, 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected looseOldKey deleted, err=%v", err)
	}
	for _, keep := range []string{liveKey, looseRecentKey, "releases/v1/app.tar.gz", "check-logs/v1/run1-s1.jsonl.gz"} {
		if _, err := objs.Get(ctx, keep, 0, 0); err != nil {
			t.Fatalf("expected %s to remain intact, err=%v", keep, err)
		}
	}
}

func TestRunObjectGC_FailClosedOnMarkErrorAndSharedLocationProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	// 1. Fail-closed on tree read error: zero deletions.
	src := newFakeGCSource()
	objs := newFakeObjectStore()
	src.roots.TreeIDs = []string{"tree_broken"}
	src.treeErrAt = "tree_broken"
	deadKey := objectstore.BlobKey("sha256:dead")
	objs.putWithTime(deadKey, []byte("dead"), oldTime)
	src.candidates = []ObjectGCCandidate{
		{BlobID: "blob_dead", ContentHash: "sha256:dead", StorageLocation: deadKey, Size: 4, CreatedAt: oldTime},
	}
	if _, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{Now: func() time.Time { return now }}); err == nil {
		t.Fatalf("expected error on broken tree walk")
	}
	if len(objs.deletedKeys) != 0 {
		t.Fatalf("fail-closed violation: deleted %v after mark error", objs.deletedKeys)
	}

	// 2. Shared StorageLocation: if one blob row is live, another row pointing
	// to the same StorageLocation must NOT cause deletion of the backing object.
	src2 := newFakeGCSource()
	objs2 := newFakeObjectStore()
	sharedLoc := objectstore.BlobKey("sha256:same")
	objs2.putWithTime(sharedLoc, []byte("payload"), oldTime)
	src2.roots.BlobIDs = []string{"blob_live_a"}
	src2.candidates = []ObjectGCCandidate{
		{BlobID: "blob_alias_b", ContentHash: "sha256:same", StorageLocation: sharedLoc, Size: 7, CreatedAt: oldTime},
		{BlobID: "blob_live_a", ContentHash: "sha256:same", StorageLocation: sharedLoc, Size: 7, CreatedAt: oldTime},
	}
	stats, err := RunObjectGC(ctx, src2, objs2, ObjectGCOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != 0 {
		t.Fatalf("ReclaimedObjects = %d, want 0 for shared live location", stats.ReclaimedObjects)
	}
	if _, err := objs2.Get(ctx, sharedLoc, 0, 0); err != nil {
		t.Fatalf("shared live object was deleted: %v", err)
	}
}

func TestRunObjectGC_ExtraRootsErrorAndDirectFormats(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	src := newFakeGCSource()
	objs := newFakeObjectStore()
	for _, item := range []struct {
		id   string
		hash string
	}{
		{"blob_by_id", "sha256:byid"},
		{"blob_by_hash", "sha256:byhash"},
		{"blob_by_key", "sha256:bykey"},
		{"blob_unprotected", "sha256:unprotected"},
	} {
		loc := objectstore.BlobKey(item.hash)
		objs.putWithTime(loc, []byte("data"), oldTime)
		src.candidates = append(src.candidates, ObjectGCCandidate{
			BlobID: item.id, ContentHash: item.hash, StorageLocation: loc, Size: 4, CreatedAt: oldTime,
		})
	}

	// ExtraRoots error aborts before any deletion.
	if _, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		ExtraRoots: func(context.Context) ([]string, error) { return nil, errors.New("cache db down") },
		Now:        func() time.Time { return now },
	}); err == nil {
		t.Fatalf("expected error from ExtraRoots")
	}
	if len(objs.deletedKeys) != 0 {
		t.Fatalf("expected 0 deletions on ExtraRoots error")
	}

	// ExtraRoots protecting direct blob ID, content hash, and object key.
	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		ExtraRoots: func(context.Context) ([]string, error) {
			return []string{"blob_by_id", "sha256:byhash", objectstore.BlobKey("sha256:bykey")}, nil
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != 1 || !src.deletedBlobIDs["blob_unprotected"] {
		t.Fatalf("expected only blob_unprotected reclaimed, got stats=%+v deleted=%v", stats, src.deletedBlobIDs)
	}
}

func TestRunObjectGC_PartialBatchDeleteFlushesDeletedMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	src := newFakeGCSource()
	objs := newFakeObjectStore()

	k1 := objectstore.BlobKey("sha256:k1")
	k2 := objectstore.BlobKey("sha256:k2")
	objs.putWithTime(k1, []byte("1111"), now.Add(-48*time.Hour))
	objs.putWithTime(k2, []byte("2222"), now.Add(-36*time.Hour))
	objs.failDelete[k2] = errors.New("r2 transient 503")

	src.candidates = []ObjectGCCandidate{
		{BlobID: "b1", ContentHash: "sha256:k1", StorageLocation: k1, Size: 4, CreatedAt: now.Add(-48 * time.Hour)},
		{BlobID: "b2", ContentHash: "sha256:k2", StorageLocation: k2, Size: 4, CreatedAt: now.Add(-36 * time.Hour)},
	}

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		BatchSize: 10,
		Now:       func() time.Time { return now },
	})
	if err == nil {
		t.Fatalf("expected error on k2 delete failure")
	}
	if stats.ReclaimedObjects != 1 {
		t.Fatalf("ReclaimedObjects = %d, want 1", stats.ReclaimedObjects)
	}
	if !src.deletedBlobIDs["b1"] || src.deletedBlobIDs["b2"] {
		t.Fatalf("expected only b1 metadata flushed, got %v", src.deletedBlobIDs)
	}
}

func TestRunObjectGC_ProtectsCDCChunksAndRejectsTraversalKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	// 1. Loose ObjectLister sweeps orphaned old chunks and loose blobs, preserves
	// live CDC chunks referenced by a live manifest, and skips traversal keys.
	src := newFakeGCSource()
	objs := &listingFakeObjectStore{fakeObjectStore: newFakeObjectStore()}
	liveChunkHash := "sha256:abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	liveChunkKey := objectstore.ChunkKey(liveChunkHash)
	orphanChunkKey := "blobs/chunks/sha256/de/ad/deadbeef0123456789"
	traversalKey := "blobs/../releases/v1/app.tar.gz"
	safeLooseKey := objectstore.BlobKey("sha256:safeloose")

	liveManifest, err := cdc.NewManifest("sha256:1111111111111111111111111111111111111111111111111111111111111111", []cdc.ChunkRef{
		{Hash: liveChunkHash, Size: 5},
	})
	if err != nil {
		t.Fatalf("cdc.NewManifest: %v", err)
	}
	liveManifestBytes, err := liveManifest.EncodeBinary()
	if err != nil {
		t.Fatalf("EncodeBinary: %v", err)
	}
	liveManifestKey := objectstore.BlobKey(liveManifest.ContentHash)
	src.roots = ObjectGCRoots{ContentHashes: []string{liveManifest.ContentHash}}
	objs.putWithTime(liveManifestKey, liveManifestBytes, oldTime)
	objs.putWithTime(liveChunkKey, []byte("chunk"), oldTime)
	objs.putWithTime(orphanChunkKey, []byte("orphan"), oldTime)
	objs.putWithTime(traversalKey, []byte("secret"), oldTime)
	objs.putWithTime(safeLooseKey, []byte("garbage"), oldTime)

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != 2 {
		t.Fatalf("ReclaimedObjects = %d, want 2 (safeLooseKey + orphanChunkKey)", stats.ReclaimedObjects)
	}
	if _, err := objs.Get(ctx, liveChunkKey, 0, 0); err != nil {
		t.Fatalf("live FastCDC chunk key was swept: %v", err)
	}
	if _, err := objs.Get(ctx, orphanChunkKey, 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned FastCDC chunk key should have been swept, err=%v", err)
	}
	if _, err := objs.Get(ctx, traversalKey, 0, 0); err != nil {
		t.Fatalf("traversal key should never be swept: %v", err)
	}

	// 2. Poisoned metadata StorageLocation with path traversal fails closed.
	src2 := newFakeGCSource()
	objs2 := newFakeObjectStore()
	src2.candidates = []ObjectGCCandidate{
		{BlobID: "bad_blob", ContentHash: "sha256:bad", StorageLocation: "blobs/../../etc/passwd", Size: 10, CreatedAt: oldTime},
	}
	if _, err := RunObjectGC(ctx, src2, objs2, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid on traversal metadata key, got %v", err)
	}
	if len(objs2.deletedKeys) != 0 {
		t.Fatalf("expected 0 deletions on traversal metadata key, got %v", objs2.deletedKeys)
	}
}

type osNotExistTreeGCSource struct {
	*fakeGCSource
}

func (s *osNotExistTreeGCSource) ListGCTreeNode(ctx context.Context, rootTreeID, dirPath, dirTreeID string) ([]ObjectGCTreeEntry, error) {
	entries, err := s.fakeGCSource.ListGCTreeNode(ctx, rootTreeID, dirPath, dirTreeID)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("open /tmp/trees/%s.json: %w", rootTreeID, os.ErrNotExist)
	}
	return entries, err
}

func TestRunObjectGC_ExtraRootsToleratesOSNotExistButCommitTreesFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	base := newFakeGCSource()
	src := &osNotExistTreeGCSource{fakeGCSource: base}
	objs := newFakeObjectStore()

	extraLoc := objectstore.BlobKey("sha256:extrablob")
	deadLoc := objectstore.BlobKey("sha256:deadblob")
	objs.putWithTime(extraLoc, []byte("extra"), oldTime)
	objs.putWithTime(deadLoc, []byte("dead"), oldTime)
	base.candidates = []ObjectGCCandidate{
		{BlobID: "sha256:extrablobid", ContentHash: "sha256:extrablob", StorageLocation: extraLoc, Size: 5, CreatedAt: oldTime},
		{BlobID: "sha256:deadblobid", ContentHash: "sha256:deadblob", StorageLocation: deadLoc, Size: 4, CreatedAt: oldTime},
	}

	// ExtraRoots passing a raw blob ID when tree store returns wrapped os.ErrNotExist must protect that blob.
	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		ExtraRoots:  func(context.Context) ([]string, error) { return []string{"sha256:extrablobid"}, nil },
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC with ExtraRoots os.ErrNotExist: %v", err)
	}
	if stats.ReclaimedObjects != 1 || !base.deletedBlobIDs["sha256:deadblobid"] || base.deletedBlobIDs["sha256:extrablobid"] {
		t.Fatalf("unexpected stats=%+v deleted=%v", stats, base.deletedBlobIDs)
	}

	// A real commit root tree returning os.ErrNotExist must STILL fail closed!
	base.roots.TreeIDs = []string{"sha256:missing_real_tree"}
	if _, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	}); err == nil {
		t.Fatalf("expected error when real root tree is missing")
	}
}

type batchDeleteFakeObjectStore struct {
	*listingFakeObjectStore
	deleteBatches [][]string
	singleDeletes int
	failBatchAt   int // 1-indexed batch call to fail; 0 disables
	failGet       map[string]error
	failRangeGet  map[string]error
}

func (s *batchDeleteFakeObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	err := s.failGet[key]
	if err == nil && (offset != 0 || length != 0) {
		err = s.failRangeGet[key]
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.listingFakeObjectStore.Get(ctx, key, offset, length)
}

func (s *batchDeleteFakeObjectStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.singleDeletes++
	s.mu.Unlock()
	return s.listingFakeObjectStore.Delete(ctx, key)
}

func (s *batchDeleteFakeObjectStore) DeleteBatch(_ context.Context, keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	callNum := len(s.deleteBatches) + 1
	cp := append([]string(nil), keys...)
	s.deleteBatches = append(s.deleteBatches, cp)
	if s.failBatchAt > 0 && callNum == s.failBatchAt {
		return errors.New("simulated DeleteBatch failure")
	}
	for _, key := range cp {
		delete(s.objects, key)
		delete(s.modTimes, key)
		s.deletedKeys = append(s.deletedKeys, key)
	}
	return nil
}

func TestRunObjectGC_ObjectBatchDeleterChunksUpTo1000Keys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	src := newFakeGCSource()
	objs := &batchDeleteFakeObjectStore{
		listingFakeObjectStore: &listingFakeObjectStore{fakeObjectStore: newFakeObjectStore()},
	}

	const totalDead = 1250
	for i := 0; i < totalDead; i++ {
		hash := fmt.Sprintf("sha256:%064x", i+1)
		loc := objectstore.BlobKey(hash)
		objs.putWithTime(loc, []byte("x"), oldTime)
		src.candidates = append(src.candidates, ObjectGCCandidate{
			BlobID:          fmt.Sprintf("blob_%04d", i),
			ContentHash:     hash,
			StorageLocation: loc,
			Size:            1,
			CreatedAt:       oldTime,
		})
	}

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		BatchSize:   2000, // larger than DefaultObjectGCBatchDeleteLimit (1000)
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC: %v", err)
	}
	if stats.ReclaimedObjects != totalDead {
		t.Fatalf("ReclaimedObjects = %d, want %d", stats.ReclaimedObjects, totalDead)
	}
	if objs.singleDeletes != 0 {
		t.Fatalf("singleDeletes = %d, want 0 when ObjectBatchDeleter is implemented", objs.singleDeletes)
	}
	if len(objs.deleteBatches) != 2 {
		t.Fatalf("DeleteBatch calls = %d, want 2 (1000 + 250)", len(objs.deleteBatches))
	}
	if len(objs.deleteBatches[0]) != DefaultObjectGCBatchDeleteLimit || len(objs.deleteBatches[1]) != 250 {
		t.Fatalf("DeleteBatch chunk sizes = [%d, %d], want [1000, 250]", len(objs.deleteBatches[0]), len(objs.deleteBatches[1]))
	}
	if len(src.deletedBlobIDs) != totalDead {
		t.Fatalf("deleted metadata rows = %d, want %d", len(src.deletedBlobIDs), totalDead)
	}
}

func TestRunObjectGC_FastCDCChunkSweepWarmCacheAndFailSafe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-2 * time.Hour)

	makeHash := func(id int) string {
		return fmt.Sprintf("sha256:%064x", id)
	}
	mustEncodeCDC := func(wholeHash string, chunkHashes ...string) []byte {
		refs := make([]cdc.ChunkRef, 0, len(chunkHashes))
		for _, ch := range chunkHashes {
			refs = append(refs, cdc.ChunkRef{Hash: ch, Size: 16})
		}
		m, err := cdc.NewManifest(wholeHash, refs)
		if err != nil {
			t.Fatalf("cdc.NewManifest: %v", err)
		}
		raw, err := m.EncodeBinary()
		if err != nil {
			t.Fatalf("EncodeBinary: %v", err)
		}
		return raw
	}

	chunkLiveFile := makeHash(101)
	chunkShared := makeHash(102)
	chunkWarmCacheCDC := makeHash(103)
	chunkWarmCacheEntry := makeHash(104)
	chunkExpiredOrphan := makeHash(105)
	chunkRecentOrphan := makeHash(106)

	liveBlobHash := makeHash(201)
	warmCacheFileHash := makeHash(202)
	warmCacheManifestHash := makeHash(203)
	expiredBlobHash := makeHash(204)

	buildFixture := func() (*fakeGCSource, *batchDeleteFakeObjectStore, ObjectGCOptions) {
		src := newFakeGCSource()
		objs := &batchDeleteFakeObjectStore{
			listingFakeObjectStore: &listingFakeObjectStore{fakeObjectStore: newFakeObjectStore()},
			failGet:                map[string]error{},
			failRangeGet:           map[string]error{},
		}

		// Live commit -> tree -> chunked blob (references chunkLiveFile + chunkShared).
		src.roots = ObjectGCRoots{CommitIDs: []string{"c_live"}}
		src.commits["c_live"] = ObjectGCCommitInfo{CommitID: "c_live", RootTreeID: "t_live"}
		src.trees["t_live"] = []ObjectGCTreeEntry{
			{Path: "/big.bin", Kind: "file", BlobID: "b_live", ContentHash: liveBlobHash},
		}
		objs.putWithTime(objectstore.BlobKey(liveBlobHash), mustEncodeCDC(liveBlobHash, chunkLiveFile, chunkShared), oldTime)
		src.candidates = append(src.candidates, ObjectGCCandidate{
			BlobID:          "b_live",
			ContentHash:     liveBlobHash,
			StorageLocation: objectstore.BlobKey(liveBlobHash),
			Size:            64,
			CreatedAt:       oldTime,
		})

		// Live warm cache SnapshotManifest -> references a CDC-chunked file blob
		// (chunkShared + chunkWarmCacheCDC) AND a direct entry.Chunks chunk (chunkWarmCacheEntry).
		objs.putWithTime(objectstore.BlobKey(warmCacheFileHash), mustEncodeCDC(warmCacheFileHash, chunkShared, chunkWarmCacheCDC), oldTime)
		snapManifest, err := cachecfg.EncodeSnapshotManifest(cachecfg.SnapshotManifest{
			Entries: []cachecfg.SnapshotManifestEntry{
				{
					Path:        "target/lib.rlib",
					Kind:        cachecfg.SnapshotEntryFile,
					ContentHash: warmCacheFileHash,
					Size:        32,
				},
				{
					Path:        "target/direct.o",
					Kind:        cachecfg.SnapshotEntryFile,
					ContentHash: makeHash(205),
					Size:        16,
					Chunks: []cachecfg.SnapshotManifestChunk{
						{ContentHash: chunkWarmCacheEntry, Size: 16},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("EncodeSnapshotManifest: %v", err)
		}
		objs.putWithTime(objectstore.BlobKey(makeHash(205)), []byte("small-warm-blob"), oldTime)
		objs.putWithTime(objectstore.BlobKey(warmCacheManifestHash), snapManifest, oldTime)

		// Expired blob manifest referencing chunkShared (must keep!) + chunkExpiredOrphan (must sweep!).
		objs.putWithTime(objectstore.BlobKey(expiredBlobHash), mustEncodeCDC(expiredBlobHash, chunkShared, chunkExpiredOrphan), oldTime)
		src.candidates = append(src.candidates, ObjectGCCandidate{
			BlobID:          "b_expired",
			ContentHash:     expiredBlobHash,
			StorageLocation: objectstore.BlobKey(expiredBlobHash),
			Size:            64,
			CreatedAt:       oldTime,
		})

		// Put all chunks.
		for _, ch := range []string{chunkLiveFile, chunkShared, chunkWarmCacheCDC, chunkWarmCacheEntry, chunkExpiredOrphan} {
			objs.putWithTime(objectstore.ChunkKey(ch), []byte("0123456789abcdef"), oldTime)
		}
		objs.putWithTime(objectstore.ChunkKey(chunkRecentOrphan), []byte("recent-chunk-dat"), recentTime)

		opts := ObjectGCOptions{
			GracePeriod: 24 * time.Hour,
			ExtraRoots: func(context.Context) ([]string, error) {
				return []string{warmCacheManifestHash}, nil
			},
			Now: func() time.Time { return now },
		}
		return src, objs, opts
	}

	// 1. Happy path: preserves all live/warm-cache/shared/recent chunks; sweeps expired manifest + expired orphan chunk.
	src, objs, opts := buildFixture()
	stats, err := RunObjectGC(ctx, src, objs, opts)
	if err != nil {
		t.Fatalf("RunObjectGC happy path: %v", err)
	}
	if stats.ReclaimedObjects != 2 {
		t.Fatalf("ReclaimedObjects = %d, want 2 (b_expired + chunkExpiredOrphan); stats=%+v", stats.ReclaimedObjects, stats)
	}
	if stats.SkippedGraceWindow != 1 {
		t.Fatalf("SkippedGraceWindow = %d, want 1 (chunkRecentOrphan)", stats.SkippedGraceWindow)
	}
	for _, keep := range []string{chunkLiveFile, chunkShared, chunkWarmCacheCDC, chunkWarmCacheEntry, chunkRecentOrphan} {
		if _, err := objs.Get(ctx, objectstore.ChunkKey(keep), 0, 0); err != nil {
			t.Fatalf("expected live/protected chunk %s preserved, err=%v", keep, err)
		}
	}
	if _, err := objs.Get(ctx, objectstore.ChunkKey(chunkExpiredOrphan), 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected expired orphan chunk swept, err=%v", err)
	}

	// 2. Unreadable live manifest (I/O error) must abort sweeping blobs/chunks/ safely!
	src2, objs2, opts2 := buildFixture()
	objs2.failGet[objectstore.BlobKey(liveBlobHash)] = errors.New("simulated R2 timeout")
	stats2, err := RunObjectGC(ctx, src2, objs2, opts2)
	if err != nil {
		t.Fatalf("RunObjectGC unreadable manifest should abort chunk sweep safely, got err=%v", err)
	}
	if stats2.ReclaimedObjects != 1 {
		t.Fatalf("ReclaimedObjects = %d, want 1 (only b_expired; 0 chunks swept)", stats2.ReclaimedObjects)
	}
	if _, err := objs2.Get(ctx, objectstore.ChunkKey(chunkExpiredOrphan), 0, 0); err != nil {
		t.Fatalf("expected 0 chunks swept when a live manifest is unreadable, err=%v", err)
	}

	// 3. Corrupt live CDC manifest (valid magic, bad CRC/body) must also abort sweeping blobs/chunks/ safely!
	src3, objs3, opts3 := buildFixture()
	corrupt := append([]byte{'G', 'S', 'C', 'D', 'C', 'M', 0x00, 0x01}, []byte("corrupted-body-bytes")...)
	objs3.putWithTime(objectstore.BlobKey(liveBlobHash), corrupt, oldTime)
	stats3, err := RunObjectGC(ctx, src3, objs3, opts3)
	if err != nil {
		t.Fatalf("RunObjectGC corrupt manifest should abort chunk sweep safely, got err=%v", err)
	}
	if stats3.ReclaimedObjects != 1 {
		t.Fatalf("ReclaimedObjects = %d, want 1 (only b_expired; 0 chunks swept)", stats3.ReclaimedObjects)
	}
	if _, err := objs3.Get(ctx, objectstore.ChunkKey(chunkExpiredOrphan), 0, 0); err != nil {
		t.Fatalf("expected 0 chunks swept when a live CDC manifest is corrupt, err=%v", err)
	}

	// 4. 0-byte live blob whose ranged Get (bytes=0-63) returns HTTP 416 InvalidRange
	// must fall back to unranged Get(0, 0) and NOT abort chunk sweeping!
	src4, objs4, opts4 := buildFixture()
	emptyHash := makeHash(299)
	emptyKey := objectstore.BlobKey(emptyHash)
	objs4.putWithTime(emptyKey, []byte{}, oldTime)
	objs4.failRangeGet[emptyKey] = errors.New("InvalidRange: HTTP 416 on 0-byte object")
	src4.trees["t_live"] = append(src4.trees["t_live"], ObjectGCTreeEntry{
		Path: "/empty.txt", Kind: "file", BlobID: "b_empty", ContentHash: emptyHash,
	})
	src4.candidates = append(src4.candidates, ObjectGCCandidate{
		BlobID:          "b_empty",
		ContentHash:     emptyHash,
		StorageLocation: emptyKey,
		Size:            0,
		CreatedAt:       oldTime,
	})
	stats4, err := RunObjectGC(ctx, src4, objs4, opts4)
	if err != nil {
		t.Fatalf("RunObjectGC with 0-byte live blob: %v", err)
	}
	if stats4.ReclaimedObjects != 2 {
		t.Fatalf("ReclaimedObjects = %d, want 2 (b_expired + chunkExpiredOrphan); stats=%+v", stats4.ReclaimedObjects, stats4)
	}
	if _, err := objs4.Get(ctx, objectstore.ChunkKey(chunkExpiredOrphan), 0, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected expired orphan chunk swept despite 0-byte live blob 416 range error, err=%v", err)
	}

	// 5. Corrupt warm cache SnapshotManifest (matching LooksLikeSnapshotManifest) must fail closed!
	src5, objs5, opts5 := buildFixture()
	objs5.putWithTime(objectstore.BlobKey(warmCacheManifestHash), []byte(`{"format":"`+cachecfg.SnapshotManifestFormat+`","version":1,"entries":"corrupt"}`), oldTime)
	if _, err := RunObjectGC(ctx, src5, objs5, opts5); err == nil {
		t.Fatalf("expected error on corrupt warm cache SnapshotManifest")
	}
	if _, err := objs5.Get(ctx, objectstore.ChunkKey(chunkExpiredOrphan), 0, 0); err != nil {
		t.Fatalf("expected 0 deletions when warm cache SnapshotManifest is corrupt, err=%v", err)
	}
}

type pagedFakeGCSource struct {
	*fakeGCSource
	pageLimit    int // optional cap to force small pages in test
	pageCalls    int
	fullListCall bool
}

func (p *pagedFakeGCSource) ListGCBlobCandidates(ctx context.Context) ([]ObjectGCCandidate, error) {
	p.fullListCall = true
	return p.fakeGCSource.ListGCBlobCandidates(ctx)
}

func (p *pagedFakeGCSource) ListGCBlobCandidatesPage(_ context.Context, afterBlobID string, limit int) ([]ObjectGCCandidate, error) {
	p.pageCalls++
	if p.candidatesErr != nil {
		return nil, p.candidatesErr
	}
	if p.pageLimit > 0 && limit > p.pageLimit {
		limit = p.pageLimit
	}
	sorted := make([]ObjectGCCandidate, 0, len(p.candidates))
	for _, c := range p.candidates {
		if p.deletedBlobIDs[c.BlobID] {
			continue
		}
		if c.BlobID > afterBlobID {
			sorted = append(sorted, c)
		}
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].BlobID < sorted[j].BlobID })
	if len(sorted) > limit {
		sorted = sorted[:limit]
	}
	return sorted, nil
}

func TestRunObjectGC_PagedObjectGCSourceMultiPageAndCrossPageClosure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	base := newFakeGCSource()
	src := &pagedFakeGCSource{
		fakeGCSource: base,
		// Force tiny pages so we verify multi-page cursor iteration even with few rows.
		// Note: we simulate 5,005 rows so DefaultObjectGCCandidatePageSize (5,000) naturally spans 2 pages!
	}
	objs := newFakeObjectStore()

	// Create 5,005 candidates:
	// - blob_00000 (on page 1) shares StorageLocation with blob_05004 (on page 2)!
	// - Only blob_05004 is referenced by BlobID in roots -> cross-page closure MUST protect blob_00000's shared object!
	// - All other blobs are dead & old -> swept.
	sharedLoc := objectstore.BlobKey("sha256:sharedcrosspage")
	objs.putWithTime(sharedLoc, []byte("shared"), oldTime)
	base.roots = ObjectGCRoots{BlobIDs: []string{"blob_05004"}}

	base.candidates = append(base.candidates, ObjectGCCandidate{
		BlobID:          "blob_00000",
		ContentHash:     "sha256:sharedcrosspage",
		StorageLocation: sharedLoc,
		Size:            6,
		CreatedAt:       oldTime,
	})
	for i := 1; i < 5004; i++ {
		h := fmt.Sprintf("sha256:%064x", i)
		loc := objectstore.BlobKey(h)
		objs.putWithTime(loc, []byte("d"), oldTime)
		base.candidates = append(base.candidates, ObjectGCCandidate{
			BlobID:          fmt.Sprintf("blob_%05d", i),
			ContentHash:     h,
			StorageLocation: loc,
			Size:            1,
			CreatedAt:       oldTime,
		})
	}
	base.candidates = append(base.candidates, ObjectGCCandidate{
		BlobID:          "blob_05004",
		ContentHash:     "sha256:sharedcrosspage",
		StorageLocation: sharedLoc,
		Size:            6,
		CreatedAt:       oldTime,
	})

	stats, err := RunObjectGC(ctx, src, objs, ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		BatchSize:   1000,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunObjectGC paged: %v", err)
	}
	if src.fullListCall {
		t.Fatalf("expected PagedObjectGCSource to be used instead of ListGCBlobCandidates")
	}
	if src.pageCalls < 4 {
		t.Fatalf("expected at least 4 page calls (>=2 pages x >=2 passes), got %d", src.pageCalls)
	}
	if stats.CandidatesScanned != 5005 {
		t.Fatalf("CandidatesScanned = %d, want 5005", stats.CandidatesScanned)
	}
	if stats.ReclaimedObjects != 5003 {
		t.Fatalf("ReclaimedObjects = %d, want 5003 (preserving blob_00000 and blob_05004)", stats.ReclaimedObjects)
	}
	if _, err := objs.Get(ctx, sharedLoc, 0, 0); err != nil {
		t.Fatalf("shared object across pages was swept: %v", err)
	}
	if base.deletedBlobIDs["blob_00000"] || base.deletedBlobIDs["blob_05004"] {
		t.Fatalf("live cross-page blobs should not be deleted")
	}
}
