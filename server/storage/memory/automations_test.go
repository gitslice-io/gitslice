package memory

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

type recordingBatchObjectStore struct {
	objectstore.Store
	mu            sync.Mutex
	batchSizes    []int
	batchKeys     [][]string
	singleDeletes []string
	failBatchErr  error
}

func (s *recordingBatchObjectStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.singleDeletes = append(s.singleDeletes, key)
	s.mu.Unlock()
	return s.Store.Delete(ctx, key)
}

func (s *recordingBatchObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	s.mu.Lock()
	cp := append([]string(nil), keys...)
	s.batchSizes = append(s.batchSizes, len(cp))
	s.batchKeys = append(s.batchKeys, cp)
	failErr := s.failBatchErr
	s.mu.Unlock()
	if failErr != nil {
		return failErr
	}
	if bd, ok := s.Store.(storage.ObjectBatchDeleter); ok {
		return bd.DeleteBatch(ctx, keys)
	}
	for _, k := range keys {
		if err := s.Store.Delete(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

type singleOnlyObjectStore struct {
	base          objectstore.Store
	mu            sync.Mutex
	singleDeletes []string
}

func (s *singleOnlyObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.base.Put(ctx, key, r)
}

func (s *singleOnlyObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return s.base.Get(ctx, key, offset, length)
}

func (s *singleOnlyObjectStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.singleDeletes = append(s.singleDeletes, key)
	s.mu.Unlock()
	return s.base.Delete(ctx, key)
}

func mustPutMemObject(t *testing.T, ctx context.Context, store objectstore.Store, key string) {
	t.Helper()
	if err := store.Put(ctx, key, bytes.NewReader([]byte("payload:"+key))); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

func memObjectExists(ctx context.Context, store objectstore.Store, key string) bool {
	rc, err := store.Get(ctx, key, 0, 0)
	if err != nil {
		return false
	}
	_ = rc.Close()
	return true
}

func TestMemoryPruneAutomationRunsArtifactsAndCachesRefChecked(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	mem := New()
	objs := &recordingBatchObjectStore{Store: mem.Objects}
	mem.Automations.SetObjectStore(objs)

	now := time.Now().UTC()
	expiredAt := now.Add(-2 * time.Hour)
	liveAt := now.Add(24 * time.Hour)

	const (
		artUniqueSHA     = "aaaa1111"
		artSharedSHA     = "bbbb2222"
		artLiveSHA       = "cccc3333"
		cacheUniqueSHA   = "dddd4444"
		cacheSharedSHA   = "eeee5555"
		cacheCrossAcctSH = "ffff6666"
		cacheLiveSHA     = "77778888"
	)

	// Artifacts: unique expired, shared (1 expired + 1 live across accounts), and live-only.
	for _, art := range []storage.AutomationArtifact{
		{Account: "acme", RunID: "r1", RootRunID: "r1", Folder: "/acme/app", Name: "unique.bin", SHA256: artUniqueSHA, SizeBytes: 10, ExpiresAt: expiredAt},
		{Account: "acme", RunID: "r2", RootRunID: "r2", Folder: "/acme/app", Name: "shared-exp.bin", SHA256: artSharedSHA, SizeBytes: 10, ExpiresAt: expiredAt},
		{Account: "beta", RunID: "r3", RootRunID: "r3", Folder: "/beta/app", Name: "shared-live.bin", SHA256: artSharedSHA, SizeBytes: 10, ExpiresAt: liveAt},
		{Account: "acme", RunID: "r4", RootRunID: "r4", Folder: "/acme/app", Name: "live.bin", SHA256: artLiveSHA, SizeBytes: 10, ExpiresAt: liveAt},
	} {
		if _, err := mem.Automations.PutAutomationArtifact(ctx, art); err != nil {
			t.Fatalf("PutAutomationArtifact(%s): %v", art.Name, err)
		}
		mustPutMemObject(t, ctx, mem.Objects, storage.AutomationArtifactObjectKey(art.SHA256))
	}

	// Caches: unique expired, shared within acme (1 expired + 1 live), cross-account same SHA (expired in acme, live in beta), live-only.
	for _, c := range []storage.AutomationCache{
		{Account: "acme", Folder: "/acme/app", Key: "unique-exp", SHA256: cacheUniqueSHA, SizeBytes: 10, ExpiresAt: expiredAt},
		{Account: "acme", Folder: "/acme/app", Key: "shared-exp", SHA256: cacheSharedSHA, SizeBytes: 10, ExpiresAt: expiredAt},
		{Account: "acme", Folder: "/acme/other", Key: "shared-live", SHA256: cacheSharedSHA, SizeBytes: 10, ExpiresAt: liveAt},
		{Account: "acme", Folder: "/acme/app", Key: "xacct-exp", SHA256: cacheCrossAcctSH, SizeBytes: 10, ExpiresAt: expiredAt},
		{Account: "beta", Folder: "/beta/app", Key: "xacct-live", SHA256: cacheCrossAcctSH, SizeBytes: 10, ExpiresAt: liveAt},
		{Account: "acme", Folder: "/acme/app", Key: "live-only", SHA256: cacheLiveSHA, SizeBytes: 10, ExpiresAt: liveAt},
	} {
		if err := mem.Automations.PutAutomationCache(ctx, c); err != nil {
			t.Fatalf("PutAutomationCache(%s/%s): %v", c.Account, c.Key, err)
		}
		mustPutMemObject(t, ctx, mem.Objects, storage.AutomationCacheObjectKey(c.Account, c.SHA256))
	}

	if err := mem.Automations.PruneAutomationRuns(ctx, now); err != nil {
		t.Fatalf("PruneAutomationRuns: %v", err)
	}

	// Deleted unreferenced objects.
	for _, key := range []string{
		storage.AutomationArtifactObjectKey(artUniqueSHA),
		storage.AutomationCacheObjectKey("acme", cacheUniqueSHA),
		storage.AutomationCacheObjectKey("acme", cacheCrossAcctSH),
	} {
		if memObjectExists(ctx, mem.Objects, key) {
			t.Fatalf("expected unreferenced expired object %q to be deleted", key)
		}
	}

	// Preserved objects (shared with a live row, or live-only, or other account).
	for _, key := range []string{
		storage.AutomationArtifactObjectKey(artSharedSHA),
		storage.AutomationArtifactObjectKey(artLiveSHA),
		storage.AutomationCacheObjectKey("acme", cacheSharedSHA),
		storage.AutomationCacheObjectKey("beta", cacheCrossAcctSH),
		storage.AutomationCacheObjectKey("acme", cacheLiveSHA),
	} {
		if !memObjectExists(ctx, mem.Objects, key) {
			t.Fatalf("expected referenced/live object %q to be preserved", key)
		}
	}

	if len(objs.batchSizes) != 1 || objs.batchSizes[0] != 3 {
		t.Fatalf("DeleteBatch calls = %v, want [3]", objs.batchSizes)
	}
	if len(objs.singleDeletes) != 0 {
		t.Fatalf("singleDeletes = %v, want empty when DeleteBatch succeeds", objs.singleDeletes)
	}
}

func TestMemoryPruneAutomationRunsBatchChunkingAndFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Now().UTC()
	expiredAt := now.Add(-time.Hour)

	t.Run("chunks DeleteBatch to 1000 keys", func(t *testing.T) {
		mem := New()
		objs := &recordingBatchObjectStore{Store: mem.Objects}
		mem.Automations.SetObjectStore(objs)

		const total = 1005
		for i := 0; i < total; i++ {
			sha := fmt.Sprintf("artsha_%04d", i)
			if _, err := mem.Automations.PutAutomationArtifact(ctx, storage.AutomationArtifact{
				Account:   "acme",
				RunID:     fmt.Sprintf("run_%04d", i),
				RootRunID: fmt.Sprintf("run_%04d", i),
				Folder:    "/acme/app",
				Name:      "out.bin",
				SHA256:    sha,
				SizeBytes: 8,
				ExpiresAt: expiredAt,
			}); err != nil {
				t.Fatalf("PutAutomationArtifact(%d): %v", i, err)
			}
			mustPutMemObject(t, ctx, mem.Objects, storage.AutomationArtifactObjectKey(sha))
		}

		if err := mem.Automations.PruneAutomationRuns(ctx, now); err != nil {
			t.Fatalf("PruneAutomationRuns: %v", err)
		}
		if len(objs.batchSizes) != 2 || objs.batchSizes[0] != 1000 || objs.batchSizes[1] != 5 {
			t.Fatalf("DeleteBatch chunk sizes = %v, want [1000 5]", objs.batchSizes)
		}
		if len(objs.singleDeletes) != 0 {
			t.Fatalf("singleDeletes = %d, want 0", len(objs.singleDeletes))
		}
		if memObjectExists(ctx, mem.Objects, storage.AutomationArtifactObjectKey("artsha_0000")) ||
			memObjectExists(ctx, mem.Objects, storage.AutomationArtifactObjectKey("artsha_1004")) {
			t.Fatalf("expected all 1005 expired objects to be deleted")
		}
	})

	t.Run("falls back to single Delete on store without ObjectBatchDeleter", func(t *testing.T) {
		mem := New()
		single := &singleOnlyObjectStore{base: mem.Objects}
		mem.Automations.SetObjectStore(single)

		if _, err := mem.Automations.PutAutomationArtifact(ctx, storage.AutomationArtifact{
			Account: "acme", RunID: "r1", RootRunID: "r1", Folder: "/acme/app", Name: "a", SHA256: "single_sha", SizeBytes: 4, ExpiresAt: expiredAt,
		}); err != nil {
			t.Fatal(err)
		}
		mustPutMemObject(t, ctx, mem.Objects, storage.AutomationArtifactObjectKey("single_sha"))

		if err := mem.Automations.PruneAutomationRuns(ctx, now); err != nil {
			t.Fatalf("PruneAutomationRuns: %v", err)
		}
		if len(single.singleDeletes) != 1 || single.singleDeletes[0] != storage.AutomationArtifactObjectKey("single_sha") {
			t.Fatalf("singleDeletes = %v, want [%s]", single.singleDeletes, storage.AutomationArtifactObjectKey("single_sha"))
		}
		if memObjectExists(ctx, mem.Objects, storage.AutomationArtifactObjectKey("single_sha")) {
			t.Fatalf("expected single_sha object to be deleted")
		}
	})

	t.Run("falls back to single Delete when DeleteBatch errors", func(t *testing.T) {
		mem := New()
		objs := &recordingBatchObjectStore{Store: mem.Objects, failBatchErr: errors.New("simulated batch error")}
		mem.Automations.SetObjectStore(objs)

		if _, err := mem.Automations.PutAutomationArtifact(ctx, storage.AutomationArtifact{
			Account: "acme", RunID: "r1", RootRunID: "r1", Folder: "/acme/app", Name: "a", SHA256: "fallback_sha", SizeBytes: 4, ExpiresAt: expiredAt,
		}); err != nil {
			t.Fatal(err)
		}
		mustPutMemObject(t, ctx, mem.Objects, storage.AutomationArtifactObjectKey("fallback_sha"))

		if err := mem.Automations.PruneAutomationRuns(ctx, now); err != nil {
			t.Fatalf("PruneAutomationRuns: %v", err)
		}
		if len(objs.batchSizes) != 1 || len(objs.singleDeletes) != 1 {
			t.Fatalf("batchSizes=%v singleDeletes=%v, want [1] and 1 fallback delete", objs.batchSizes, objs.singleDeletes)
		}
		if memObjectExists(ctx, mem.Objects, storage.AutomationArtifactObjectKey("fallback_sha")) {
			t.Fatalf("expected fallback_sha object to be deleted")
		}
	})
}
