package searchshard

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

type gcTestObj struct {
	data    []byte
	modTime time.Time
}

type gcFakeObjectStore struct {
	mu            sync.Mutex
	objs          map[string]gcTestObj
	getErrByKey   map[string]error
	listErr       error
	deleteBatches [][]string
	singleDeletes []string
	deleteErr     error
}

func newGCFakeObjectStore() *gcFakeObjectStore {
	return &gcFakeObjectStore{
		objs:        make(map[string]gcTestObj),
		getErrByKey: make(map[string]error),
	}
}

func (s *gcFakeObjectStore) putWithTime(key string, data []byte, modTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]byte, len(data))
	copy(cp, data)
	s.objs[key] = gcTestObj{data: cp, modTime: modTime}
}

func (s *gcFakeObjectStore) setModTime(key string, modTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if obj, ok := s.objs[key]; ok {
		obj.modTime = modTime
		s.objs[key] = obj
	}
}

func (s *gcFakeObjectStore) setAllModTimes(modTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, obj := range s.objs {
		obj.modTime = modTime
		s.objs[k] = obj
	}
}

func (s *gcFakeObjectStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.objs[key]
	return ok
}

func (s *gcFakeObjectStore) totalDeletes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.singleDeletes)
	for _, b := range s.deleteBatches {
		n += len(b)
	}
	return n
}

func (s *gcFakeObjectStore) Put(_ context.Context, key string, r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[key] = gcTestObj{data: raw, modTime: time.Now().UTC()}
	return nil
}

func (s *gcFakeObjectStore) Get(_ context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err, ok := s.getErrByKey[key]; ok {
		return nil, err
	}
	obj, ok := s.objs[key]
	if !ok {
		return nil, os.ErrNotExist
	}
	data := obj.data
	if offset > 0 {
		if int(offset) >= len(data) {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		data = data[offset:]
	}
	if length > 0 && int(length) < len(data) {
		data = data[:length]
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return io.NopCloser(bytes.NewReader(cp)), nil
}

func (s *gcFakeObjectStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.singleDeletes = append(s.singleDeletes, key)
	delete(s.objs, key)
	return nil
}

func (s *gcFakeObjectStore) ListObjects(_ context.Context, prefix string) ([]storage.ObjectInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []storage.ObjectInfo
	for k, obj := range s.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, storage.ObjectInfo{
				Key:          k,
				Size:         int64(len(obj.data)),
				LastModified: obj.modTime,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (s *gcFakeObjectStore) DeleteBatch(_ context.Context, keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	cp := make([]string, len(keys))
	copy(cp, keys)
	s.deleteBatches = append(s.deleteBatches, cp)
	for _, k := range keys {
		delete(s.objs, k)
	}
	return nil
}

// listerOnlyStore exposes ObjectLister without ObjectBatchDeleter.
type listerOnlyStore struct {
	inner *gcFakeObjectStore
}

func (s *listerOnlyStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.inner.Put(ctx, key, r)
}
func (s *listerOnlyStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return s.inner.Get(ctx, key, offset, length)
}
func (s *listerOnlyStore) Delete(ctx context.Context, key string) error {
	return s.inner.Delete(ctx, key)
}
func (s *listerOnlyStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	return s.inner.ListObjects(ctx, prefix)
}

// nonListingStore implements only objectstore.Store (no ObjectLister).
type nonListingStore struct {
	inner *gcFakeObjectStore
}

func (s *nonListingStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.inner.Put(ctx, key, r)
}
func (s *nonListingStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return s.inner.Get(ctx, key, offset, length)
}
func (s *nonListingStore) Delete(ctx context.Context, key string) error {
	return s.inner.Delete(ctx, key)
}

// cachingListBatchStore simulates a.gcObjectStore(): immutable cached Get on top
// of raw ListObjects + DeleteBatch.
type cachingListBatchStore struct {
	raw   *gcFakeObjectStore
	mu    sync.Mutex
	cache map[string][]byte
}

func (s *cachingListBatchStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.raw.Put(ctx, key, r)
}
func (s *cachingListBatchStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	s.mu.Lock()
	if raw, ok := s.cache[key]; ok {
		s.mu.Unlock()
		cp := make([]byte, len(raw))
		copy(cp, raw)
		return io.NopCloser(bytes.NewReader(cp)), nil
	}
	s.mu.Unlock()
	rc, err := s.raw.Get(ctx, key, offset, length)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.cache == nil {
		s.cache = make(map[string][]byte)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	s.cache[key] = cp
	s.mu.Unlock()
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (s *cachingListBatchStore) Delete(ctx context.Context, key string) error {
	return s.raw.Delete(ctx, key)
}
func (s *cachingListBatchStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	return s.raw.ListObjects(ctx, prefix)
}
func (s *cachingListBatchStore) DeleteBatch(ctx context.Context, keys []string) error {
	return s.raw.DeleteBatch(ctx, keys)
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return raw
}

func putShardFixture(store *gcFakeObjectStore, shardID string, modTime time.Time) (tocKey, dataKey string, totalBytes int64) {
	tocKey = ShardTOCKey(shardID)
	dataKey = ShardDataKey(shardID)
	tocBytes := []byte("toc:" + shardID)
	dataBytes := []byte("gidx-payload:" + shardID)
	store.putWithTime(tocKey, tocBytes, modTime)
	store.putWithTime(dataKey, dataBytes, modTime)
	return tocKey, dataKey, int64(len(tocBytes) + len(dataBytes))
}

func putManifestFixture(t *testing.T, store *gcFakeObjectStore, manifestID string, shardIDs []string, modTime time.Time) (string, int64) {
	t.Helper()
	shards := make([]ShardMeta, len(shardIDs))
	for i, id := range shardIDs {
		shards[i] = ShardMeta{ShardID: id, DocCount: 1}
	}
	raw := mustMarshalJSON(t, Manifest{
		FormatVersion: FormatVersion,
		TotalFiles:    len(shardIDs),
		Shards:        shards,
	})
	key := ManifestKey(manifestID)
	store.putWithTime(key, raw, modTime)
	return key, int64(len(raw))
}

func putPointerFixture(t *testing.T, store *gcFakeObjectStore, key, scope, commitID, manifestID string, modTime time.Time) int64 {
	t.Helper()
	raw := mustMarshalJSON(t, CommitManifestPointer{
		FormatVersion: FormatVersion,
		Scope:         scope,
		CommitID:      commitID,
		ManifestID:    manifestID,
		UpdatedAt:     modTime,
	})
	store.putWithTime(key, raw, modTime)
	return int64(len(raw))
}

func TestRunGCGlobalAndScopedHeadsSharingShards(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	store := newGCFakeObjectStore()

	// Shared and scope-specific live shards.
	sharedID := "sha256:aaaa1111shared"
	globalOnlyID := "sha256:bbbb2222global"
	acmeOnlyID := "sha256:cccc3333acme"
	staleGlobalID := "sha256:dddd4444staleg"
	staleAcmeID := "sha256:eeee5555stalea"

	sharedTOC, sharedData, _ := putShardFixture(store, sharedID, oldTime)
	globalTOC, globalData, _ := putShardFixture(store, globalOnlyID, oldTime)
	acmeTOC, acmeData, _ := putShardFixture(store, acmeOnlyID, oldTime)
	staleGlobalTOC, staleGlobalData, staleGlobalShardBytes := putShardFixture(store, staleGlobalID, oldTime)
	staleAcmeTOC, staleAcmeData, staleAcmeShardBytes := putShardFixture(store, staleAcmeID, oldTime)

	// Live manifests (global, acme sharing sharedID, beta with 0 shards).
	mGlobalLive := "sha256:1111aaaa0001"
	mAcmeLive := "sha256:2222bbbb0002"
	mBetaLive := "sha256:3333cccc0003"
	mGlobalStale := "sha256:4444dddd0004"
	mAcmeStale := "sha256:5555eeee0005"

	mGlobalLiveKey, _ := putManifestFixture(t, store, mGlobalLive, []string{sharedID, globalOnlyID}, oldTime)
	mAcmeLiveKey, _ := putManifestFixture(t, store, mAcmeLive, []string{sharedID, acmeOnlyID}, oldTime)
	mBetaLiveKey, _ := putManifestFixture(t, store, mBetaLive, nil, oldTime)
	mGlobalStaleKey, mGlobalStaleBytes := putManifestFixture(t, store, mGlobalStale, []string{sharedID, staleGlobalID}, oldTime)
	mAcmeStaleKey, mAcmeStaleBytes := putManifestFixture(t, store, mAcmeStale, []string{staleAcmeID}, oldTime)

	// Live head pointers and their commit pointers (all old to verify reachability, not grace).
	cGlobalLive := "sha256:c001liveglobal"
	cAcmeLive := "sha256:c002liveacme"
	cBetaLive := "sha256:c003livebeta"
	cGlobalStale := "sha256:c004staleglobal"
	cAcmeStale := "sha256:c005staleacme"

	putPointerFixture(t, store, LatestHeadKey, "", cGlobalLive, mGlobalLive, oldTime)
	putPointerFixture(t, store, ScopedCommitManifestKey("", cGlobalLive), "", cGlobalLive, mGlobalLive, oldTime)
	putPointerFixture(t, store, ScopedLatestHeadKey("acme"), "acme", cAcmeLive, mAcmeLive, oldTime)
	putPointerFixture(t, store, ScopedCommitManifestKey("acme", cAcmeLive), "acme", cAcmeLive, mAcmeLive, oldTime)
	putPointerFixture(t, store, ScopedLatestHeadKey("beta"), "beta", cBetaLive, mBetaLive, oldTime)
	putPointerFixture(t, store, ScopedCommitManifestKey("beta", cBetaLive), "beta", cBetaLive, mBetaLive, oldTime)

	// Stale commit pointers past grace period.
	cGlobalStaleKey := ScopedCommitManifestKey("", cGlobalStale)
	cAcmeStaleKey := ScopedCommitManifestKey("acme", cAcmeStale)
	cGlobalStaleBytes := putPointerFixture(t, store, cGlobalStaleKey, "", cGlobalStale, mGlobalStale, oldTime)
	cAcmeStaleBytes := putPointerFixture(t, store, cAcmeStaleKey, "acme", cAcmeStale, mAcmeStale, oldTime)

	// Unrecognized keys under search/ and unrelated prefixes must NEVER be deleted.
	unrecognizedKeys := []string{
		"search/README.txt",
		"search/scopes/acme/notes.json",
		"search/shards/orphan.tmp",
		"search/commits/latest.json",
		"blobs/ab/cd/abcd1234",
	}
	for _, k := range unrecognizedKeys {
		store.putWithTime(k, []byte("keep-me"), oldTime)
	}

	stats, err := RunGC(ctx, store, GCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}

	wantReclaimedBytes := staleGlobalShardBytes + staleAcmeShardBytes + mGlobalStaleBytes + mAcmeStaleBytes + cGlobalStaleBytes + cAcmeStaleBytes
	if stats.HeadsScanned != 3 {
		t.Fatalf("HeadsScanned = %d, want 3", stats.HeadsScanned)
	}
	if stats.LiveManifests != 3 {
		t.Fatalf("LiveManifests = %d, want 3", stats.LiveManifests)
	}
	if stats.LiveShards != 3 {
		t.Fatalf("LiveShards = %d, want 3", stats.LiveShards)
	}
	if stats.ReclaimedObjects != 8 {
		t.Fatalf("ReclaimedObjects = %d, want 8 (stats=%+v)", stats.ReclaimedObjects, stats)
	}
	if stats.ReclaimedBytes != wantReclaimedBytes {
		t.Fatalf("ReclaimedBytes = %d, want %d", stats.ReclaimedBytes, wantReclaimedBytes)
	}

	// Verify all live objects and unrecognized keys remain intact.
	mustKeep := append([]string{
		LatestHeadKey,
		ScopedLatestHeadKey("acme"),
		ScopedLatestHeadKey("beta"),
		ScopedCommitManifestKey("", cGlobalLive),
		ScopedCommitManifestKey("acme", cAcmeLive),
		ScopedCommitManifestKey("beta", cBetaLive),
		mGlobalLiveKey,
		mAcmeLiveKey,
		mBetaLiveKey,
		sharedTOC, sharedData,
		globalTOC, globalData,
		acmeTOC, acmeData,
	}, unrecognizedKeys...)
	for _, k := range mustKeep {
		if !store.has(k) {
			t.Errorf("expected key %q to be preserved", k)
		}
	}

	// Verify all stale unreferenced objects were swept.
	mustSweep := []string{
		cGlobalStaleKey,
		cAcmeStaleKey,
		mGlobalStaleKey,
		mAcmeStaleKey,
		staleGlobalTOC, staleGlobalData,
		staleAcmeTOC, staleAcmeData,
	}
	for _, k := range mustSweep {
		if store.has(k) {
			t.Errorf("expected stale key %q to be reclaimed", k)
		}
	}
}

func TestRunGCGraceWindowAndZeroTimestampProtection(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	grace := 24 * time.Hour
	cutoff := now.Add(-grace)
	oldTime := now.Add(-48 * time.Hour)
	store := newGCFakeObjectStore()

	// Live global head (old).
	sLive := "sha256:1001live"
	sLiveTOC, sLiveData, _ := putShardFixture(store, sLive, oldTime)
	mLive := "sha256:2001live"
	mLiveKey, _ := putManifestFixture(t, store, mLive, []string{sLive}, oldTime)
	cLive := "sha256:3001live"
	putPointerFixture(t, store, LatestHeadKey, "", cLive, mLive, oldTime)
	putPointerFixture(t, store, ScopedCommitManifestKey("", cLive), "", cLive, mLive, oldTime)

	// Recent commit pointer (within grace window) referencing an OLD manifest & shard.
	sRecent := "sha256:1002recent"
	sRecentTOC, sRecentData, _ := putShardFixture(store, sRecent, oldTime)
	mRecent := "sha256:2002recent"
	mRecentKey, _ := putManifestFixture(t, store, mRecent, []string{sRecent}, oldTime)
	cRecent := "sha256:3002recent"
	cRecentKey := ScopedCommitManifestKey("", cRecent)
	putPointerFixture(t, store, cRecentKey, "", cRecent, mRecent, now.Add(-2*time.Hour))

	// Zero-timestamp scoped commit pointer referencing an OLD manifest & shard.
	sZero := "sha256:1003zero"
	sZeroTOC, sZeroData, _ := putShardFixture(store, sZero, oldTime)
	mZero := "sha256:2003zero"
	mZeroKey, _ := putManifestFixture(t, store, mZero, []string{sZero}, oldTime)
	cZero := "sha256:3003zero"
	cZeroKey := ScopedCommitManifestKey("acme", cZero)
	putPointerFixture(t, store, cZeroKey, "acme", cZero, mZero, time.Time{})

	// Unreferenced objects protected by grace window / exact boundary / zero timestamp.
	sInFlightTOC, sInFlightData, _ := putShardFixture(store, "sha256:1004inflight", now.Add(-1*time.Hour))
	mBoundaryKey, _ := putManifestFixture(t, store, "sha256:2004boundary", nil, cutoff) // exact cutoff -> protected
	sNoTimeTOC, sNoTimeData, _ := putShardFixture(store, "sha256:1005notime", time.Time{})

	// Unreferenced objects just past cutoff -> must be swept.
	sStaleTOC, sStaleData, _ := putShardFixture(store, "sha256:1006stale", cutoff.Add(-time.Second))

	stats, err := RunGC(ctx, store, GCOptions{
		GracePeriod: grace,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if stats.RecentCommits != 2 {
		t.Fatalf("RecentCommits = %d, want 2", stats.RecentCommits)
	}
	if stats.LiveManifests != 3 {
		t.Fatalf("LiveManifests = %d, want 3", stats.LiveManifests)
	}
	if stats.SkippedGraceWindow != 5 {
		t.Fatalf("SkippedGraceWindow = %d, want 5 (stats=%+v)", stats.SkippedGraceWindow, stats)
	}
	if stats.ReclaimedObjects != 2 {
		t.Fatalf("ReclaimedObjects = %d, want 2 (stats=%+v)", stats.ReclaimedObjects, stats)
	}

	for _, keep := range []string{
		LatestHeadKey, mLiveKey, sLiveTOC, sLiveData,
		cRecentKey, mRecentKey, sRecentTOC, sRecentData,
		cZeroKey, mZeroKey, sZeroTOC, sZeroData,
		sInFlightTOC, sInFlightData, mBoundaryKey, sNoTimeTOC, sNoTimeData,
	} {
		if !store.has(keep) {
			t.Errorf("expected protected key %q to remain", keep)
		}
	}
	for _, swept := range []string{sStaleTOC, sStaleData} {
		if store.has(swept) {
			t.Errorf("expected expired unreferenced key %q to be deleted", swept)
		}
	}
}

func TestRunGCFailClosedOnUnreadableOrCorruptRoots(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	tests := []struct {
		name  string
		setup func(t *testing.T, s *gcFakeObjectStore)
	}{
		{
			name: "corrupt global latest.json",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				s.putWithTime(LatestHeadKey, []byte("{corrupt"), oldTime)
			},
		},
		{
			name: "corrupt scoped latest.json",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				s.putWithTime(ScopedLatestHeadKey("acme"), []byte("not-json"), oldTime)
			},
		},
		{
			name: "unsupported format version in latest.json",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				raw := mustMarshalJSON(t, CommitManifestPointer{
					FormatVersion: 99,
					CommitID:      "sha256:c1",
					ManifestID:    "sha256:m1",
				})
				s.putWithTime(LatestHeadKey, raw, oldTime)
			},
		},
		{
			name: "empty manifest_id in latest.json",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				raw := mustMarshalJSON(t, CommitManifestPointer{
					FormatVersion: FormatVersion,
					CommitID:      "sha256:c1",
					ManifestID:    "",
				})
				s.putWithTime(LatestHeadKey, raw, oldTime)
			},
		},
		{
			name: "unreadable global latest.json",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				putPointerFixture(t, s, LatestHeadKey, "", "sha256:c1", "sha256:m1", oldTime)
				s.getErrByKey[LatestHeadKey] = errors.New("r2 transient io error")
			},
		},
		{
			name: "missing live manifest",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				putPointerFixture(t, s, LatestHeadKey, "", "sha256:c1", "sha256:missingmanifest", oldTime)
			},
		},
		{
			name: "corrupt live manifest json",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				mID := "sha256:corruptmanifest"
				putPointerFixture(t, s, LatestHeadKey, "", "sha256:c1", mID, oldTime)
				s.putWithTime(ManifestKey(mID), []byte("{bad-manifest"), oldTime)
			},
		},
		{
			name: "live manifest with empty shard_id",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				mID := "sha256:emptyshardmanifest"
				putPointerFixture(t, s, LatestHeadKey, "", "sha256:c1", mID, oldTime)
				putManifestFixture(t, s, mID, []string{""}, oldTime)
			},
		},
		{
			name: "corrupt recent commit pointer",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				s.putWithTime(ScopedCommitManifestKey("acme", "sha256:recentbad"), []byte("{bad"), now.Add(-1*time.Hour))
			},
		},
		{
			name: "missing manifest for recent commit pointer",
			setup: func(t *testing.T, s *gcFakeObjectStore) {
				putPointerFixture(t, s, ScopedCommitManifestKey("", "sha256:recent1"), "", "sha256:recent1", "sha256:missingm", now.Add(-1*time.Hour))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newGCFakeObjectStore()
			staleTOC, staleData, _ := putShardFixture(store, "sha256:deadbeefstale", oldTime)
			tt.setup(t, store)

			stats, err := RunGC(ctx, store, GCOptions{
				GracePeriod: 24 * time.Hour,
				Now:         func() time.Time { return now },
			})
			if err == nil {
				t.Fatalf("expected fail-closed error, got nil (stats=%+v)", stats)
			}
			if store.totalDeletes() != 0 {
				t.Fatalf("expected 0 deletes on fail-closed abort, got %d", store.totalDeletes())
			}
			if !store.has(staleTOC) || !store.has(staleData) {
				t.Fatalf("expected stale objects untouched after fail-closed abort")
			}
		})
	}

	// Verify an OLD unreferenced corrupt commit pointer (> grace period) does NOT wedge GC.
	t.Run("old unreferenced corrupt commit pointer is reclaimed", func(t *testing.T) {
		store := newGCFakeObjectStore()
		corruptOldKey := ScopedCommitManifestKey("", "sha256:oldcorruptcommit")
		store.putWithTime(corruptOldKey, []byte("{corrupt"), oldTime)

		stats, err := RunGC(ctx, store, GCOptions{
			GracePeriod: 24 * time.Hour,
			Now:         func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("RunGC failed on old unreferenced corrupt commit pointer: %v", err)
		}
		if stats.ReclaimedObjects != 1 || store.has(corruptOldKey) {
			t.Fatalf("expected old corrupt commit pointer reclaimed; stats=%+v has=%v", stats, store.has(corruptOldKey))
		}
	})
}

func TestRunGCDryRunAndMaxObjectsOldestFirst(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	store := newGCFakeObjectStore()

	// Create 5 stale objects; k2 and k3 share the exact same timestamp to check key tie-break.
	k1 := ShardTOCKey("sha256:0001oldest")
	k2 := ShardTOCKey("sha256:0002tie_a")
	k3 := ShardTOCKey("sha256:0003tie_b")
	k4 := ShardTOCKey("sha256:0004newer")
	k5 := ShardTOCKey("sha256:0005newest")

	store.putWithTime(k1, []byte("1111"), now.Add(-72*time.Hour))
	store.putWithTime(k2, []byte("22222"), now.Add(-60*time.Hour))
	store.putWithTime(k3, []byte("333333"), now.Add(-60*time.Hour))
	store.putWithTime(k4, []byte("4444444"), now.Add(-48*time.Hour))
	store.putWithTime(k5, []byte("55555555"), now.Add(-36*time.Hour))

	// DryRun unlimited counts all 5 without deleting anything.
	dryStats, err := RunGC(ctx, store, GCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      true,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC dry-run: %v", err)
	}
	if !dryStats.DryRun || dryStats.ReclaimedObjects != 5 || dryStats.ReclaimedBytes != 4+5+6+7+8 {
		t.Fatalf("unexpected dry-run stats: %+v", dryStats)
	}
	if store.totalDeletes() != 0 {
		t.Fatalf("dry-run performed %d deletes, want 0", store.totalDeletes())
	}

	// Real pass capped to MaxObjects=2 must delete oldest 2 (k1, k2) deterministically.
	stats1, err := RunGC(ctx, store, GCOptions{
		GracePeriod: 24 * time.Hour,
		MaxObjects:  2,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC MaxObjects=2: %v", err)
	}
	if stats1.ReclaimedObjects != 2 || stats1.ReclaimedBytes != 4+5 {
		t.Fatalf("unexpected MaxObjects=2 stats: %+v", stats1)
	}
	if store.has(k1) || store.has(k2) {
		t.Fatalf("expected oldest two keys k1, k2 deleted")
	}
	if !store.has(k3) || !store.has(k4) || !store.has(k5) {
		t.Fatalf("expected newer keys k3, k4, k5 preserved under MaxObjects=2")
	}

	// Next pass reclaims the remaining 3.
	stats2, err := RunGC(ctx, store, GCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC second pass: %v", err)
	}
	if stats2.ReclaimedObjects != 3 || stats2.ReclaimedBytes != 6+7+8 {
		t.Fatalf("unexpected second pass stats: %+v", stats2)
	}
}

func TestRunGCDeleteBatchChunkingAndFallbacks(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	t.Run("DeleteBatch chunked to 1000 keys", func(t *testing.T) {
		store := newGCFakeObjectStore()
		// 1 live shard + 2,505 stale manifest objects.
		liveShard := "sha256:9999live"
		liveTOC, liveData, _ := putShardFixture(store, liveShard, oldTime)
		liveManifest := "sha256:8888live"
		liveManifestKey, _ := putManifestFixture(t, store, liveManifest, []string{liveShard}, oldTime)
		putPointerFixture(t, store, LatestHeadKey, "", "sha256:7777live", liveManifest, oldTime)

		const staleCount = 2505
		for i := 0; i < staleCount; i++ {
			id := fmt.Sprintf("sha256:%08xstale", i)
			store.putWithTime(ManifestKey(id), []byte(`{"format_version":1}`), oldTime)
		}

		stats, err := RunGC(ctx, store, GCOptions{
			GracePeriod: 24 * time.Hour,
			Now:         func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("RunGC chunked: %v", err)
		}
		if stats.ReclaimedObjects != staleCount {
			t.Fatalf("ReclaimedObjects = %d, want %d", stats.ReclaimedObjects, staleCount)
		}
		if len(store.deleteBatches) != 3 {
			t.Fatalf("DeleteBatch calls = %d, want 3", len(store.deleteBatches))
		}
		wantSizes := []int{1000, 1000, 505}
		for i, want := range wantSizes {
			if got := len(store.deleteBatches[i]); got != want {
				t.Fatalf("DeleteBatch[%d] len = %d, want %d", i, got, want)
			}
		}
		if len(store.singleDeletes) != 0 {
			t.Fatalf("expected 0 single Delete calls when DeleteBatch is supported, got %d", len(store.singleDeletes))
		}
		for _, keep := range []string{LatestHeadKey, liveManifestKey, liveTOC, liveData} {
			if !store.has(keep) {
				t.Fatalf("expected live key %q preserved", keep)
			}
		}
	})

	t.Run("single Delete fallback when ObjectBatchDeleter unsupported", func(t *testing.T) {
		raw := newGCFakeObjectStore()
		staleTOC, staleData, _ := putShardFixture(raw, "sha256:aaaa0001fallback", oldTime)
		store := &listerOnlyStore{inner: raw}

		stats, err := RunGC(ctx, store, GCOptions{
			GracePeriod: 24 * time.Hour,
			Now:         func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("RunGC fallback: %v", err)
		}
		if stats.ReclaimedObjects != 2 || len(raw.singleDeletes) != 2 || len(raw.deleteBatches) != 0 {
			t.Fatalf("unexpected fallback behavior: stats=%+v single=%d batches=%d", stats, len(raw.singleDeletes), len(raw.deleteBatches))
		}
		if raw.has(staleTOC) || raw.has(staleData) {
			t.Fatalf("expected stale shard deleted via single Delete fallback")
		}
	})

	t.Run("non-lister store returns cleanly without deleting", func(t *testing.T) {
		raw := newGCFakeObjectStore()
		staleTOC, staleData, _ := putShardFixture(raw, "sha256:aaaa0002nolist", oldTime)
		store := &nonListingStore{inner: raw}

		stats, err := RunGC(ctx, store, GCOptions{
			GracePeriod: 24 * time.Hour,
			Now:         func() time.Time { return now },
		})
		if err != nil {
			t.Fatalf("RunGC non-lister returned error: %v", err)
		}
		if !stats.SkippedUnsupported || stats.ReclaimedObjects != 0 || raw.totalDeletes() != 0 {
			t.Fatalf("unexpected non-lister result: stats=%+v deletes=%d", stats, raw.totalDeletes())
		}
		if !raw.has(staleTOC) || !raw.has(staleData) {
			t.Fatalf("expected no deletes on non-lister store")
		}
	})
}

func TestRunGCPointerObjectsReadsFreshHeadBypassingImmutableCache(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	raw := newGCFakeObjectStore()
	cached := &cachingListBatchStore{raw: raw}

	s1TOC, s1Data, _ := putShardFixture(raw, "sha256:1111oldshard", oldTime)
	m1Key, _ := putManifestFixture(t, raw, "sha256:1111oldmanifest", []string{"sha256:1111oldshard"}, oldTime)
	putPointerFixture(t, raw, LatestHeadKey, "", "sha256:1111oldcommit", "sha256:1111oldmanifest", oldTime)

	// Poison the immutable cache with the old latest.json pointer (as would
	// happen if latest.json were ever cached across passes).
	if rc, err := cached.Get(ctx, LatestHeadKey, 0, 0); err != nil {
		t.Fatalf("seed cache: %v", err)
	} else {
		_ = rc.Close()
	}

	// Publish a newer head directly to raw (matching Service.publishPointer).
	s2TOC, s2Data, _ := putShardFixture(raw, "sha256:2222newshard", oldTime)
	m2Key, _ := putManifestFixture(t, raw, "sha256:2222newmanifest", []string{"sha256:2222newshard"}, oldTime)
	putPointerFixture(t, raw, LatestHeadKey, "", "sha256:2222newcommit", "sha256:2222newmanifest", oldTime)

	// RunGC with PointerObjects=raw must see m2/s2 as live and reclaim m1/s1.
	stats, err := RunGC(ctx, cached, GCOptions{
		PointerObjects: raw,
		GracePeriod:    24 * time.Hour,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	if stats.ReclaimedObjects != 3 {
		t.Fatalf("ReclaimedObjects = %d, want 3 (m1 + s1.toc + s1.gidx); stats=%+v", stats.ReclaimedObjects, stats)
	}
	for _, keep := range []string{LatestHeadKey, m2Key, s2TOC, s2Data} {
		if !raw.has(keep) {
			t.Errorf("expected live key %q preserved", keep)
		}
	}
	for _, swept := range []string{m1Key, s1TOC, s1Data} {
		if raw.has(swept) {
			t.Errorf("expected superseded key %q reclaimed", swept)
		}
	}
}

type gcMemCommits struct {
	commits map[string]*corev1.Commit
}

func (m *gcMemCommits) GetCommit(_ context.Context, commitID string) (*corev1.Commit, error) {
	c, ok := m.commits[commitID]
	if !ok {
		return nil, os.ErrNotExist
	}
	return c, nil
}

func TestRunGCEndToEndWithServiceIncrementalIndexing(t *testing.T) {
	ctx := context.Background()
	store := newGCFakeObjectStore()
	trees := treestore.New(store)
	commits := &gcMemCommits{commits: make(map[string]*corev1.Commit)}

	makeCommit := func(parentID string, files map[string]string) *corev1.Commit {
		t.Helper()
		baseTree := treestore.EmptyRootID()
		var parents []string
		if parentID != "" {
			baseTree = commits.commits[parentID].RootTreeId
			parents = []string{parentID}
		}
		edits := make([]treestore.FileEdit, 0, len(files))
		for p, body := range files {
			raw := []byte(body)
			hash := objectid.RawContentHash(raw)
			if err := store.Put(ctx, objectstore.BlobKey(hash), bytes.NewReader(raw)); err != nil {
				t.Fatalf("put blob %s: %v", p, err)
			}
			edits = append(edits, treestore.FileEdit{
				Op:   "upsert",
				Path: p,
				File: &treestore.FileEntry{
					Path:        p,
					BlobID:      objectid.BlobID(raw),
					ContentHash: hash,
					Mode:        0o100644,
					Size:        int64(len(raw)),
				},
			})
		}
		rootID, err := trees.ApplyEdits(ctx, baseTree, edits)
		if err != nil {
			t.Fatalf("ApplyEdits: %v", err)
		}
		cid := objectid.CommitID(objectid.CommitObject{
			ParentIDs:  parents,
			RootTreeID: rootID,
			Author:     "gc-test",
			Message:    "gc-e2e",
			CreatedAt:  time.Now().UTC(),
		})
		c := &corev1.Commit{Id: cid, ParentIds: parents, RootTreeId: rootID}
		commits.commits[cid] = c
		return c
	}

	svc, err := NewService(ServiceConfig{
		Objects: store,
		Commits: commits,
		Trees:   trees,
		BuildOptions: BuildOptions{
			MaxFilesPerShard: 1, // Force 1 file per shard so incremental compaction reuses untouched shard!
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	c1 := makeCommit("", map[string]string{
		"/acme/a_keep.go":   "package acme\n\nfunc StableSharedSymbol() {}\n",
		"/acme/z_change.go": "package acme\n\nfunc OldVersionToken() {}\n",
	})
	ptr1, err := svc.IndexScopeCommit(ctx, "acme", c1.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c1): %v", err)
	}
	m1, err := LoadManifest(ctx, store, ptr1.ManifestID)
	if err != nil || len(m1.Shards) != 2 {
		t.Fatalf("LoadManifest(m1): err=%v shards=%d", err, len(m1.Shards))
	}

	c2 := makeCommit(c1.Id, map[string]string{
		"/acme/z_change.go": "package acme\n\nfunc NewVersionToken() {}\n",
	})
	ptr2, err := svc.IndexScopeCommit(ctx, "acme", c2.Id)
	if err != nil {
		t.Fatalf("IndexScopeCommit(c2): %v", err)
	}
	m2, err := LoadManifest(ctx, store, ptr2.ManifestID)
	if err != nil || len(m2.Shards) != 2 {
		t.Fatalf("LoadManifest(m2): err=%v shards=%d", err, len(m2.Shards))
	}
	if m1.Shards[0].ShardID != m2.Shards[0].ShardID {
		t.Fatalf("expected untouched shard 0 to be reused across commits")
	}
	if m1.Shards[1].ShardID == m2.Shards[1].ShardID {
		t.Fatalf("expected modified shard 1 to be rebuilt")
	}

	// Age all objects beyond grace period and sweep.
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	store.setAllModTimes(now.Add(-48 * time.Hour))

	stats, err := RunGC(ctx, store, GCOptions{
		GracePeriod: 24 * time.Hour,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("RunGC: %v", err)
	}
	// Expect exactly 4 objects reclaimed: c1 commit pointer + m1 manifest + old shard 1 (.toc + .gidx).
	if stats.ReclaimedObjects != 4 {
		t.Fatalf("ReclaimedObjects = %d, want 4 (stats=%+v)", stats.ReclaimedObjects, stats)
	}

	// Fresh Service instance (empty caches) must still serve queries against c2!
	svc2, err := NewService(ServiceConfig{
		Objects: store,
		Commits: commits,
		Trees:   trees,
	})
	if err != nil {
		t.Fatalf("NewService(2): %v", err)
	}
	defer svc2.Close()

	res1, used1, err := svc2.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		PathPrefixes: []string{"/acme"},
		Pattern:      "StableSharedSymbol",
		MaxResults:   10,
	})
	if err != nil || !used1 || len(res1.Matches) != 1 {
		t.Fatalf("SearchCode StableSharedSymbol after GC: used=%v err=%v res=%+v", used1, err, res1)
	}
	res2, used2, err := svc2.SearchCodeAtCommit(ctx, c2.Id, SearchCodeRequest{
		PathPrefixes: []string{"/acme"},
		Pattern:      "NewVersionToken",
		MaxResults:   10,
	})
	if err != nil || !used2 || len(res2.Matches) != 1 {
		t.Fatalf("SearchCode NewVersionToken after GC: used=%v err=%v res=%+v", used2, err, res2)
	}
}
