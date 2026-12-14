package postgres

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

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

type trackingBatchObjectStore struct {
	base          objectstore.Store
	mu            sync.Mutex
	batchSizes    []int
	batchKeys     [][]string
	singleDeletes []string
	failBatchErr  error
}

var _ storage.ObjectBatchDeleter = (*trackingBatchObjectStore)(nil)

func (s *trackingBatchObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.base.Put(ctx, key, r)
}

func (s *trackingBatchObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return s.base.Get(ctx, key, offset, length)
}

func (s *trackingBatchObjectStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.singleDeletes = append(s.singleDeletes, key)
	s.mu.Unlock()
	return s.base.Delete(ctx, key)
}

func (s *trackingBatchObjectStore) DeleteBatch(ctx context.Context, keys []string) error {
	s.mu.Lock()
	cp := append([]string(nil), keys...)
	s.batchSizes = append(s.batchSizes, len(cp))
	s.batchKeys = append(s.batchKeys, cp)
	failErr := s.failBatchErr
	s.mu.Unlock()
	if failErr != nil {
		return failErr
	}
	for _, key := range keys {
		if err := s.base.Delete(ctx, key); err != nil && !isAutomationObjectNotFound(err) {
			return err
		}
	}
	return nil
}

type trackingSingleOnlyObjectStore struct {
	base          objectstore.Store
	mu            sync.Mutex
	singleDeletes []string
}

func (s *trackingSingleOnlyObjectStore) Put(ctx context.Context, key string, r io.Reader) error {
	return s.base.Put(ctx, key, r)
}

func (s *trackingSingleOnlyObjectStore) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	return s.base.Get(ctx, key, offset, length)
}

func (s *trackingSingleOnlyObjectStore) Delete(ctx context.Context, key string) error {
	s.mu.Lock()
	s.singleDeletes = append(s.singleDeletes, key)
	s.mu.Unlock()
	return s.base.Delete(ctx, key)
}

func mustPutPGTestObject(t *testing.T, ctx context.Context, store objectstore.Store, key string) {
	t.Helper()
	if err := store.Put(ctx, key, bytes.NewReader([]byte("data:"+key))); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

func pgTestObjectExists(ctx context.Context, store objectstore.Store, key string) bool {
	rc, err := store.Get(ctx, key, 0, 0)
	if err != nil {
		return false
	}
	_ = rc.Close()
	return true
}

func seedSecondTestAccount(t *testing.T, ctx context.Context, store *DB, id, slug string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := store.db.ExecContext(ctx, store.Dialect().UpsertDoNothingSQL(
		"accounts",
		[]string{"id", "slug", "kind", "created_at", "updated_at"},
		[]string{"id"},
		1,
	), id, slug, "org", now, now); err != nil {
		t.Fatalf("seed account %s: %v", slug, err)
	}
}

func TestDeleteAutomationObjectKeysBatchChunkingAndFallback(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("deduplicates, skips sentinels, and chunks DeleteBatch at 1000 keys", func(t *testing.T) {
		mem := &inMemTestObjStore{objects: map[string][]byte{}}
		tracker := &trackingBatchObjectStore{base: mem}

		keys := make([]string, 0, 1010)
		keys = append(keys, "", "   ", storage.EmptyObjectKeySentinel)
		for i := 0; i < 1005; i++ {
			k := fmt.Sprintf("automation-artifacts/sha_%04d", i)
			mem.objects[k] = []byte("x")
			keys = append(keys, k)
		}
		// Duplicate an existing key to verify deduplication.
		keys = append(keys, "automation-artifacts/sha_0000", "automation-artifacts/sha_1004")

		deleteAutomationObjectKeys(ctx, tracker, keys)

		if len(tracker.batchSizes) != 2 || tracker.batchSizes[0] != 1000 || tracker.batchSizes[1] != 5 {
			t.Fatalf("batchSizes = %v, want [1000 5]", tracker.batchSizes)
		}
		if len(tracker.singleDeletes) != 0 {
			t.Fatalf("singleDeletes = %d, want 0", len(tracker.singleDeletes))
		}
		if len(mem.objects) != 0 {
			t.Fatalf("remaining objects = %d, want 0", len(mem.objects))
		}
	})

	t.Run("falls back to single Delete when DeleteBatch fails", func(t *testing.T) {
		mem := &inMemTestObjStore{objects: map[string][]byte{
			"automation-artifacts/a": []byte("a"),
			"automation-artifacts/b": []byte("b"),
		}}
		tracker := &trackingBatchObjectStore{base: mem, failBatchErr: errors.New("batch boom")}

		deleteAutomationObjectKeys(ctx, tracker, []string{"automation-artifacts/a", "automation-artifacts/b"})

		if len(tracker.batchSizes) != 1 || tracker.batchSizes[0] != 2 {
			t.Fatalf("batchSizes = %v, want [2]", tracker.batchSizes)
		}
		if len(tracker.singleDeletes) != 2 {
			t.Fatalf("singleDeletes = %v, want 2 fallback deletes", tracker.singleDeletes)
		}
		if len(mem.objects) != 0 {
			t.Fatalf("remaining objects = %d, want 0", len(mem.objects))
		}
	})

	t.Run("uses single Delete when ObjectBatchDeleter is not implemented", func(t *testing.T) {
		mem := &inMemTestObjStore{objects: map[string][]byte{
			"automation-caches/acme/c1": []byte("c1"),
		}}
		single := &trackingSingleOnlyObjectStore{base: mem}

		deleteAutomationObjectKeys(ctx, single, []string{"automation-caches/acme/c1"})

		if len(single.singleDeletes) != 1 || single.singleDeletes[0] != "automation-caches/acme/c1" {
			t.Fatalf("singleDeletes = %v, want [automation-caches/acme/c1]", single.singleDeletes)
		}
		if len(mem.objects) != 0 {
			t.Fatalf("remaining objects = %d, want 0", len(mem.objects))
		}
	})
}

func TestPruneAutomationSQLMySQLRebind(t *testing.T) {
	t.Parallel()

	inSQL1, args1 := inClauseStrings(1, []string{"sha1", "sha2"})
	q1, rebound1 := sqldb.RebindQuestion(
		`select distinct sha256 from automation_artifacts where sha256 in (`+inSQL1+`)`,
		args1,
	)
	if want := `select distinct sha256 from automation_artifacts where sha256 in (?, ?)`; q1 != want || len(rebound1) != 2 {
		t.Fatalf("artifact ref-check MySQL rebind = (%q, %v), want (%q, 2 args)", q1, rebound1, want)
	}

	inSQL2, inArgs2 := inClauseStrings(2, []string{"sha1", "sha2"})
	q2, rebound2 := sqldb.RebindQuestion(
		`select distinct sha256 from automation_caches where account_id = $1 and sha256 in (`+inSQL2+`)`,
		append([]any{"acct_acme"}, inArgs2...),
	)
	if want := `select distinct sha256 from automation_caches where account_id = ? and sha256 in (?, ?)`; q2 != want || len(rebound2) != 3 {
		t.Fatalf("cache ref-check MySQL rebind = (%q, %v), want (%q, 3 args)", q2, rebound2, want)
	}
}

type inMemTestObjStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (m *inMemTestObjStore) Put(_ context.Context, key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.objects[key] = data
	m.mu.Unlock()
	return nil
}

func (m *inMemTestObjStore) Get(_ context.Context, key string, _, _ int64) (io.ReadCloser, error) {
	m.mu.Lock()
	data, ok := m.objects[key]
	m.mu.Unlock()
	if !ok {
		return nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (m *inMemTestObjStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	delete(m.objects, key)
	m.mu.Unlock()
	return nil
}

func TestPruneAutomationRunsArtifactsAndCachesRefChecked(t *testing.T) {
	t.Parallel()

	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)
	seedSecondTestAccount(t, ctx, store, "acct_beta", "beta")

	tracker := &trackingBatchObjectStore{base: fsStore}
	store.SetLogObjectStore(tracker)

	now := time.Now().UTC()
	expiredAt := now.Add(-2 * time.Hour)
	liveAt := now.Add(24 * time.Hour)

	const (
		artUniqueSHA     = "1111111111111111111111111111111111111111111111111111111111111111"
		artSharedSHA     = "2222222222222222222222222222222222222222222222222222222222222222"
		artDupExpiredSHA = "3333333333333333333333333333333333333333333333333333333333333333"
		artLiveSHA       = "4444444444444444444444444444444444444444444444444444444444444444"
		cacheUniqueSHA   = "5555555555555555555555555555555555555555555555555555555555555555"
		cacheSharedSHA   = "6666666666666666666666666666666666666666666666666666666666666666"
		cacheCrossAcctSH = "7777777777777777777777777777777777777777777777777777777777777777"
		cacheLiveSHA     = "8888888888888888888888888888888888888888888888888888888888888888"
	)

	// 1. Seed artifacts: unique expired, shared across expired + live (cross-account),
	//    two expired rows sharing one SHA, and live-only.
	for _, art := range []storage.AutomationArtifact{
		{Account: "acme", RunID: "arun_1", RootRunID: "arun_1", Folder: "/acme/payment", Name: "unique.tar.gz", SHA256: artUniqueSHA, SizeBytes: 128, ExpiresAt: expiredAt},
		{Account: "acme", RunID: "arun_2", RootRunID: "arun_2", Folder: "/acme/payment", Name: "shared-expired.tar.gz", SHA256: artSharedSHA, SizeBytes: 128, ExpiresAt: expiredAt},
		{Account: "beta", RunID: "arun_3", RootRunID: "arun_3", Folder: "/beta/app", Name: "shared-live.tar.gz", SHA256: artSharedSHA, SizeBytes: 128, ExpiresAt: liveAt},
		{Account: "acme", RunID: "arun_4", RootRunID: "arun_4", Folder: "/acme/payment", Name: "dup-exp-1.tar.gz", SHA256: artDupExpiredSHA, SizeBytes: 128, ExpiresAt: expiredAt},
		{Account: "acme", RunID: "arun_5", RootRunID: "arun_5", Folder: "/acme/payment", Name: "dup-exp-2.tar.gz", SHA256: artDupExpiredSHA, SizeBytes: 128, ExpiresAt: expiredAt},
		{Account: "acme", RunID: "arun_6", RootRunID: "arun_6", Folder: "/acme/payment", Name: "live.tar.gz", SHA256: artLiveSHA, SizeBytes: 128, ExpiresAt: liveAt},
	} {
		if _, err := store.Automations().PutAutomationArtifact(ctx, art); err != nil {
			t.Fatalf("PutAutomationArtifact(%s): %v", art.Name, err)
		}
		mustPutPGTestObject(t, ctx, fsStore, storage.AutomationArtifactObjectKey(art.SHA256))
	}

	// 2. Seed caches: unique expired, shared within acme (1 expired + 1 live),
	//    same SHA across acme (expired) and beta (live), and live-only.
	for _, c := range []storage.AutomationCache{
		{Account: "acme", Folder: "/acme/payment", Key: "cache-unique-exp", SHA256: cacheUniqueSHA, SizeBytes: 256, ExpiresAt: expiredAt},
		{Account: "acme", Folder: "/acme/payment", Key: "cache-shared-exp", SHA256: cacheSharedSHA, SizeBytes: 256, ExpiresAt: expiredAt},
		{Account: "acme", Folder: "/acme/backend", Key: "cache-shared-live", SHA256: cacheSharedSHA, SizeBytes: 256, ExpiresAt: liveAt},
		{Account: "acme", Folder: "/acme/payment", Key: "cache-xacct-exp", SHA256: cacheCrossAcctSH, SizeBytes: 256, ExpiresAt: expiredAt},
		{Account: "beta", Folder: "/beta/app", Key: "cache-xacct-live", SHA256: cacheCrossAcctSH, SizeBytes: 256, ExpiresAt: liveAt},
		{Account: "acme", Folder: "/acme/payment", Key: "cache-live", SHA256: cacheLiveSHA, SizeBytes: 256, ExpiresAt: liveAt},
	} {
		if err := store.Automations().PutAutomationCache(ctx, c); err != nil {
			t.Fatalf("PutAutomationCache(%s/%s): %v", c.Account, c.Key, err)
		}
		mustPutPGTestObject(t, ctx, fsStore, storage.AutomationCacheObjectKey(c.Account, c.SHA256))
	}

	// 3. Seed one finished automation run with archived log + data + spec objects
	//    to verify run objects are included in the batch delete while spec is preserved.
	largePayload := []byte(`{"pad":"` + strings.Repeat("p", storage.MinOffloadPayloadBytes+128) + `"}`)
	specJSON := []byte(`{"id":"ci","action":"bash"}`)
	created, err := store.Automations().CreateAutomationRuns(ctx, []storage.AutomationRun{{
		ID:           "arun_prune_batch_1",
		Account:      "acme",
		AutomationID: "ci",
		Folder:       "/acme/payment",
		Action:       "bash",
		EventID:      "evt_prune_batch_1",
		EventKind:    "changeset.published",
		Spec:         specJSON,
		Payload:      largePayload,
		Status:       storage.AutomationRunSucceeded,
	}})
	if err != nil || len(created) != 1 {
		t.Fatalf("CreateAutomationRuns: created=%d err=%v", len(created), err)
	}
	runLogKey := storage.AutomationRunLogObjectKey("arun_prune_batch_1", 1)
	mustPutPGTestObject(t, ctx, fsStore, runLogKey)
	if _, err := store.db.ExecContext(ctx, `
		update automation_runs
		set log_object_key = $2, finished_at = $3
		where id = $1
	`, "arun_prune_batch_1", runLogKey, now.Add(-48*time.Hour)); err != nil {
		t.Fatalf("update automation_runs: %v", err)
	}
	var runSpecKey, runDataKey string
	if err := store.db.QueryRowContext(ctx, `select spec_object_key, data_object_key from automation_runs where id = 'arun_prune_batch_1'`).Scan(&runSpecKey, &runDataKey); err != nil {
		t.Fatalf("read run object keys: %v", err)
	}
	if !strings.HasPrefix(runSpecKey, "automation-specs/v1/") || !strings.HasPrefix(runDataKey, "automation-data/v1/") {
		t.Fatalf("unexpected run keys: spec=%q data=%q", runSpecKey, runDataKey)
	}

	// Run PruneAutomationRuns!
	if err := store.Automations().PruneAutomationRuns(ctx, now.Add(-24*time.Hour)); err != nil {
		t.Fatalf("PruneAutomationRuns: %v", err)
	}

	// Verify expired unreferenced R2 objects were DELETED.
	wantDeleted := []string{
		runLogKey,
		runDataKey,
		storage.AutomationArtifactObjectKey(artUniqueSHA),
		storage.AutomationArtifactObjectKey(artDupExpiredSHA),
		storage.AutomationCacheObjectKey("acme", cacheUniqueSHA),
		storage.AutomationCacheObjectKey("acme", cacheCrossAcctSH),
	}
	for _, key := range wantDeleted {
		if pgTestObjectExists(ctx, fsStore, key) {
			t.Fatalf("expected unreferenced/expired R2 object %q to be deleted", key)
		}
	}

	// Verify shared/live R2 objects (and shared content-addressed spec) were PRESERVED.
	wantPreserved := []string{
		runSpecKey,
		storage.AutomationArtifactObjectKey(artSharedSHA),
		storage.AutomationArtifactObjectKey(artLiveSHA),
		storage.AutomationCacheObjectKey("acme", cacheSharedSHA),
		storage.AutomationCacheObjectKey("beta", cacheCrossAcctSH),
		storage.AutomationCacheObjectKey("acme", cacheLiveSHA),
	}
	for _, key := range wantPreserved {
		if !pgTestObjectExists(ctx, fsStore, key) {
			t.Fatalf("expected referenced/live R2 object %q to be preserved", key)
		}
	}

	// Verify SQL rows: expired rows deleted, live rows remain.
	var artifactCount, cacheCount int
	if err := store.db.QueryRowContext(ctx, `select count(*) from automation_artifacts`).Scan(&artifactCount); err != nil {
		t.Fatal(err)
	}
	if artifactCount != 2 {
		t.Fatalf("remaining automation_artifacts rows = %d, want 2", artifactCount)
	}
	if err := store.db.QueryRowContext(ctx, `select count(*) from automation_caches`).Scan(&cacheCount); err != nil {
		t.Fatal(err)
	}
	if cacheCount != 3 {
		t.Fatalf("remaining automation_caches rows = %d, want 3", cacheCount)
	}

	// Verify ObjectBatchDeleter was used with exact deduplicated key set and 0 single Deletes.
	if len(tracker.batchSizes) != 1 || tracker.batchSizes[0] != len(wantDeleted) {
		t.Fatalf("DeleteBatch calls = %v, want [%d]", tracker.batchSizes, len(wantDeleted))
	}
	if len(tracker.singleDeletes) != 0 {
		t.Fatalf("singleDeletes = %v, want 0 when DeleteBatch succeeds", tracker.singleDeletes)
	}
	gotDeleted := append([]string(nil), tracker.batchKeys[0]...)
	sort.Strings(gotDeleted)
	sort.Strings(wantDeleted)
	if strings.Join(gotDeleted, ",") != strings.Join(wantDeleted, ",") {
		t.Fatalf("DeleteBatch keys = %v, want %v", gotDeleted, wantDeleted)
	}
}

func TestPruneAutomationRunsBatchChunkingAndSingleDeleteFallback(t *testing.T) {
	t.Parallel()

	ctx, store, fsStore := newPostgresTestStoreWithObjects(t)
	now := time.Now().UTC()
	expiredAt := now.Add(-2 * time.Hour)
	liveAt := now.Add(24 * time.Hour)

	// 1. Seed 1005 unique expired artifacts + 1 shared artifact (expired + live)
	//    to exercise both >500 SQL IN chunking and >1000 DeleteBatch chunking.
	tracker := &trackingBatchObjectStore{base: fsStore}
	store.SetLogObjectStore(tracker)

	const totalUnique = 1005
	const sharedSHA = "shared_chunk_test_sha"

	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < totalUnique; i++ {
		sha := fmt.Sprintf("chunk_art_sha_%04d", i)
		if _, err := tx.ExecContext(ctx, `
			insert into automation_artifacts(id, account_id, run_id, root_run_id, folder, name, sha256, size_bytes, expires_at)
			values ($1, 'acct_acme', $2, $2, '/acme/payment', 'build.bin', $3, 16, $4)
		`, fmt.Sprintf("art_chunk_%04d", i), fmt.Sprintf("arun_chunk_%04d", i), sha, expiredAt); err != nil {
			_ = tx.Rollback()
			t.Fatalf("insert artifact %d: %v", i, err)
		}
		mustPutPGTestObject(t, ctx, fsStore, storage.AutomationArtifactObjectKey(sha))
	}
	if _, err := tx.ExecContext(ctx, `
		insert into automation_artifacts(id, account_id, run_id, root_run_id, folder, name, sha256, size_bytes, expires_at)
		values
			('art_shared_exp', 'acct_acme', 'arun_sh_1', 'arun_sh_1', '/acme/payment', 'shared.bin', $1, 16, $2),
			('art_shared_live', 'acct_acme', 'arun_sh_2', 'arun_sh_2', '/acme/payment', 'shared.bin', $1, 16, $3)
	`, sharedSHA, expiredAt, liveAt); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustPutPGTestObject(t, ctx, fsStore, storage.AutomationArtifactObjectKey(sharedSHA))

	if err := store.Automations().PruneAutomationRuns(ctx, now); err != nil {
		t.Fatalf("PruneAutomationRuns (chunked batch): %v", err)
	}
	if len(tracker.batchSizes) != 2 || tracker.batchSizes[0] != 1000 || tracker.batchSizes[1] != 5 {
		t.Fatalf("DeleteBatch chunk sizes = %v, want [1000 5]", tracker.batchSizes)
	}
	if len(tracker.singleDeletes) != 0 {
		t.Fatalf("singleDeletes = %d, want 0", len(tracker.singleDeletes))
	}
	if pgTestObjectExists(ctx, fsStore, storage.AutomationArtifactObjectKey("chunk_art_sha_0000")) ||
		pgTestObjectExists(ctx, fsStore, storage.AutomationArtifactObjectKey("chunk_art_sha_1004")) {
		t.Fatalf("expected all 1005 unique expired artifact objects to be deleted")
	}
	if !pgTestObjectExists(ctx, fsStore, storage.AutomationArtifactObjectKey(sharedSHA)) {
		t.Fatalf("expected shared artifact object %q to remain because live row still references it", sharedSHA)
	}

	// 2. Verify fallback to single Delete when object store does NOT implement ObjectBatchDeleter.
	single := &trackingSingleOnlyObjectStore{base: fsStore}
	store.SetLogObjectStore(single)

	const fallbackCacheSHA = "fallback_single_cache_sha"
	if err := store.Automations().PutAutomationCache(ctx, storage.AutomationCache{
		Account: "acme", Folder: "/acme/payment", Key: "fallback-exp", SHA256: fallbackCacheSHA, SizeBytes: 32, ExpiresAt: expiredAt,
	}); err != nil {
		t.Fatal(err)
	}
	fallbackKey := storage.AutomationCacheObjectKey("acme", fallbackCacheSHA)
	mustPutPGTestObject(t, ctx, fsStore, fallbackKey)

	if err := store.Automations().PruneAutomationRuns(ctx, now); err != nil {
		t.Fatalf("PruneAutomationRuns (single fallback): %v", err)
	}
	if len(single.singleDeletes) != 1 || single.singleDeletes[0] != fallbackKey {
		t.Fatalf("singleDeletes = %v, want [%s]", single.singleDeletes, fallbackKey)
	}
	if pgTestObjectExists(ctx, fsStore, fallbackKey) {
		t.Fatalf("expected fallback cache object %q to be deleted", fallbackKey)
	}
}
