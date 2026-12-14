package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestPostgresObjectGCUnitHelpers(t *testing.T) {
	t.Parallel()

	// Nil DB returns ErrInvalid cleanly.
	var nilDB *DB
	if _, err := nilDB.RunObjectGC(context.Background(), nil, storage.ObjectGCOptions{DryRun: true}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("nil DB RunObjectGC err = %v, want ErrInvalid", err)
	}

	// appendPatchsetToGCRoots extracts commit, tree, blob, content hash, and conflict references.
	var roots storage.ObjectGCRoots
	appendPatchsetToGCRoots(&roots, gcPatchsetRoot{
		ID:           "ps_1",
		BaseCommitID: "c_base",
		BaseTreeID:   "tree_base",
		ResultTreeID: "tree_result",
		FileEdits: []*corev1.FileEdit{
			{BlobId: "blob_edit", ContentHash: "sha256:edit"},
		},
		PathBases: []*corev1.PathBase{
			{BlobId: "blob_pb", ContentHash: "sha256:pb", TreeId: "tree_pb"},
		},
		Conflicts: []*corev1.PatchsetConflict{
			{BaseContentHash: "sha256:cb", LocalContentHash: "sha256:cl", RemoteContentHash: "sha256:cr"},
		},
	})
	if len(roots.CommitIDs) != 1 || roots.CommitIDs[0] != "c_base" {
		t.Fatalf("CommitIDs = %v, want [c_base]", roots.CommitIDs)
	}
	if len(roots.TreeIDs) != 3 {
		t.Fatalf("TreeIDs = %v, want 3 entries", roots.TreeIDs)
	}
	if len(roots.BlobIDs) != 2 {
		t.Fatalf("BlobIDs = %v, want 2 entries", roots.BlobIDs)
	}
	if len(roots.ContentHashes) != 5 {
		t.Fatalf("ContentHashes = %v, want 5 entries", roots.ContentHashes)
	}
}

func TestPostgresRunObjectGC_Integration(t *testing.T) {
	t.Parallel()
	ctx, store, objectStore := newPostgresTestStoreWithObjects(t)
	base := getTestRef(t, ctx, store)
	now := time.Now().UTC()
	oldTime := now.Add(-48 * time.Hour)

	liveBlobID, liveContentHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCLive = true\n")
	createDraftPatchset(t, ctx, store, base.CommitId, "/acme/payment/object_gc_live.go", liveBlobID, liveContentHash)

	inflightBlobID, inflightHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCInflight = true\n")
	oldOrphanBlobID, oldOrphanHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCOldOrphan = true\n")
	extraBlobID, extraHash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst ObjectGCExtraRoot = true\n")

	// Backdate oldOrphanBlobID and extraBlobID past the 24h grace window.
	if _, err := store.SQLDB().ExecContext(ctx, `
		update blobs set created_at = $1 where id in ($2, $3)
	`, oldTime, oldOrphanBlobID, extraBlobID); err != nil {
		t.Fatalf("backdate blobs: %v", err)
	}

	extraRoots := func(context.Context) ([]string, error) {
		return []string{extraBlobID}, nil
	}

	// Dry-run reports oldOrphanBlobID without deleting it, skips inflightBlobID.
	dryStats, err := store.RunObjectGC(ctx, objectStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      true,
		BatchSize:   10,
		ExtraRoots:  extraRoots,
	})
	if err != nil {
		t.Fatalf("dry-run RunObjectGC: %v", err)
	}
	if dryStats.ReclaimedObjects != 1 {
		t.Fatalf("dry-run ReclaimedObjects = %d, want 1 (stats=%+v)", dryStats.ReclaimedObjects, dryStats)
	}
	if dryStats.SkippedGraceWindow < 1 {
		t.Fatalf("dry-run SkippedGraceWindow = %d, want >= 1", dryStats.SkippedGraceWindow)
	}
	if _, err := objectStore.Get(ctx, objectstore.BlobKey(oldOrphanHash), 0, 0); err != nil {
		t.Fatalf("dry-run deleted old orphan object: %v", err)
	}

	// Apply deletes oldOrphanBlobID while preserving live, inflight, and extraRoot blobs.
	applyStats, err := store.RunObjectGC(ctx, objectStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      false,
		BatchSize:   10,
		ExtraRoots:  extraRoots,
	})
	if err != nil {
		t.Fatalf("apply RunObjectGC: %v", err)
	}
	if applyStats.ReclaimedObjects != 1 {
		t.Fatalf("apply ReclaimedObjects = %d, want 1 (stats=%+v)", applyStats.ReclaimedObjects, applyStats)
	}
	if _, err := store.Blobs().GetByID(ctx, oldOrphanBlobID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected oldOrphanBlobID deleted from blobs table, err=%v", err)
	}
	if _, err := objectStore.Get(ctx, objectstore.BlobKey(oldOrphanHash), 0, 0); err == nil {
		t.Fatalf("expected oldOrphanBlobID deleted from object store")
	}
	for _, keepHash := range []string{liveContentHash, inflightHash, extraHash} {
		rc, err := objectStore.Get(ctx, objectstore.BlobKey(keepHash), 0, 0)
		if err != nil {
			t.Fatalf("expected %s to remain intact, err=%v", keepHash, err)
		}
		_ = rc.Close()
	}
	if _, err := store.Blobs().GetByID(ctx, inflightBlobID); err != nil {
		t.Fatalf("expected inflight blob metadata intact, err=%v", err)
	}
}

// listingFSGCStore wraps a packed.Store + backing filesystem root to mirror
// server/workers.go:gcListerBatchDeleterStore (reads via packed, ListObjects
// and DeleteBatch against the raw filesystem root) while recording all deleted
// object-store keys.
type listingFSGCStore struct {
	objectstore.Store
	raw         *filesystem.Store
	rootDir     string
	mu          sync.Mutex
	deletedKeys []string
}

func (l *listingFSGCStore) ListObjects(_ context.Context, prefix string) ([]storage.ObjectInfo, error) {
	var out []storage.ObjectInfo
	err := filepath.WalkDir(l.rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(l.rootDir, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, storage.ObjectInfo{
			Key:          key,
			Size:         info.Size(),
			LastModified: info.ModTime().UTC(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (l *listingFSGCStore) Delete(ctx context.Context, key string) error {
	l.mu.Lock()
	l.deletedKeys = append(l.deletedKeys, key)
	l.mu.Unlock()
	return l.Store.Delete(ctx, key)
}

func (l *listingFSGCStore) DeleteBatch(ctx context.Context, keys []string) error {
	l.mu.Lock()
	l.deletedKeys = append(l.deletedKeys, keys...)
	l.mu.Unlock()
	for _, k := range keys {
		if err := l.raw.Delete(ctx, k); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func setFSFileModTime(t *testing.T, rootDir, key string, modTime time.Time) {
	t.Helper()
	p := filepath.Join(rootDir, filepath.FromSlash(key))
	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatalf("Chtimes(%s): %v", key, err)
	}
}

func TestPostgresRunObjectGC_TreesLoosePackedAndCompaction_Integration(t *testing.T) {
	t.Parallel()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)

	rootDir := t.TempDir()
	fsStore, err := filesystem.New(rootDir)
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}
	packedIdx := store.PackedObjects()
	packedStore := packed.New(fsStore, packedIdx).(*packed.Store)

	prollyOpts := treestore.Options{
		TreeFormat:         treestore.TreeFormatAuto,
		MaxFlatLeafEntries: 4,
		MinChunkEntries:    2,
		TargetChunkEntries: 3,
		MaxChunkEntries:    4,
		Uncached:           true,
	}
	ts := treestore.NewWithOptions(packedStore, prollyOpts)
	store.SetTreeStore(ts)
	if err := ts.EnsureEmptyRoot(ctx); err != nil {
		t.Fatalf("EnsureEmptyRoot: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	oldTime := now.Add(-48 * time.Hour)
	recentTime := now.Add(-1 * time.Hour)

	// 1. Build a real multi-level sharded Prolly tree for a live commit on refs/global/main,
	// staged so we can pack it alongside abandoned trees into tpk_mixed.pack.
	liveStageDir := t.TempDir()
	liveStageFS, err := filesystem.New(liveStageDir)
	if err != nil {
		t.Fatalf("liveStageFS: %v", err)
	}
	liveStageTS := treestore.NewWithOptions(liveStageFS, prollyOpts)
	liveEdits := make([]treestore.FileEdit, 0, 24)
	for i := 0; i < 20; i++ {
		p := fmt.Sprintf("/acme/payment/live_%02d.go", i)
		bID, hash := upsertTestBlobObject(t, ctx, store, fsStore, fmt.Sprintf("package payment // live %d\n", i))
		liveEdits = append(liveEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{Path: p, BlobID: bID, ContentHash: hash, Mode: 0o100644, Size: 30},
		})
	}
	liveRootID, err := liveStageTS.ApplyEdits(ctx, treestore.EmptyRootID(), liveEdits)
	if err != nil {
		t.Fatalf("ApplyEdits live: %v", err)
	}

	// Build a large set of abandoned trees for tpk_mixed.pack so live ratio < 50%.
	deadMixedDir := t.TempDir()
	deadMixedFS, err := filesystem.New(deadMixedDir)
	if err != nil {
		t.Fatalf("deadMixedFS: %v", err)
	}
	deadMixedTS := treestore.NewWithOptions(deadMixedFS, prollyOpts)
	deadMixedEdits := make([]treestore.FileEdit, 0, 90)
	for i := 0; i < 90; i++ {
		p := fmt.Sprintf("/acme/payment/dead_mixed/file_%03d_%s.go", i, strings.Repeat("z", 32))
		h := objectid.RawContentHash([]byte(fmt.Sprintf("dead-mixed-%d", i)))
		deadMixedEdits = append(deadMixedEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{Path: p, BlobID: h, ContentHash: h, Mode: 0o100644, Size: 64},
		})
	}
	deadMixedRootID, err := deadMixedTS.ApplyEdits(ctx, treestore.EmptyRootID(), deadMixedEdits)
	if err != nil {
		t.Fatalf("ApplyEdits deadMixed: %v", err)
	}

	readAllTreeFiles := func(dir string) map[string][]byte {
		out := map[string][]byte{}
		if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(dir, p)
			if err != nil {
				return err
			}
			key := filepath.ToSlash(rel)
			if !strings.HasPrefix(key, "trees/") {
				return nil
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[key] = data
			return nil
		}); err != nil {
			t.Fatalf("WalkDir(%s): %v", dir, err)
		}
		return out
	}

	liveTreeObjs := readAllTreeFiles(liveStageDir)
	deadMixedObjs := readAllTreeFiles(deadMixedDir)
	mixedPackKey := "packs/trees/tpk_mixed.pack"
	mixedPackObjs := map[string][]byte{}
	for k, v := range liveTreeObjs {
		mixedPackObjs[k] = v
	}
	deadMixedOnlyKeys := map[string]bool{}
	for k, v := range deadMixedObjs {
		if _, isLive := liveTreeObjs[k]; !isLive {
			mixedPackObjs[k] = v
			deadMixedOnlyKeys[k] = true
		}
	}
	if err := packedStore.PutPack(ctx, mixedPackKey, mixedPackObjs); err != nil {
		t.Fatalf("PutPack mixed: %v", err)
	}

	// Build 100%-dead pack (packs/trees/tpk_all_dead.pack).
	deadAllDir := t.TempDir()
	deadAllFS, err := filesystem.New(deadAllDir)
	if err != nil {
		t.Fatalf("deadAllFS: %v", err)
	}
	deadAllTS := treestore.NewWithOptions(deadAllFS, prollyOpts)
	deadAllEdits := make([]treestore.FileEdit, 0, 16)
	for i := 0; i < 16; i++ {
		p := fmt.Sprintf("/acme/payment/dead_all/f_%02d.go", i)
		h := objectid.RawContentHash([]byte(fmt.Sprintf("dead-all-%d", i)))
		deadAllEdits = append(deadAllEdits, treestore.FileEdit{
			Op:   "upsert",
			Path: p,
			File: &treestore.FileEntry{Path: p, BlobID: h, ContentHash: h, Mode: 0o100644, Size: 64},
		})
	}
	if _, err := deadAllTS.ApplyEdits(ctx, treestore.EmptyRootID(), deadAllEdits); err != nil {
		t.Fatalf("ApplyEdits deadAll: %v", err)
	}
	allDeadPackKey := "packs/trees/tpk_all_dead.pack"
	allDeadObjs := map[string][]byte{}
	for k, v := range readAllTreeFiles(deadAllDir) {
		if _, dup := mixedPackObjs[k]; !dup {
			allDeadObjs[k] = v
		}
	}
	if err := packedStore.PutPack(ctx, allDeadPackKey, allDeadObjs); err != nil {
		t.Fatalf("PutPack allDead: %v", err)
	}

	// Update refs/global/main to point to a commit whose root_tree_id is liveRootID.
	if _, err := store.SQLDB().ExecContext(ctx, `
		insert into commits (id, parent_ids, root_tree_id, author_subject_id, message, created_at, changed_paths, metadata)
		values ('c_live_tree_gc', '[]', $1, 'user_alice', 'live prolly commit', $2, '[]', '{}')
	`, liveRootID, oldTime); err != nil {
		t.Fatalf("insert live commit: %v", err)
	}
	if _, err := store.SQLDB().ExecContext(ctx, `
		update refs set commit_id = 'c_live_tree_gc' where name = $1
	`, DefaultTargetRef); err != nil {
		t.Fatalf("update ref: %v", err)
	}

	// Record an old abandoned changeset referencing deadMixedRootID.
	abandCS, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "c_live_tree_gc",
		Title:          "abandoned tree gc cs",
	})
	if err != nil {
		t.Fatalf("Create abandoned cs: %v", err)
	}
	if _, err := store.SQLDB().ExecContext(ctx, `
		insert into patchsets (
			id, changeset_id, number, base_commit_id, author_subject_id,
			file_edits, changed_paths, coverage, path_bases, read_set, write_set,
			conflicts, base_tree_id, result_tree_id, created_at
		)
		values (
			'ps_aband_trees', $1, 1, 'c_live_tree_gc', 'user_alice',
			'[]', '[]', '{}', '[]', '[]', '[]',
			'[]', $2, $2, $3
		)
	`, abandCS.Id, deadMixedRootID, oldTime); err != nil {
		t.Fatalf("insert abandoned patchset: %v", err)
	}
	if err := store.Changesets().Abandon(ctx, abandCS.Id); err != nil {
		t.Fatalf("Abandon: %v", err)
	}
	if _, err := store.SQLDB().ExecContext(ctx, `update changesets set updated_at = $1 where id = $2`, oldTime, abandCS.Id); err != nil {
		t.Fatalf("backdate abandoned cs: %v", err)
	}

	// Also record a RECENTLY abandoned changeset whose loose tree is >24h old
	// (updated_at within grace window -> CollectGCRoots MUST keep its tree live!).
	recentAbandBlobID, recentAbandBlobHash := upsertTestBlobObject(t, ctx, store, fsStore, "package payment // recent abandoned\n")
	recentAbandRootID, err := ts.ApplyEdits(ctx, treestore.EmptyRootID(), []treestore.FileEdit{{
		Op:   "upsert",
		Path: "/acme/payment/recent_aband.go",
		File: &treestore.FileEntry{
			Path:        "/acme/payment/recent_aband.go",
			BlobID:      recentAbandBlobID,
			ContentHash: recentAbandBlobHash,
			Mode:        0o100644,
			Size:        36,
		},
	}})
	if err != nil {
		t.Fatalf("ApplyEdits recentAband: %v", err)
	}
	recentAbandCS, err := store.Changesets().Create(ctx, "user_alice", &corev1.CreateChangesetRequest{
		AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
		BaseCommitId:   "c_live_tree_gc",
		Title:          "recently abandoned tree gc cs",
	})
	if err != nil {
		t.Fatalf("Create recent abandoned cs: %v", err)
	}
	if _, err := store.SQLDB().ExecContext(ctx, `
		insert into patchsets (
			id, changeset_id, number, base_commit_id, author_subject_id,
			file_edits, changed_paths, coverage, path_bases, read_set, write_set,
			conflicts, base_tree_id, result_tree_id, created_at
		)
		values (
			'ps_recent_aband_trees', $1, 1, 'c_live_tree_gc', 'user_alice',
			'[]', '[]', '{}', '[]', '[]', '[]',
			'[]', $2, $2, $3
		)
	`, recentAbandCS.Id, recentAbandRootID, oldTime); err != nil {
		t.Fatalf("insert recent abandoned patchset: %v", err)
	}
	if err := store.Changesets().Abandon(ctx, recentAbandCS.Id); err != nil {
		t.Fatalf("Abandon recent: %v", err)
	}
	if _, err := store.SQLDB().ExecContext(ctx, `update changesets set updated_at = $1 where id = $2`, recentTime, recentAbandCS.Id); err != nil {
		t.Fatalf("set recent abandoned updated_at: %v", err)
	}
	setFSFileModTime(t, rootDir, treestore.Key(recentAbandRootID), oldTime)

	// Add loose old dead tree, loose recent tree (grace), and recent packed tree (grace).
	looseDeadKey := treestore.Key("sha256:1111111111111111111111111111111111111111111111111111111111111111")
	looseRecentKey := treestore.Key("sha256:2222222222222222222222222222222222222222222222222222222222222222")
	if err := fsStore.Put(ctx, looseDeadKey, bytes.NewReader([]byte(`{"version":"gitslice.tree.v1","entries":[]}`))); err != nil {
		t.Fatalf("Put looseDead: %v", err)
	}
	if err := fsStore.Put(ctx, looseRecentKey, bytes.NewReader([]byte(`{"version":"gitslice.tree.v1","entries":[]}`))); err != nil {
		t.Fatalf("Put looseRecent: %v", err)
	}
	recentPackKey := "packs/trees/tpk_recent.pack"
	recentPackedKey := treestore.Key("sha256:3333333333333333333333333333333333333333333333333333333333333333")
	if err := packedStore.PutPack(ctx, recentPackKey, map[string][]byte{
		recentPackedKey: []byte(`{"version":"gitslice.tree.v1","entries":[]}`),
	}); err != nil {
		t.Fatalf("PutPack recent: %v", err)
	}

	// Backdate old packed_objects rows, looseDeadKey, mixedPackKey, allDeadPackKey;
	// keep recent items inside the 24h grace window.
	if _, err := store.SQLDB().ExecContext(ctx, `
		update packed_objects set created_at = $1 where pack_key in ($2, $3)
	`, oldTime, mixedPackKey, allDeadPackKey); err != nil {
		t.Fatalf("backdate packed_objects: %v", err)
	}
	if _, err := store.SQLDB().ExecContext(ctx, `
		update packed_objects set created_at = $1 where pack_key = $2
	`, recentTime, recentPackKey); err != nil {
		t.Fatalf("set recent packed_objects: %v", err)
	}
	setFSFileModTime(t, rootDir, looseDeadKey, oldTime)
	setFSFileModTime(t, rootDir, mixedPackKey, oldTime)
	setFSFileModTime(t, rootDir, allDeadPackKey, oldTime)
	setFSFileModTime(t, rootDir, looseRecentKey, recentTime)
	setFSFileModTime(t, rootDir, recentPackKey, recentTime)
	setFSFileModTime(t, rootDir, treestore.Key(treestore.EmptyRootID()), oldTime)

	gcStore := &listingFSGCStore{Store: packedStore, raw: fsStore, rootDir: rootDir}

	// 1. DryRun pass.
	dryStats, err := store.RunObjectGC(ctx, gcStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      true,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("dry-run RunObjectGC: %v", err)
	}
	wantReclaimed := int64(len(deadMixedOnlyKeys) + len(allDeadObjs) + 1)
	if dryStats.ReclaimedObjects != wantReclaimed {
		t.Fatalf("dry-run ReclaimedObjects = %d, want %d (stats=%+v)", dryStats.ReclaimedObjects, wantReclaimed, dryStats)
	}
	if dryStats.SkippedGraceWindow != 2 {
		t.Fatalf("dry-run SkippedGraceWindow = %d, want 2 (looseRecent + recentPacked)", dryStats.SkippedGraceWindow)
	}

	// 2. Apply pass.
	applyStats, err := store.RunObjectGC(ctx, gcStore, storage.ObjectGCOptions{
		GracePeriod: 24 * time.Hour,
		DryRun:      false,
		BatchSize:   25,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("apply RunObjectGC: %v", err)
	}
	if applyStats.ReclaimedObjects != dryStats.ReclaimedObjects || applyStats.ReclaimedBytes != dryStats.ReclaimedBytes {
		t.Fatalf("apply stats (%+v) != dry-run stats (%+v)", applyStats, dryStats)
	}

	// Assert ZERO wasteful Delete/DeleteBatch calls for packed-only "trees/" keys!
	for _, k := range gcStore.deletedKeys {
		if deadMixedOnlyKeys[k] {
			t.Fatalf("wasteful object-store delete for packed-only tree key %s", k)
		}
		if _, inAllDead := allDeadObjs[k]; inAllDead {
			t.Fatalf("wasteful object-store delete for packed-only tree key %s", k)
		}
	}

	// Verify looseDeadKey and allDeadPackKey are deleted; grace objects & mixedPackKey remain.
	if _, err := fsStore.Get(ctx, looseDeadKey, 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected looseDeadKey deleted, err=%v", err)
	}
	if _, err := fsStore.Get(ctx, allDeadPackKey, 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected 100%%-dead pack %s deleted, err=%v", allDeadPackKey, err)
	}
	if _, err := fsStore.Get(ctx, looseRecentKey, 0, 0); err != nil {
		t.Fatalf("expected looseRecentKey preserved, err=%v", err)
	}
	if _, ok, err := packedIdx.Lookup(ctx, recentPackedKey); err != nil || !ok {
		t.Fatalf("expected recentPackedKey preserved in packed_objects: ok=%v err=%v", ok, err)
	}
	if _, err := fsStore.Get(ctx, mixedPackKey, 0, 0); err != nil {
		t.Fatalf("expected mixedPackKey preserved until compaction, err=%v", err)
	}

	// 3. Run packed.CompactWithOptions(ctx, nil, ...) and prove mixedPackKey is
	// rewritten to a smaller pack and deleted from disk!
	compactStats, err := packedStore.CompactWithOptions(ctx, nil, packed.CompactOptions{
		MinLiveRatio: packed.DefaultCompactMinLiveRatio,
	})
	if err != nil {
		t.Fatalf("CompactWithOptions: %v", err)
	}
	if compactStats.PacksCompacted != 1 || compactStats.BytesReclaimed <= 0 {
		t.Fatalf("expected 1 compacted pack reclaiming dead bytes, got %+v", compactStats)
	}
	if _, err := fsStore.Get(ctx, mixedPackKey, 0, 0); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected old mixed pack %s deleted after compaction, err=%v", mixedPackKey, err)
	}

	// 4. Cold treestore VerifyReachable + Repository().GetFile MUST pass 100%!
	coldPacked := packed.New(fsStore, packedIdx)
	coldTS := treestore.NewUncached(coldPacked)
	rep, err := coldTS.VerifyReachable(ctx, liveRootID)
	if err != nil {
		t.Fatalf("cold VerifyReachable failed after GC + compaction: %v", err)
	}
	if rep.FileCount != 20 {
		t.Fatalf("VerifyReachable FileCount = %d, want 20", rep.FileCount)
	}
	// Verify recentAbandRootID (even though its tree file modtime is >24h old!)
	// was preserved because its abandoned changeset was updated within the grace window.
	if _, err := coldTS.VerifyReachable(ctx, recentAbandRootID); err != nil {
		t.Fatalf("cold VerifyReachable(recentAbandRootID) failed: %v", err)
	}
	store.SetTreeStore(coldTS)
	gotFile, err := store.Repository().GetFile(ctx, "c_live_tree_gc", "/acme/payment/live_19.go")
	if err != nil || gotFile == nil {
		t.Fatalf("cold GetFile after GC + compaction failed: file=%v err=%v", gotFile, err)
	}
}
