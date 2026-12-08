package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/authctx"
	"gitslice.io/gitslice/server/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestDiffChangesetPathsAndCache(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "diff cache test",
	})
	if err != nil {
		t.Fatal(err)
	}

	paths := []string{
		"/acme/payment/a.txt",
		"/acme/payment/b.txt",
		"/acme/payment/c.txt",
	}
	edits := make([]*corev1.FileEdit, 0, len(paths))
	for i, p := range paths {
		blob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Data:  []byte(fmt.Sprintf("file %d\n", i+1)),
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatal(err)
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "add",
			Path:        p,
			BlobId:      blob.BlobId,
			ContentHash: blob.ContentHash,
			Mode:        0o100644,
		})
	}
	firstPatchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatal(err)
	}

	countingStore := &countingDiffCacheStore{ObjectStore: mem.Objects}
	handlers.Changeset.ObjectStore = countingStore

	filtered, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    firstPatchset.Id,
		Paths:       []string{paths[1]},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(filtered.ChangedPaths, paths) {
		t.Fatalf("filtered ChangedPaths = %v, want %v", filtered.ChangedPaths, paths)
	}
	if !strings.Contains(filtered.Diff, paths[1]) || !strings.Contains(filtered.Diff, "+file 2") {
		t.Fatalf("filtered diff does not contain file B:\n%s", filtered.Diff)
	}
	if strings.Contains(filtered.Diff, paths[0]) || strings.Contains(filtered.Diff, paths[2]) {
		t.Fatalf("filtered diff contains an unrequested file:\n%s", filtered.Diff)
	}

	bogus, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    firstPatchset.Id,
		Paths:       []string{"/acme/payment/not-changed.txt"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if bogus.Diff != "" {
		t.Fatalf("bogus-path diff = %q, want empty", bogus.Diff)
	}
	if !slices.Equal(bogus.ChangedPaths, paths) {
		t.Fatalf("bogus-path ChangedPaths = %v, want %v", bogus.ChangedPaths, paths)
	}
	if got := countingStore.cacheGets.Load(); got != 0 {
		t.Fatalf("filtered cache Get count = %d, want 0", got)
	}
	if got := countingStore.cachePuts.Load(); got != 0 {
		t.Fatalf("filtered cache Put count = %d, want 0", got)
	}

	full, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    firstPatchset.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if full.Diff == "" {
		t.Fatal("full diff is empty")
	}
	firstKey := expectedDiffCacheKey(cs.Id, "", firstPatchset.Id)
	if got := readTestObject(t, mem.Objects, firstKey); got != full.Diff {
		t.Fatalf("cached diff mismatch:\n got: %q\nwant: %q", got, full.Diff)
	}
	if got := countingStore.cacheGets.Load(); got != 1 {
		t.Fatalf("full diff cache Get count = %d, want 1", got)
	}
	if got := countingStore.cachePuts.Load(); got != 1 {
		t.Fatalf("full diff cache Put count = %d, want 1", got)
	}

	const sentinel = "sentinel cached diff\n"
	mem.PutObject(firstKey, []byte(sentinel))
	cached, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    firstPatchset.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if cached.Diff != sentinel {
		t.Fatalf("cached diff = %q, want sentinel", cached.Diff)
	}
	if got := countingStore.cachePuts.Load(); got != 1 {
		t.Fatalf("cache-hit Put count = %d, want 1", got)
	}

	secondBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("file 2 patchset 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	secondPatchset, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:               cs.Id,
		ExpectedCurrentPatchsetId: firstPatchset.Id,
		BaseCommitId:              ref.CommitId,
		FileEdits: []*corev1.FileEdit{{
			Op:          "add",
			Path:        paths[1],
			BlobId:      secondBlob.BlobId,
			ContentHash: secondBlob.ContentHash,
			Mode:        0o100644,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	secondKey := expectedDiffCacheKey(cs.Id, "", secondPatchset.Id)
	if secondKey == firstKey {
		t.Fatalf("different patchsets produced the same cache key %q", firstKey)
	}
	second, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    secondPatchset.Id,
	})
	if err != nil {
		t.Fatal(err)
	}
	if second.Diff == sentinel || !strings.Contains(second.Diff, "+file 2 patchset 2") {
		t.Fatalf("second patchset served stale or unexpected diff:\n%s", second.Diff)
	}
	if got := readTestObject(t, mem.Objects, secondKey); got != second.Diff {
		t.Fatalf("second cached diff mismatch:\n got: %q\nwant: %q", got, second.Diff)
	}
}

func TestDiffChangesetStatsOnlyAndCache(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	// Seed a base commit with two files so we can test modify, delete, add, and binary.
	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	seedCS, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "seed base",
	})
	if err != nil {
		t.Fatal(err)
	}
	modBaseBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("line 1\nline 2\nline 3\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	delBaseBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("gone 1\ngone 2\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  seedCS.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "add", Path: "/acme/payment/mod.txt", BlobId: modBaseBlob.BlobId, ContentHash: modBaseBlob.ContentHash, Mode: 0o100644},
			{Op: "add", Path: "/acme/payment/del.txt", BlobId: delBaseBlob.BlobId, ContentHash: delBaseBlob.ContentHash, Mode: 0o100644},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := handlers.Changeset.SubmitChangeset(ctx, &corev1.SubmitChangesetRequest{ChangesetId: seedCS.Id}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Changesets.PublishPending(ctx, 10); err != nil {
		t.Fatal(err)
	}

	baseRef, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   baseRef.CommitId,
		Title:          "stats test",
	})
	if err != nil {
		t.Fatal(err)
	}

	addBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("new 1\nnew 2\nnew 3\nnew 4\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	modBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("line 1\nline two\nline 3\nline 4\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	binBlob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02},
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: baseRef.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/add.txt", BlobId: addBlob.BlobId, ContentHash: addBlob.ContentHash, Mode: 0o100644},
			{Op: "upsert", Path: "/acme/payment/mod.txt", BlobId: modBlob.BlobId, ContentHash: modBlob.ContentHash, Mode: 0o100644},
			{Op: "delete", Path: "/acme/payment/del.txt"},
			{Op: "upsert", Path: "/acme/payment/img.png", BlobId: binBlob.BlobId, ContentHash: binBlob.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	countingStore := &countingDiffCacheStore{ObjectStore: mem.Objects}
	handlers.Changeset.ObjectStore = countingStore

	// Filtered stats_only skips the full stats cache.
	filtered, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    ps1.Id,
		Paths:       []string{"/acme/payment/mod.txt"},
		StatsOnly:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if filtered.Diff != "" {
		t.Fatalf("filtered stats_only Diff = %q, want empty", filtered.Diff)
	}
	if len(filtered.ChangedPaths) != 4 {
		t.Fatalf("filtered ChangedPaths len = %d, want 4", len(filtered.ChangedPaths))
	}
	if len(filtered.FileStats) != 1 || filtered.FileStats[0].Path != "/acme/payment/mod.txt" || filtered.FileStats[0].Additions != 2 || filtered.FileStats[0].Deletions != 1 || filtered.FileStats[0].ChangeKind != "modified" {
		t.Fatalf("unexpected filtered FileStats: %+v", filtered.FileStats)
	}
	if countingStore.statsCacheGets.Load() != 0 || countingStore.statsCachePuts.Load() != 0 {
		t.Fatalf("filtered stats_only touched cache: gets=%d puts=%d", countingStore.statsCacheGets.Load(), countingStore.statsCachePuts.Load())
	}

	// Unfiltered stats_only computes and caches all 4 file stats.
	resp, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    ps1.Id,
		StatsOnly:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Diff != "" {
		t.Fatalf("stats_only Diff = %q, want empty", resp.Diff)
	}
	byPath := map[string]*corev1.DiffFileStat{}
	for _, st := range resp.FileStats {
		byPath[st.Path] = st
	}
	want := map[string]struct {
		kind   string
		add    int32
		del    int32
		binary bool
	}{
		"/acme/payment/add.txt": {kind: "added", add: 4, del: 0, binary: false},
		"/acme/payment/mod.txt": {kind: "modified", add: 2, del: 1, binary: false},
		"/acme/payment/del.txt": {kind: "deleted", add: 0, del: 2, binary: false},
		"/acme/payment/img.png": {kind: "added", add: 0, del: 0, binary: true},
	}
	if len(byPath) != len(want) {
		t.Fatalf("FileStats count = %d, want %d", len(byPath), len(want))
	}
	for p, w := range want {
		got := byPath[p]
		if got == nil {
			t.Fatalf("missing stat for %s", p)
		}
		if got.ChangeKind != w.kind || got.Additions != w.add || got.Deletions != w.del || got.Binary != w.binary {
			t.Fatalf("%s: got %+v, want kind=%s +%d -%d binary=%v", p, got, w.kind, w.add, w.del, w.binary)
		}
	}
	if countingStore.statsCacheGets.Load() != 1 || countingStore.statsCachePuts.Load() != 1 {
		t.Fatalf("first stats_only cache counts = gets:%d puts:%d, want 1/1", countingStore.statsCacheGets.Load(), countingStore.statsCachePuts.Load())
	}

	// Second call hits the cache without putting again.
	cached, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
		ChangesetId: cs.Id,
		Patchset:    ps1.Id,
		StatsOnly:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cached.FileStats) != 4 {
		t.Fatalf("cached FileStats count = %d, want 4", len(cached.FileStats))
	}
	if countingStore.statsCacheGets.Load() != 2 || countingStore.statsCachePuts.Load() != 1 {
		t.Fatalf("second stats_only cache counts = gets:%d puts:%d, want 2/1", countingStore.statsCacheGets.Load(), countingStore.statsCachePuts.Load())
	}
}

type countingDiffCacheStore struct {
	ObjectStore
	cacheGets      atomic.Int64
	cachePuts      atomic.Int64
	statsCacheGets atomic.Int64
	statsCachePuts atomic.Int64
}

func (s *countingDiffCacheStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasPrefix(key, "cache/diff/") {
		s.cacheGets.Add(1)
	}
	if strings.HasPrefix(key, "cache/diff-stats/") {
		s.statsCacheGets.Add(1)
	}
	return s.ObjectStore.Get(ctx, key, offset, length)
}

func (s *countingDiffCacheStore) Put(ctx context.Context, key string, r io.Reader) error {
	if strings.HasPrefix(key, "cache/diff/") {
		s.cachePuts.Add(1)
	}
	if strings.HasPrefix(key, "cache/diff-stats/") {
		s.statsCachePuts.Add(1)
	}
	return s.ObjectStore.Put(ctx, key, r)
}

func expectedDiffCacheKey(changesetID, fromPatchsetID, toPatchsetID string) string {
	digest := sha256.Sum256([]byte(changesetID + "|" + fromPatchsetID + "|" + toPatchsetID))
	return fmt.Sprintf("cache/diff/v1/%x", digest)
}

func readTestObject(t *testing.T, store ObjectStore, key string) string {
	t.Helper()
	r, err := store.Get(context.Background(), key, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type blockingBlobObjectStore struct {
	ObjectStore
	blobGets   atomic.Int64
	active     atomic.Int64
	maxActive  atomic.Int64
	firstStart chan struct{}
	once       sync.Once
	release    chan struct{}
}

func (s *blockingBlobObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if strings.HasPrefix(key, "blobs/") {
		s.blobGets.Add(1)
		cur := s.active.Add(1)
		for {
			prev := s.maxActive.Load()
			if cur <= prev || s.maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer s.active.Add(-1)
		if s.firstStart != nil {
			s.once.Do(func() { close(s.firstStart) })
		}
		if s.release != nil {
			select {
			case <-s.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return s.ObjectStore.Get(ctx, key, offset, length)
}

func TestDiffChangesetSingleflightAndCancellation(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "singleflight diff test",
	})
	if err != nil {
		t.Fatal(err)
	}
	blobA, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
		Data:  []byte("hello\nworld\n"),
		Slice: sliceRef,
	})
	if err != nil {
		t.Fatal(err)
	}
	ps1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits: []*corev1.FileEdit{
			{Op: "add", Path: "/acme/payment/a.txt", BlobId: blobA.BlobId, ContentHash: blobA.ContentHash, Mode: 0o100644},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify both full diff and statsOnly deduplicate concurrent cold callers and
	// still unblock a canceled caller immediately without aborting the shared flight.
	for _, statsOnly := range []bool{false, true} {
		name := "full"
		if statsOnly {
			name = "stats"
		}
		t.Run(name, func(t *testing.T) {
			gate := &blockingBlobObjectStore{
				ObjectStore: mem.Objects,
				firstStart:  make(chan struct{}),
				release:     make(chan struct{}),
			}
			handlers.Changeset.ObjectStore = gate
			t.Cleanup(func() { handlers.Changeset.ObjectStore = mem.Objects })

			req := &corev1.DiffChangesetRequest{
				ChangesetId: cs.Id,
				Patchset:    ps1.Id,
				StatsOnly:   statsOnly,
			}

			// Start primary caller + a second caller that cancels early + a third caller that waits.
			var wg sync.WaitGroup
			resps := make([]*corev1.DiffChangesetResponse, 2)
			errs := make([]error, 2)
			wg.Add(2)
			for i := 0; i < 2; i++ {
				i := i
				go func() {
					defer wg.Done()
					resps[i], errs[i] = handlers.Changeset.DiffChangeset(ctx, req)
				}()
			}

			select {
			case <-gate.firstStart:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for diff flight to start")
			}

			cancelCtx, cancel := context.WithCancel(ctx)
			cancelDone := make(chan error, 1)
			go func() {
				_, err := handlers.Changeset.DiffChangeset(cancelCtx, req)
				cancelDone <- err
			}()
			time.Sleep(20 * time.Millisecond)
			cancel()
			select {
			case err := <-cancelDone:
				if status.Code(err) != codes.Canceled {
					t.Fatalf("canceled caller err = %v, want codes.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("canceled caller did not return promptly")
			}

			close(gate.release)
			wg.Wait()
			for i := range errs {
				if errs[i] != nil {
					t.Fatalf("caller %d err = %v", i, errs[i])
				}
			}
			if statsOnly {
				if len(resps[0].FileStats) != 1 || len(resps[1].FileStats) != 1 {
					t.Fatalf("expected 1 file stat for both callers, got %d and %d", len(resps[0].FileStats), len(resps[1].FileStats))
				}
			} else if resps[0].Diff == "" || resps[0].Diff != resps[1].Diff {
				t.Fatalf("expected matching non-empty diffs, got %q vs %q", resps[0].Diff, resps[1].Diff)
			}
			if got := gate.blobGets.Load(); got != 1 {
				t.Fatalf("blobGets = %d, want 1 (singleflight dedup)", got)
			}
		})
	}
}

func TestDiffChangesetGlobalConcurrencyBound(t *testing.T) {
	mem, handlers := newMemoryHandlers()
	ctx := authctx.WithSubjectID(context.Background(), "user_alice")
	sliceRef := &corev1.SliceRef{Account: "acme", Slice: "payment"}
	mem.PutSlice(sliceRef, []string{"/acme/payment"}, "private")

	ref, err := handlers.Repository.GetRef(ctx, &corev1.GetRefRequest{})
	if err != nil {
		t.Fatal(err)
	}
	cs, err := handlers.Changeset.CreateChangeset(ctx, &corev1.CreateChangesetRequest{
		AuthoringSlice: sliceRef,
		TargetRef:      storage.DefaultTargetRef,
		BaseCommitId:   ref.CommitId,
		Title:          "global concurrency test",
	})
	if err != nil {
		t.Fatal(err)
	}
	const fileCount = 40
	edits := make([]*corev1.FileEdit, 0, fileCount)
	paths := make([]string, 0, fileCount)
	for i := 0; i < fileCount; i++ {
		p := fmt.Sprintf("/acme/payment/file_%03d.txt", i)
		blob, err := handlers.Blob.UploadBlob(ctx, &corev1.UploadBlobRequest{
			Data:  []byte(fmt.Sprintf("line %d\n", i)),
			Slice: sliceRef,
		})
		if err != nil {
			t.Fatal(err)
		}
		edits = append(edits, &corev1.FileEdit{
			Op:          "add",
			Path:        p,
			BlobId:      blob.BlobId,
			ContentHash: blob.ContentHash,
			Mode:        0o100644,
		})
		paths = append(paths, p)
	}
	ps1, err := handlers.Changeset.UpdateChangeset(ctx, &corev1.UpdateChangesetRequest{
		ChangesetId:  cs.Id,
		BaseCommitId: ref.CommitId,
		FileEdits:    edits,
	})
	if err != nil {
		t.Fatal(err)
	}

	probe := &blockingBlobObjectStore{
		ObjectStore: mem.Objects,
	}
	handlers.Changeset.ObjectStore = probe
	t.Cleanup(func() { handlers.Changeset.ObjectStore = mem.Objects })

	// Launch 4 concurrent path-filtered DiffChangeset RPCs (bypassing singleflight)
	// so total in-flight file diffs would exceed globalDiffFileConcurrency without the global semaphore.
	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for g := 0; g < 4; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := handlers.Changeset.DiffChangeset(ctx, &corev1.DiffChangesetRequest{
				ChangesetId: cs.Id,
				Patchset:    ps1.Id,
				Paths:       paths[g*10 : (g+1)*10],
			})
			errCh <- err
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("DiffChangeset: %v", err)
		}
	}
	if peak := probe.maxActive.Load(); peak > globalDiffFileConcurrency {
		t.Fatalf("peak concurrent blob reads across RPCs = %d, want <= %d", peak, globalDiffFileConcurrency)
	}
}
