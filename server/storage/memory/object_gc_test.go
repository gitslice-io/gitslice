package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// nonListingObjectStore wraps *ObjectStore without exposing ObjectLister so we
// can test the safe fallback path when object stores do not support listing.
type nonListingObjectStore struct {
	inner *ObjectStore
}

func (n nonListingObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	return n.inner.Put(ctx, key, r)
}

func (n nonListingObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return n.inner.Get(ctx, key, offset, length)
}

func (n nonListingObjectStore) Delete(ctx context.Context, key string) error {
	return n.inner.Delete(ctx, key)
}

func putMemoryTestBlob(t *testing.T, ctx context.Context, s *Stores, content string, createdAt time.Time) (blobID, contentHash, key string) {
	t.Helper()
	data := []byte(content)
	blobID = objectid.BlobID(data)
	contentHash = objectid.RawContentHash(data)
	key = objectstore.BlobKey(contentHash)
	if err := s.Objects.Put(ctx, key, bytes.NewReader(data)); err != nil {
		t.Fatalf("Put(%s): %v", key, err)
	}
	if err := s.Blobs.Upsert(ctx, blobID, contentHash, int64(len(data)), key); err != nil {
		t.Fatalf("Upsert(%s): %v", blobID, err)
	}
	s.SetBlobCreatedAt(blobID, createdAt)
	s.SetObjectModTime(key, createdAt)
	return blobID, contentHash, key
}

func TestMemoryRunObjectGC_RootsGraceWindowDryRunApplyAndFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-2 * time.Hour)

	s := New()
	s.AddAccount("user_alice", "acme")
	slice := s.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	// 1. Live commits on refs/global/main (c1 -> c2), sharing /acme/app/shared subtree.
	sharedBlob, sharedHash, sharedKey := putMemoryTestBlob(t, ctx, s, "shared lib content", oldTime)
	c1Blob, c1Hash, c1Key := putMemoryTestBlob(t, ctx, s, "v1 file content", oldTime)
	c2Blob, c2Hash, c2Key := putMemoryTestBlob(t, ctx, s, "v2 file content", oldTime)

	s.PutCommitWithFiles("c1", []storage.FileEntry{
		{Path: "/acme/app/shared/lib.go", BlobID: sharedBlob, ContentHash: sharedHash, Mode: 0o644, Size: int64(len("shared lib content"))},
		{Path: "/acme/app/main.go", BlobID: c1Blob, ContentHash: c1Hash, Mode: 0o644, Size: int64(len("v1 file content"))},
	}, []string{"/acme/app/shared/lib.go", "/acme/app/main.go"})
	s.PutCommitWithFiles("c2", []storage.FileEntry{
		{Path: "/acme/app/shared/lib.go", BlobID: sharedBlob, ContentHash: sharedHash, Mode: 0o644, Size: int64(len("shared lib content"))},
		{Path: "/acme/app/main.go", BlobID: c2Blob, ContentHash: c2Hash, Mode: 0o644, Size: int64(len("v2 file content"))},
	}, []string{"/acme/app/main.go"})

	// 2. Detached commit pinned ONLY by a slice tag.
	tagBlob, tagHash, tagKey := putMemoryTestBlob(t, ctx, s, "tagged release code", oldTime)
	s.backend.mu.Lock()
	s.backend.commits["c_tagged"] = &corev1.Commit{
		Id:         "c_tagged",
		RootTreeId: "mem_tree_c_tagged",
		Message:    "tagged",
		CreatedAt:  oldTime.Format(time.RFC3339Nano),
	}
	s.backend.commitFiles["c_tagged"] = map[string]storage.FileEntry{
		"/acme/app/tag.txt": {Path: "/acme/app/tag.txt", BlobID: tagBlob, ContentHash: tagHash, Mode: 0o644, Size: int64(len("tagged release code"))},
	}
	s.backend.commitDirs["c_tagged"] = map[string]struct{}{"/acme": {}, "/acme/app": {}}
	s.backend.mu.Unlock()
	if _, _, err := s.Slices.CreateTag(ctx, storage.SliceTag{
		SliceID:   slice.Id,
		Name:      "v1.0.0",
		CommitID:  "c_tagged",
		CreatedBy: "user_alice",
	}); err != nil {
		t.Fatalf("CreateTag: %v", err)
	}

	// 3. Detached commit pinned ONLY by a slice release.
	relBlob, relHash, relKey := putMemoryTestBlob(t, ctx, s, "slice release artifact", oldTime)
	s.backend.mu.Lock()
	s.backend.commits["c_release"] = &corev1.Commit{
		Id:         "c_release",
		RootTreeId: "mem_tree_c_release",
		Message:    "release",
		CreatedAt:  oldTime.Format(time.RFC3339Nano),
	}
	s.backend.commitFiles["c_release"] = map[string]storage.FileEntry{
		"/acme/app/release.txt": {Path: "/acme/app/release.txt", BlobID: relBlob, ContentHash: relHash, Mode: 0o644, Size: int64(len("slice release artifact"))},
	}
	s.backend.commitDirs["c_release"] = map[string]struct{}{"/acme": {}, "/acme/app": {}}
	s.backend.mu.Unlock()
	if _, err := s.Releases.CreateRelease(ctx, storage.CreateReleaseInput{
		SliceID:         slice.Id,
		Slice:           slice.Ref,
		TagName:         "v2.0.0",
		CommitID:        "c_release",
		Title:           "v2.0.0",
		AuthorSubjectID: "user_alice",
	}); err != nil {
		t.Fatalf("CreateRelease: %v", err)
	}

	// 4. Open draft changeset patchset blob -> MUST stay live.
	draftBlob, draftHash, draftKey := putMemoryTestBlob(t, ctx, s, "open draft edit", oldTime)
	draftCS, err := s.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   "c2",
		Title:          "open draft",
	})
	if err != nil {
		t.Fatalf("Create draft: %v", err)
	}
	if _, err := s.Changesets.AddPatchset(ctx, draftCS.Id, "", &corev1.Patchset{
		BaseCommitId: "c2",
		FileEdits: []*corev1.FileEdit{
			{Path: "/acme/app/draft.go", Op: "upsert", BlobId: draftBlob, ContentHash: draftHash, Mode: 0o644},
		},
	}); err != nil {
		t.Fatalf("AddPatchset draft: %v", err)
	}

	// 5. Recently abandoned changeset (within grace window) -> MUST stay live.
	recentAbandBlob, recentAbandHash, recentAbandKey := putMemoryTestBlob(t, ctx, s, "recently abandoned", oldTime)
	recentAbandCS, err := s.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   "c2",
		Title:          "recent abandoned",
	})
	if err != nil {
		t.Fatalf("Create recent abandoned: %v", err)
	}
	if _, err := s.Changesets.AddPatchset(ctx, recentAbandCS.Id, "", &corev1.Patchset{
		BaseCommitId: "c2",
		FileEdits: []*corev1.FileEdit{
			{Path: "/acme/app/recent.go", Op: "upsert", BlobId: recentAbandBlob, ContentHash: recentAbandHash, Mode: 0o644},
		},
	}); err != nil {
		t.Fatalf("AddPatchset recent abandoned: %v", err)
	}
	if err := s.Changesets.Abandon(ctx, recentAbandCS.Id); err != nil {
		t.Fatalf("Abandon recent: %v", err)
	}
	s.SetChangesetUpdatedAt(recentAbandCS.Id, recentTime)

	// 6. Old abandoned changeset (past grace window) -> MUST be swept!
	oldAbandBlob, oldAbandHash, oldAbandKey := putMemoryTestBlob(t, ctx, s, "old abandoned garbage", oldTime)
	oldAbandCS, err := s.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   "c2",
		Title:          "old abandoned",
	})
	if err != nil {
		t.Fatalf("Create old abandoned: %v", err)
	}
	if _, err := s.Changesets.AddPatchset(ctx, oldAbandCS.Id, "", &corev1.Patchset{
		BaseCommitId: "c2",
		FileEdits: []*corev1.FileEdit{
			{Path: "/acme/app/old_aband.go", Op: "upsert", BlobId: oldAbandBlob, ContentHash: oldAbandHash, Mode: 0o644},
		},
	}); err != nil {
		t.Fatalf("AddPatchset old abandoned: %v", err)
	}
	if err := s.Changesets.Abandon(ctx, oldAbandCS.Id); err != nil {
		t.Fatalf("Abandon old: %v", err)
	}
	s.SetChangesetUpdatedAt(oldAbandCS.Id, oldTime)

	// 7. Unreferenced blob within grace window (in-flight upload) -> MUST be skipped!
	inflightBlob, _, inflightKey := putMemoryTestBlob(t, ctx, s, "inflight upload", recentTime)

	// 8. Unreferenced blob protected ONLY by ExtraRoots -> MUST stay live!
	extraBlob, _, extraKey := putMemoryTestBlob(t, ctx, s, "build cache artifact", oldTime)

	// 9. Loose unreferenced blob in ObjectStore (no metadata row, older than grace) -> swept when ObjectLister is supported!
	looseKey := objectstore.BlobKey("sha256:looseorphan999")
	s.PutObject(looseKey, []byte("loose orphan payload"))
	s.SetObjectModTime(looseKey, oldTime)

	extraRoots := func(context.Context) ([]string, error) {
		return []string{extraBlob}, nil
	}

	// Dry-run with non-listing store: should find ONLY metadata-tracked oldAbandBlob (not looseKey).
	nonListStats, err := s.RunObjectGC(ctx, nonListingObjectStore{inner: s.Objects}, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      true,
		ExtraRoots:  extraRoots,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("non-listing dry-run RunObjectGC: %v", err)
	}
	if nonListStats.ReclaimedObjects != 1 || nonListStats.ReclaimedBytes != int64(len("old abandoned garbage")) {
		t.Fatalf("non-listing dry-run = %+v, want 1 object (%d bytes)", nonListStats, len("old abandoned garbage"))
	}
	if nonListStats.SkippedGraceWindow != 1 {
		t.Fatalf("non-listing SkippedGraceWindow = %d, want 1", nonListStats.SkippedGraceWindow)
	}

	// Apply with default listing ObjectStore: should sweep BOTH oldAbandBlob AND looseKey.
	applyStats, err := s.RunObjectGC(ctx, s.Objects, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      false,
		BatchSize:   1,
		ExtraRoots:  extraRoots,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("apply RunObjectGC: %v", err)
	}
	wantBytes := int64(len("old abandoned garbage") + len("loose orphan payload"))
	if applyStats.ReclaimedObjects != 2 || applyStats.ReclaimedBytes != wantBytes {
		t.Fatalf("apply stats = %+v, want 2 objects (%d bytes)", applyStats, wantBytes)
	}
	if applyStats.SkippedGraceWindow != 1 {
		t.Fatalf("apply SkippedGraceWindow = %d, want 1", applyStats.SkippedGraceWindow)
	}

	// Verify dead blobs are gone from both object store and blob metadata.
	if _, err := s.Objects.Get(ctx, oldAbandKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected oldAbandKey deleted, err=%v", err)
	}
	if _, err := s.Objects.Get(ctx, looseKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected looseKey deleted, err=%v", err)
	}
	if _, err := s.Blobs.GetByID(ctx, oldAbandBlob); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected oldAbandBlob metadata deleted, err=%v", err)
	}

	// Verify every live & grace-window blob remains readable!
	for _, keepKey := range []string{sharedKey, c1Key, c2Key, tagKey, relKey, draftKey, recentAbandKey, inflightKey, extraKey} {
		if _, err := s.Objects.Get(ctx, keepKey, 0, 0); err != nil {
			t.Fatalf("expected %s to remain readable, err=%v", keepKey, err)
		}
	}
	if _, err := s.Blobs.GetByID(ctx, inflightBlob); err != nil {
		t.Fatalf("expected inflightBlob metadata preserved, err=%v", err)
	}
}

type testMemPackedEntry struct {
	loc       packed.Location
	createdAt time.Time
}

// testMemPackedObjectStore implements packed.Index, packed.BatchIndex,
// packed.CompactIndex, storage.PagedPackedTreeGCSource, and
// storage.PackedPackGCSource for end-to-end memory GC + compaction tests
// without leaking core/objectstore/packed into package memory's non-test imports.
type testMemPackedObjectStore struct {
	mu      sync.Mutex
	entries map[string]testMemPackedEntry
}

func newTestMemPackedObjectStore() *testMemPackedObjectStore {
	return &testMemPackedObjectStore{entries: map[string]testMemPackedEntry{}}
}

func (p *testMemPackedObjectStore) SetPackCreatedAt(packKey string, createdAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ts := createdAt.UTC()
	for k, e := range p.entries {
		if e.loc.PackKey == packKey {
			e.createdAt = ts
			p.entries[k] = e
		}
	}
}

func (p *testMemPackedObjectStore) Lookup(_ context.Context, objectKey string) (packed.Location, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.entries[objectKey]
	if !ok {
		return packed.Location{}, false, nil
	}
	return e.loc, true, nil
}

func (p *testMemPackedObjectStore) LookupBatch(_ context.Context, keys []string) (map[string]packed.Location, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]packed.Location, len(keys))
	for _, k := range keys {
		if e, ok := p.entries[k]; ok {
			out[k] = e.loc
		}
	}
	return out, nil
}

func (p *testMemPackedObjectStore) RecordPack(_ context.Context, packKey string, entries []packed.IndexedEntry) error {
	now := time.Now().UTC()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range entries {
		if _, exists := p.entries[e.ObjectKey]; exists {
			continue
		}
		p.entries[e.ObjectKey] = testMemPackedEntry{
			loc: packed.Location{
				PackKey:   packKey,
				Offset:    e.Offset,
				Length:    e.Length,
				Codec:     e.Codec,
				RawLength: e.RawLength,
			},
			createdAt: now,
		}
	}
	return nil
}

func (p *testMemPackedObjectStore) DeleteKey(_ context.Context, objectKey string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.entries, objectKey)
	return nil
}

func (p *testMemPackedObjectStore) ListPacks(_ context.Context) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := map[string]struct{}{}
	for _, e := range p.entries {
		seen[e.loc.PackKey] = struct{}{}
	}
	out := make([]string, 0, len(seen))
	for pk := range seen {
		out = append(out, pk)
	}
	sort.Strings(out)
	return out, nil
}

func (p *testMemPackedObjectStore) ListPackEntries(_ context.Context, packKey string) ([]packed.IndexedEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []packed.IndexedEntry
	for k, e := range p.entries {
		if e.loc.PackKey == packKey {
			out = append(out, packed.IndexedEntry{
				ObjectKey: k,
				Offset:    e.loc.Offset,
				Length:    e.loc.Length,
				Codec:     e.loc.Codec,
				RawLength: e.loc.RawLength,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ObjectKey < out[j].ObjectKey })
	return out, nil
}

func (p *testMemPackedObjectStore) ReplacePack(_ context.Context, oldPackKey, newPackKey string, entries []packed.IndexedEntry) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range entries {
		existing, ok := p.entries[e.ObjectKey]
		if !ok {
			continue
		}
		if oldPackKey != "" && existing.loc.PackKey != oldPackKey {
			continue
		}
		existing.loc = packed.Location{
			PackKey:   newPackKey,
			Offset:    e.Offset,
			Length:    e.Length,
			Codec:     e.Codec,
			RawLength: e.RawLength,
		}
		p.entries[e.ObjectKey] = existing
	}
	if oldPackKey != "" && oldPackKey != newPackKey {
		for k, e := range p.entries {
			if e.loc.PackKey == oldPackKey {
				delete(p.entries, k)
			}
		}
	}
	return nil
}

func (p *testMemPackedObjectStore) ListGCPackedTreeCandidatesPage(_ context.Context, afterObjectKey string, limit int) ([]storage.PackedTreeGCCandidate, error) {
	if limit <= 0 {
		limit = storage.DefaultObjectGCCandidatePageSize
	}
	p.mu.Lock()
	var out []storage.PackedTreeGCCandidate
	for k, e := range p.entries {
		if !strings.HasPrefix(k, "trees/") || k <= afterObjectKey {
			continue
		}
		size := e.loc.Length
		if size <= 0 {
			size = e.loc.RawLength
		}
		out = append(out, storage.PackedTreeGCCandidate{
			ObjectKey: k,
			PackKey:   e.loc.PackKey,
			Size:      size,
			CreatedAt: e.createdAt.UTC(),
		})
	}
	p.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ObjectKey < out[j].ObjectKey })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (p *testMemPackedObjectStore) DeleteGCPackedTreeKeys(_ context.Context, objectKeys []string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range objectKeys {
		delete(p.entries, k)
	}
	return nil
}

func (p *testMemPackedObjectStore) FilterUnreferencedPackKeys(_ context.Context, packKeys []string) ([]string, error) {
	p.mu.Lock()
	referenced := map[string]struct{}{}
	for _, e := range p.entries {
		referenced[e.loc.PackKey] = struct{}{}
	}
	p.mu.Unlock()
	seen := map[string]struct{}{}
	var unref []string
	for _, pk := range packKeys {
		if _, dup := seen[pk]; dup {
			continue
		}
		seen[pk] = struct{}{}
		if _, ok := referenced[pk]; !ok {
			unref = append(unref, pk)
		}
	}
	sort.Strings(unref)
	return unref, nil
}

// recordingGCObjectStore mirrors server/workers.go:gcListerBatchDeleterStore:
// reads resolve through packedStore (packed -> raw), while ListObjects and
// DeleteBatch operate on raw and record every deleted key for assertions.
type recordingGCObjectStore struct {
	objectstore.Store
	raw         *ObjectStore
	mu          sync.Mutex
	deletedKeys []string
}

func (r *recordingGCObjectStore) ListObjects(ctx context.Context, prefix string) ([]storage.ObjectInfo, error) {
	return r.raw.ListObjects(ctx, prefix)
}

func (r *recordingGCObjectStore) Delete(ctx context.Context, key string) error {
	r.mu.Lock()
	r.deletedKeys = append(r.deletedKeys, key)
	r.mu.Unlock()
	return r.Store.Delete(ctx, key)
}

func (r *recordingGCObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	r.mu.Lock()
	r.deletedKeys = append(r.deletedKeys, keys...)
	r.mu.Unlock()
	return r.raw.DeleteBatch(ctx, keys)
}

func TestMemoryRunObjectGC_AbandonedPatchsetsLooseAndPackedTreesAndCompaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-2 * time.Hour)

	s := New()
	s.AddAccount("user_alice", "acme")
	slice := s.PutSlice(&corev1.SliceRef{Account: "acme", Slice: "app"}, []string{"/acme/app"}, "private")

	packedIdx := newTestMemPackedObjectStore()
	s.SetPackedTreeGCSource(packedIdx)
	packedStore := packed.New(s.Objects, packedIdx).(*packed.Store)

	// Build real treestore nodes (with small Prolly thresholds so live trees
	// include real multi-level v2 internal & leaf chunks!).
	prollyOpts := treestore.Options{
		TreeFormat:         treestore.TreeFormatAuto,
		MaxFlatLeafEntries: 4,
		MinChunkEntries:    2,
		TargetChunkEntries: 3,
		MaxChunkEntries:    4,
		Uncached:           true,
	}

	// Capture trees into a staging map so we can pack live + dead trees into a
	// shared pack (tpk_mixed.pack) and dead-only trees into tpk_all_dead.pack.
	liveStage := New()
	liveTS := treestore.NewWithOptions(liveStage.Objects, prollyOpts)
	liveEdits := make([]treestore.FileEdit, 0, 24)
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("/acme/app/mod_%02d.go", i)
		bID, h, _ := putMemoryTestBlob(t, ctx, s, fmt.Sprintf("package app // live %d", i), oldTime)
		liveEdits = append(liveEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{Path: p, BlobID: bID, ContentHash: h, Mode: 0o100644, Size: 24},
		})
	}
	liveRootID, err := liveTS.ApplyEdits(ctx, treestore.EmptyRootID(), liveEdits)
	if err != nil {
		t.Fatalf("ApplyEdits live: %v", err)
	}

	// Pin live commit on refs/global/main with the real treestore root ID.
	s.backend.mu.Lock()
	s.backend.commits["c_live"] = &corev1.Commit{
		Id:         "c_live",
		RootTreeId: liveRootID,
		Message:    "live prolly commit",
		CreatedAt:  oldTime.Format(time.RFC3339Nano),
	}
	s.backend.refs["refs/global/main"] = &corev1.Ref{Name: "refs/global/main", CommitId: "c_live"}
	s.backend.mu.Unlock()

	// Build dead packed trees for mixed pack (big enough that live ratio < 50%
	// so packed.CompactWithOptions MUST compact tpk_mixed.pack!).
	deadMixedStage := New()
	deadMixedTS := treestore.NewWithOptions(deadMixedStage.Objects, prollyOpts)
	deadMixedEdits := make([]treestore.FileEdit, 0, 80)
	for i := 0; i < 80; i++ {
		p := fmt.Sprintf("/acme/app/abandoned_mixed/f_%03d_%s.go", i, strings.Repeat("x", 32))
		h := objectid.RawContentHash([]byte(fmt.Sprintf("dead-mixed-%d", i)))
		deadMixedEdits = append(deadMixedEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{Path: p, BlobID: h, ContentHash: h, Mode: 0o100644, Size: 100},
		})
	}
	deadMixedRootID, err := deadMixedTS.ApplyEdits(ctx, treestore.EmptyRootID(), deadMixedEdits)
	if err != nil {
		t.Fatalf("ApplyEdits deadMixed: %v", err)
	}

	mixedPackKey := "packs/trees/tpk_mixed.pack"
	mixedPackMap := map[string][]byte{}
	liveTreeKeys := map[string]bool{}
	liveStage.backend.mu.Lock()
	for k, v := range liveStage.backend.objects {
		mixedPackMap[k] = append([]byte(nil), v...)
		liveTreeKeys[k] = true
	}
	liveStage.backend.mu.Unlock()
	deadMixedTreeKeys := map[string]bool{}
	deadMixedStage.backend.mu.Lock()
	for k, v := range deadMixedStage.backend.objects {
		if !liveTreeKeys[k] {
			mixedPackMap[k] = append([]byte(nil), v...)
			deadMixedTreeKeys[k] = true
		}
	}
	deadMixedStage.backend.mu.Unlock()
	if err := packedStore.PutPack(ctx, mixedPackKey, mixedPackMap); err != nil {
		t.Fatalf("PutPack mixed: %v", err)
	}
	packedIdx.SetPackCreatedAt(mixedPackKey, oldTime)
	s.SetObjectModTime(mixedPackKey, oldTime)

	// Build 100%-dead pack (packs/trees/tpk_all_dead.pack).
	deadOnlyStage := New()
	deadOnlyTS := treestore.NewWithOptions(deadOnlyStage.Objects, prollyOpts)
	deadOnlyEdits := make([]treestore.FileEdit, 0, 16)
	for i := 0; i < 16; i++ {
		p := fmt.Sprintf("/acme/app/abandoned_only/g_%02d.go", i)
		h := objectid.RawContentHash([]byte(fmt.Sprintf("dead-only-%d", i)))
		deadOnlyEdits = append(deadOnlyEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{Path: p, BlobID: h, ContentHash: h, Mode: 0o100644, Size: 50},
		})
	}
	deadOnlyRootID, err := deadOnlyTS.ApplyEdits(ctx, treestore.EmptyRootID(), deadOnlyEdits)
	if err != nil {
		t.Fatalf("ApplyEdits deadOnly: %v", err)
	}
	allDeadPackKey := "packs/trees/tpk_all_dead.pack"
	allDeadPackMap := map[string][]byte{}
	deadOnlyStage.backend.mu.Lock()
	for k, v := range deadOnlyStage.backend.objects {
		if !liveTreeKeys[k] && !deadMixedTreeKeys[k] {
			allDeadPackMap[k] = append([]byte(nil), v...)
		}
	}
	deadOnlyStage.backend.mu.Unlock()
	if err := packedStore.PutPack(ctx, allDeadPackKey, allDeadPackMap); err != nil {
		t.Fatalf("PutPack allDead: %v", err)
	}
	packedIdx.SetPackCreatedAt(allDeadPackKey, oldTime)
	s.SetObjectModTime(allDeadPackKey, oldTime)

	// Record an old abandoned changeset referencing deadMixedRootID & deadOnlyRootID.
	oldAbandCS, err := s.Changesets.Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: slice.Ref,
		BaseCommitId:   "c_live",
		Title:          "abandoned packed patchset",
	})
	if err != nil {
		t.Fatalf("Create abandoned cs: %v", err)
	}
	s.backend.mu.Lock()
	s.backend.changesets[oldAbandCS.Id].Patchsets = append(s.backend.changesets[oldAbandCS.Id].Patchsets, &corev1.Patchset{
		Id:           "ps_old_aband",
		ChangesetId:  oldAbandCS.Id,
		BaseCommitId: "c_live",
		BaseTreeId:   deadMixedRootID,
		ResultTreeId: deadOnlyRootID,
	})
	s.backend.mu.Unlock()
	if err := s.Changesets.Abandon(ctx, oldAbandCS.Id); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	s.SetChangesetUpdatedAt(oldAbandCS.Id, oldTime)

	// Also add an old abandoned loose tree AND a recent grace-window loose tree
	// AND a recent grace-window packed tree!
	looseDeadKey := treestore.Key("sha256:9999999999999999999999999999999999999999999999999999999999999999")
	looseRecentKey := treestore.Key("sha256:8888888888888888888888888888888888888888888888888888888888888888")
	s.PutObject(looseDeadKey, []byte(`{"version":"gitslice.tree.v1","entries":[]}`))
	s.SetObjectModTime(looseDeadKey, oldTime)
	s.PutObject(looseRecentKey, []byte(`{"version":"gitslice.tree.v1","entries":[]}`))
	s.SetObjectModTime(looseRecentKey, recentTime)

	recentPackKey := "packs/trees/tpk_recent.pack"
	recentPackedTreeKey := treestore.Key("sha256:7777777777777777777777777777777777777777777777777777777777777777")
	if err := packedStore.PutPack(ctx, recentPackKey, map[string][]byte{
		recentPackedTreeKey: []byte(`{"version":"gitslice.tree.v1","entries":[]}`),
	}); err != nil {
		t.Fatalf("PutPack recent: %v", err)
	}
	packedIdx.SetPackCreatedAt(recentPackKey, recentTime)
	s.SetObjectModTime(recentPackKey, recentTime)

	gcStore := &recordingGCObjectStore{Store: packedStore, raw: s.Objects}

	// 1. DryRun.
	dryStats, err := s.RunObjectGC(ctx, gcStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      true,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("dry-run RunObjectGC: %v", err)
	}
	wantReclaimed := int64(len(deadMixedTreeKeys) + len(allDeadPackMap) + 1) // dead mixed + allDead + looseDead
	if dryStats.ReclaimedObjects != wantReclaimed {
		t.Fatalf("dry-run ReclaimedObjects = %d, want %d (stats=%+v)", dryStats.ReclaimedObjects, wantReclaimed, dryStats)
	}
	if dryStats.SkippedGraceWindow != 2 {
		t.Fatalf("dry-run SkippedGraceWindow = %d, want 2 (looseRecent + recentPacked)", dryStats.SkippedGraceWindow)
	}

	// 2. Apply RunObjectGC.
	applyStats, err := s.RunObjectGC(ctx, gcStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      false,
		BatchSize:   16,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("apply RunObjectGC: %v", err)
	}
	if applyStats.ReclaimedObjects != dryStats.ReclaimedObjects || applyStats.ReclaimedBytes != dryStats.ReclaimedBytes {
		t.Fatalf("apply stats (%+v) != dry-run stats (%+v)", applyStats, dryStats)
	}

	// Verify ZERO wasteful Delete/DeleteBatch calls for packed-only tree keys!
	for _, k := range gcStore.deletedKeys {
		if deadMixedTreeKeys[k] {
			t.Fatalf("wasteful object-store delete for packed-only tree %s", k)
		}
		if _, inAllDead := allDeadPackMap[k]; inAllDead {
			t.Fatalf("wasteful object-store delete for packed-only tree %s", k)
		}
	}

	// Verify looseDeadKey deleted, looseRecentKey & recentPackedTreeKey preserved,
	// allDeadPackKey deleted, mixedPackKey preserved until compaction!
	if _, err := s.Objects.Get(ctx, looseDeadKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected looseDeadKey deleted, err=%v", err)
	}
	if _, err := s.Objects.Get(ctx, looseRecentKey, 0, 0); err != nil {
		t.Fatalf("expected looseRecentKey preserved, err=%v", err)
	}
	if _, ok, err := packedIdx.Lookup(ctx, recentPackedTreeKey); err != nil || !ok {
		t.Fatalf("expected recentPackedTreeKey preserved in packed index: ok=%v err=%v", ok, err)
	}
	if _, err := s.Objects.Get(ctx, allDeadPackKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected 100%%-dead pack %s deleted, err=%v", allDeadPackKey, err)
	}
	if _, err := s.Objects.Get(ctx, mixedPackKey, 0, 0); err != nil {
		t.Fatalf("expected mixed pack %s preserved before compaction, err=%v", mixedPackKey, err)
	}

	// 3. Run packed.CompactWithOptions(ctx, nil, ...) and verify tpk_mixed.pack
	// is compacted & deleted, reclaiming dead bytes while preserving all live
	// flat and multi-level Prolly tree nodes!
	compactStats, err := packedStore.CompactWithOptions(ctx, nil, packed.CompactOptions{
		MinLiveRatio: packed.DefaultCompactMinLiveRatio,
	})
	if err != nil {
		t.Fatalf("CompactWithOptions: %v", err)
	}
	if compactStats.PacksCompacted != 1 || compactStats.BytesReclaimed <= 0 {
		t.Fatalf("expected 1 compacted pack with reclaimed bytes, got %+v", compactStats)
	}
	if _, err := s.Objects.Get(ctx, mixedPackKey, 0, 0); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("expected old mixed pack %s deleted after compaction, err=%v", mixedPackKey, err)
	}

	// Cold treestore VerifyReachable MUST pass 100% after GC + compaction!
	coldPacked := packed.New(s.Objects, packedIdx)
	coldTS := treestore.NewUncached(coldPacked)
	rep, err := coldTS.VerifyReachable(ctx, liveRootID)
	if err != nil {
		t.Fatalf("cold VerifyReachable after GC + compaction failed: %v", err)
	}
	if rep.FileCount != 20 {
		t.Fatalf("VerifyReachable FileCount = %d, want 20", rep.FileCount)
	}
}
