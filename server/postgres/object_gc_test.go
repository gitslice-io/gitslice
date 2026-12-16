package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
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

type fakeGCChangesetRow struct {
	id           string
	status       string
	baseCommitID string
	commitID     string
	updatedAt    time.Time
}

type fakeGCPatchsetRow struct {
	id               string
	changesetID      string
	baseCommitID     string
	payloadObjectKey string
}

type fakeGCCommitRow struct {
	id         string
	parentJSON []byte
	rootTreeID string
}

type fakeObjectGCSQLState struct {
	mu               sync.Mutex
	changesets       []fakeGCChangesetRow
	patchsets        []fakeGCPatchsetRow
	commits          map[string]fakeGCCommitRow
	blobs            []storage.ObjectGCCandidate
	readQueryCount   atomic.Int64
	primaryQueries   atomic.Int64
	commitBatchCalls atomic.Int64
	blobPageCalls    atomic.Int64
	recordedQueries  []string
}

type fakeObjectGCConnector struct {
	state  *fakeObjectGCSQLState
	isRead bool
}

func (c *fakeObjectGCConnector) Connect(context.Context) (driver.Conn, error) {
	return &fakeObjectGCConn{state: c.state, isRead: c.isRead}, nil
}

func (c *fakeObjectGCConnector) Driver() driver.Driver { return nil }

type fakeObjectGCConn struct {
	state  *fakeObjectGCSQLState
	isRead bool
}

func (c *fakeObjectGCConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *fakeObjectGCConn) Close() error                        { return nil }
func (c *fakeObjectGCConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }

func (c *fakeObjectGCConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.isRead {
		c.state.readQueryCount.Add(1)
	} else {
		c.state.primaryQueries.Add(1)
	}
	norm := strings.ToLower(strings.Join(strings.Fields(query), " "))
	c.state.mu.Lock()
	c.state.recordedQueries = append(c.state.recordedQueries, norm)
	c.state.mu.Unlock()

	switch {
	case strings.Contains(norm, "from refs"),
		strings.Contains(norm, "from slice_tags"),
		strings.Contains(norm, "from releases"),
		strings.Contains(norm, "from release_assets"):
		return &fakeRows{cols: []string{"col"}}, nil
	case strings.Contains(norm, "pending_publish"):
		if strings.Contains(norm, "from patchsets p") {
			return &fakeRows{cols: []string{"id", "changeset_id", "base_commit_id", "file_edits", "path_bases", "conflicts", "base_tree_id", "result_tree_id", "payload_object_key"}}, nil
		}
		return &fakeRows{cols: []string{"base_ref_commit_id", "commit_id"}}, nil
	case strings.Contains(norm, "from changesets") && !strings.Contains(norm, "from patchsets"):
		cutoff := args[0].Value.(time.Time)
		var data [][]driver.Value
		for _, cs := range c.state.changesets {
			if matchesChangesetGCFilter(cs, cutoff) {
				data = append(data, []driver.Value{cs.id, cs.baseCommitID, cs.commitID})
			}
		}
		return &fakeRows{cols: []string{"id", "base_commit_id", "commit_id"}, data: data}, nil
	case strings.Contains(norm, "from patchsets p join changesets c"):
		cutoff := args[0].Value.(time.Time)
		csByID := make(map[string]fakeGCChangesetRow, len(c.state.changesets))
		for _, cs := range c.state.changesets {
			csByID[cs.id] = cs
		}
		var data [][]driver.Value
		for _, ps := range c.state.patchsets {
			cs, ok := csByID[ps.changesetID]
			if !ok || !matchesChangesetGCFilter(cs, cutoff) {
				continue
			}
			data = append(data, []driver.Value{
				ps.id, ps.changesetID, ps.baseCommitID,
				[]byte("[]"), []byte("[]"), []byte("[]"),
				"", "", ps.payloadObjectKey,
			})
		}
		return &fakeRows{cols: []string{"id", "changeset_id", "base_commit_id", "file_edits", "path_bases", "conflicts", "base_tree_id", "result_tree_id", "payload_object_key"}, data: data}, nil
	case strings.Contains(norm, "from commits where id in"):
		c.state.commitBatchCalls.Add(1)
		var data [][]driver.Value
		for _, arg := range args {
			id := arg.Value.(string)
			if row, ok := c.state.commits[id]; ok {
				data = append(data, []driver.Value{row.id, row.parentJSON, row.rootTreeID})
			}
		}
		return &fakeRows{cols: []string{"id", "parent_ids", "root_tree_id"}, data: data}, nil
	case strings.Contains(norm, "from blobs where id >"):
		c.state.blobPageCalls.Add(1)
		cursor := args[0].Value.(string)
		limit := int(args[1].Value.(int64))
		sorted := append([]storage.ObjectGCCandidate(nil), c.state.blobs...)
		sort.Slice(sorted, func(i, j int) bool { return sorted[i].BlobID < sorted[j].BlobID })
		var data [][]driver.Value
		for _, b := range sorted {
			if b.BlobID <= cursor {
				continue
			}
			data = append(data, []driver.Value{b.BlobID, b.ContentHash, b.Size, b.StorageLocation, b.CreatedAt})
			if len(data) >= limit {
				break
			}
		}
		return &fakeRows{cols: []string{"id", "content_hash", "size", "storage_location", "created_at"}, data: data}, nil
	default:
		return nil, fmt.Errorf("unexpected query: %s", norm)
	}
}

func matchesChangesetGCFilter(cs fakeGCChangesetRow, cutoff time.Time) bool {
	st := strings.ToLower(cs.status)
	switch st {
	case "submitted":
		return strings.TrimSpace(cs.commitID) == ""
	case "abandoned", "discarded", "terminal_discarded", "terminal-discarded", "rejected", "closed", "cancelled", "canceled":
		return !cs.updatedAt.Before(cutoff)
	default:
		return true
	}
}

type concurrencyTrackingObjectStore struct {
	base    objectstore.Store
	delay   time.Duration
	mu      sync.Mutex
	reads   map[string]int
	current int32
	peak    int32
}

func (s *concurrencyTrackingObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.base.Put(ctx, key, r)
}

func (s *concurrencyTrackingObjectStore) Delete(ctx context.Context, key string) error {
	return s.base.Delete(ctx, key)
}

func (s *concurrencyTrackingObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	cur := atomic.AddInt32(&s.current, 1)
	for {
		prev := atomic.LoadInt32(&s.peak)
		if cur <= prev || atomic.CompareAndSwapInt32(&s.peak, prev, cur) {
			break
		}
	}
	defer atomic.AddInt32(&s.current, -1)

	if s.delay > 0 {
		time.Sleep(s.delay)
	}
	s.mu.Lock()
	s.reads[key]++
	s.mu.Unlock()
	return s.base.Get(ctx, key, offset, length)
}

func TestObjectGC_SubmittedExclusionConcurrentHydrationAndBatchStore_Unit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour)

	fsStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	trackedObjs := &concurrencyTrackingObjectStore{
		base:  fsStore,
		delay: 5 * time.Millisecond,
		reads: map[string]int{},
	}

	state := &fakeObjectGCSQLState{
		commits: map[string]fakeGCCommitRow{},
	}

	padPath := "/" + strings.Repeat("p/", 2500) + "file.go"

	// 1. Landed 'submitted' changeset WITH commit_id -> offloaded patchset MUST NOT be read!
	submittedKey, _, _, err := storage.WriteArchivedPatchsetPayload(ctx, fsStore, "ps_submitted", storage.ArchivedPatchsetPayload{
		FileEdits: []*corev1.FileEdit{{Path: padPath, BlobId: "blob_submitted_superseded", ContentHash: "sha256:subdead"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	state.changesets = append(state.changesets, fakeGCChangesetRow{
		id:           "cs_submitted_landed",
		status:       "submitted",
		baseCommitID: "c_old",
		commitID:     "c_landed",
		updatedAt:    now, // even if recent, landed submitted patchsets must not be hydrated!
	})
	state.patchsets = append(state.patchsets, fakeGCPatchsetRow{
		id:               "ps_submitted",
		changesetID:      "cs_submitted_landed",
		baseCommitID:     "c_old",
		payloadObjectKey: submittedKey,
	})

	// 2. Edge-case 'submitted' changeset with EMPTY commit_id -> MUST be hydrated!
	edgeKey, _, _, err := storage.WriteArchivedPatchsetPayload(ctx, fsStore, "ps_submitted_empty", storage.ArchivedPatchsetPayload{
		FileEdits: []*corev1.FileEdit{{Path: padPath, BlobId: "blob_submitted_edge", ContentHash: "sha256:subedge"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	state.changesets = append(state.changesets, fakeGCChangesetRow{
		id:           "cs_submitted_empty_commit",
		status:       "submitted",
		baseCommitID: "c_base",
		commitID:     "",
		updatedAt:    now.Add(-48 * time.Hour),
	})
	state.patchsets = append(state.patchsets, fakeGCPatchsetRow{
		id:               "ps_submitted_empty",
		changesetID:      "cs_submitted_empty_commit",
		baseCommitID:     "c_base",
		payloadObjectKey: edgeKey,
	})

	// 3. 20 active draft changesets with offloaded patchsets -> hydrated concurrently with limit 16!
	for i := 0; i < 20; i++ {
		psID := fmt.Sprintf("ps_draft_%02d", i)
		csID := fmt.Sprintf("cs_draft_%02d", i)
		blobID := fmt.Sprintf("blob_draft_%02d", i)
		k, _, _, err := storage.WriteArchivedPatchsetPayload(ctx, fsStore, psID, storage.ArchivedPatchsetPayload{
			FileEdits: []*corev1.FileEdit{{Path: padPath, BlobId: blobID, ContentHash: fmt.Sprintf("sha256:draft%02d", i)}},
		})
		if err != nil {
			t.Fatal(err)
		}
		state.changesets = append(state.changesets, fakeGCChangesetRow{
			id:           csID,
			status:       "draft",
			baseCommitID: "c_base",
			updatedAt:    now.Add(-72 * time.Hour),
		})
		state.patchsets = append(state.patchsets, fakeGCPatchsetRow{
			id:               psID,
			changesetID:      csID,
			baseCommitID:     "c_base",
			payloadObjectKey: k,
		})
	}

	// 4. Populate 1,250 commits for GetGCCommits chunking test (1000 + 250).
	commitIDs := make([]string, 0, 1250)
	for i := 0; i < 1250; i++ {
		id := fmt.Sprintf("commit_%04d", i)
		commitIDs = append(commitIDs, id)
		state.commits[id] = fakeGCCommitRow{
			id:         id,
			parentJSON: []byte(`["parent_0"]`),
			rootTreeID: fmt.Sprintf("tree_%04d", i),
		}
	}

	// 5. Populate 7 blobs for ListGCBlobCandidatesPage keyset pagination (pageSize=3 -> 3 pages: 3, 3, 1).
	for i := 0; i < 7; i++ {
		state.blobs = append(state.blobs, storage.ObjectGCCandidate{
			BlobID:          fmt.Sprintf("blob_%02d", i),
			ContentHash:     fmt.Sprintf("sha256:hash%02d", i),
			Size:            int64(100 + i),
			StorageLocation: fmt.Sprintf("blobs/sha256/ha/sh/hash%02d", i),
			CreatedAt:       now.Add(-48 * time.Hour),
		})
	}

	primaryDB := sql.OpenDB(&fakeObjectGCConnector{state: state, isRead: false})
	t.Cleanup(func() { _ = primaryDB.Close() })
	readDB := sql.OpenDB(&fakeObjectGCConnector{state: state, isRead: true})
	t.Cleanup(func() { _ = readDB.Close() })

	db := &DB{db: primaryDB, readPool: readDB}
	src := &postgresObjectGCSource{d: db}

	// Verify CollectGCRoots excludes landed submitted patchset and concurrently hydrates active + edge-case patchsets.
	roots, err := src.CollectGCRoots(ctx, trackedObjs, cutoff)
	if err != nil {
		t.Fatalf("CollectGCRoots: %v", err)
	}
	if trackedObjs.reads[submittedKey] != 0 {
		t.Fatalf("landed submitted patchset %s should NOT be hydrated, got %d reads", submittedKey, trackedObjs.reads[submittedKey])
	}
	if trackedObjs.reads[edgeKey] != 1 {
		t.Fatalf("submitted-with-empty-commit patchset %s should be hydrated once, got %d", edgeKey, trackedObjs.reads[edgeKey])
	}
	if peak := atomic.LoadInt32(&trackedObjs.peak); peak < 2 || peak > objectGCPatchsetReadWorkers {
		t.Fatalf("expected bounded concurrent hydration (2..%d), got peak=%d", objectGCPatchsetReadWorkers, peak)
	}
	blobSet := map[string]bool{}
	for _, b := range roots.BlobIDs {
		blobSet[b] = true
	}
	if blobSet["blob_submitted_superseded"] {
		t.Fatal("superseded blob from landed submitted changeset should not be in roots")
	}
	if !blobSet["blob_submitted_edge"] || !blobSet["blob_draft_00"] || !blobSet["blob_draft_19"] {
		t.Fatalf("expected active draft and edge-case submitted blobs in roots, got %d blobs", len(roots.BlobIDs))
	}

	// Verify SQL filter strings include required statuses and edge-case submitted check.
	var sawChangesetSQL, sawPatchsetSQL bool
	for _, q := range state.recordedQueries {
		if strings.Contains(q, "from changesets where") {
			sawChangesetSQL = true
			for _, wantToken := range []string{"'submitted'", "'abandoned'", "'discarded'", "'rejected'", "'closed'", "'cancelled'", "'canceled'", "coalesce(commit_id, '') = ''"} {
				if !strings.Contains(q, wantToken) {
					t.Fatalf("changesets GC SQL missing %s: %s", wantToken, q)
				}
			}
		}
		if strings.Contains(q, "from patchsets p join changesets c where") || strings.Contains(q, "from patchsets p join changesets c on c.id = p.changeset_id where") {
			sawPatchsetSQL = true
			for _, wantToken := range []string{"'submitted'", "'abandoned'", "'discarded'", "'rejected'", "'closed'", "'cancelled'", "'canceled'", "coalesce(c.commit_id, '') = ''"} {
				if !strings.Contains(q, wantToken) {
					t.Fatalf("patchsets GC SQL missing %s: %s", wantToken, q)
				}
			}
		}
	}
	if !sawChangesetSQL || !sawPatchsetSQL {
		t.Fatalf("expected both changesets and patchsets SQL queries recorded (cs=%v ps=%v)", sawChangesetSQL, sawPatchsetSQL)
	}

	// Verify GetGCCommits chunks into 2 queries (1000 + 250) on readDB().
	commitsOut, err := src.GetGCCommits(ctx, commitIDs)
	if err != nil {
		t.Fatalf("GetGCCommits: %v", err)
	}
	if len(commitsOut) != 1250 {
		t.Fatalf("GetGCCommits len = %d, want 1250", len(commitsOut))
	}
	if got := state.commitBatchCalls.Load(); got != 2 {
		t.Fatalf("GetGCCommits issued %d SQL batches, want 2 (1000 + 250)", got)
	}
	if c1249, ok := commitsOut["commit_1249"]; !ok || c1249.RootTreeID != "tree_1249" {
		t.Fatalf("unexpected commit_1249: %+v", c1249)
	}

	// Verify ListGCBlobCandidatesPage streams keyset pages (3, 3, 1) on readDB().
	var pages [][]string
	after := ""
	for {
		page, err := src.ListGCBlobCandidatesPage(ctx, after, 3)
		if err != nil {
			t.Fatalf("ListGCBlobCandidatesPage: %v", err)
		}
		if len(page) == 0 {
			break
		}
		ids := make([]string, len(page))
		for i, b := range page {
			ids[i] = b.BlobID
		}
		pages = append(pages, ids)
		after = page[len(page)-1].BlobID
		if len(page) < 3 {
			break
		}
	}
	if len(pages) != 3 || len(pages[0]) != 3 || len(pages[1]) != 3 || len(pages[2]) != 1 {
		t.Fatalf("ListGCBlobCandidatesPage pages = %v, want sizes [3, 3, 1]", pages)
	}
	if state.blobPageCalls.Load() != 3 {
		t.Fatalf("blobPageCalls = %d, want 3", state.blobPageCalls.Load())
	}
	if state.primaryQueries.Load() != 0 || state.readQueryCount.Load() == 0 {
		t.Fatalf("expected all GC root/batch/walk reads on readDB (read=%d primary=%d)", state.readQueryCount.Load(), state.primaryQueries.Load())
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
