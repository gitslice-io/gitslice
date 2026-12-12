package memory

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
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
