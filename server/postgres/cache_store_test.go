package postgres

import (
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestMigration0102BuildCachesValidForPostgresAndMySQL(t *testing.T) {
	findMigration := func(list []sqlMigration, name string) sqlMigration {
		t.Helper()
		for _, m := range list {
			if m.filename == name {
				return m
			}
		}
		t.Fatalf("migration %s not found", name)
		return sqlMigration{}
	}

	pg := findMigration(loadMigrationsFor(defaultDialect), "0102_build_caches.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS build_cache_snapshots",
		"idx_build_cache_snapshots_resolve",
		"idx_build_cache_snapshots_scope_created",
		"idx_build_cache_snapshots_expires",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0102_build_caches.sql missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0102_build_caches.sql")
	if len(my.statements) != 1 {
		t.Fatalf("mysql 0102_build_caches.sql statements = %d, want 1", len(my.statements))
	}
	stmt := my.statements[0]
	upper := strings.ToUpper(stmt)
	if strings.Contains(upper, "CREATE INDEX IF NOT EXISTS") {
		t.Fatalf("mysql 0102_build_caches.sql uses unsupported CREATE INDEX IF NOT EXISTS: %s", stmt)
	}
	if strings.Contains(upper, "TIMESTAMPTZ") || strings.Contains(upper, "TIMESTAMP WITH TIME ZONE") {
		t.Fatalf("mysql 0102_build_caches.sql uses PostgreSQL-only timestamp type: %s", stmt)
	}
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS build_cache_snapshots",
		"INDEX idx_build_cache_snapshots_resolve",
		"INDEX idx_build_cache_snapshots_scope_created",
		"INDEX idx_build_cache_snapshots_expires",
		"ENGINE=InnoDB",
	} {
		if !strings.Contains(stmt, want) {
			t.Fatalf("mysql 0102_build_caches.sql missing %q:\n%s", want, stmt)
		}
	}
}

func TestPostgresCacheStoreLifecycle(t *testing.T) {
	ctx, store := newPostgresTestStore(t)
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	ref := &corev1.SliceRef{Account: "acme", Slice: "app"}

	c1, err := store.Caches().CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:            "acme",
		SliceID:            "sl_pg_1",
		Slice:              ref,
		MountName:          "cargo-target",
		Key:                "rust-linux-amd64-aaa",
		Scope:              storage.CacheScopeMain,
		RootTreeID:         "tree_pg_1",
		TotalBytes:         1234,
		FileCount:          12,
		RetentionSeconds:   3600,
		MaxSnapshots:       2,
		CreatedBySubjectID: "subj_pg",
		Now:                t0,
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #1: %v", err)
	}
	c2, err := store.Caches().CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:            "acme",
		SliceID:            "sl_pg_1",
		Slice:              ref,
		MountName:          "cargo-target",
		Key:                "rust-linux-amd64-bbb",
		Scope:              storage.CacheScopeMain,
		RootTreeID:         "tree_pg_2",
		TotalBytes:         5678,
		FileCount:          34,
		RetentionSeconds:   7200,
		MaxSnapshots:       2,
		CreatedBySubjectID: "subj_pg",
		Now:                t0.Add(10 * time.Second),
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #2: %v", err)
	}

	res, err := store.Caches().ResolveCache(ctx, storage.ResolveCacheInput{
		SliceID:      "sl_pg_1",
		MountName:    "cargo-target",
		Key:          "rust-linux-amd64-missing",
		FallbackKeys: []string{"rust-linux-amd64-"},
		Scopes:       []string{storage.CacheScopeMain},
		Now:          t0.Add(20 * time.Second),
	})
	if err != nil || !res.Hit || res.ExactMatch || res.Snapshot.GetId() != c2.Snapshot.GetId() {
		t.Fatalf("fallback ResolveCache = %+v, err=%v", res, err)
	}

	c3, err := store.Caches().CommitCacheSnapshot(ctx, storage.CommitCacheSnapshotInput{
		Account:          "acme",
		SliceID:          "sl_pg_1",
		Slice:            ref,
		MountName:        "cargo-target",
		Key:              "rust-linux-amd64-ccc",
		Scope:            storage.CacheScopeMain,
		RootTreeID:       "tree_pg_3",
		RetentionSeconds: 7200,
		MaxSnapshots:     2,
		Now:              t0.Add(25 * time.Second),
	})
	if err != nil {
		t.Fatalf("CommitCacheSnapshot #3: %v", err)
	}
	if c3.EvictedOverflowCount != 1 {
		t.Fatalf("EvictedOverflowCount = %d, want 1", c3.EvictedOverflowCount)
	}
	if _, err := store.Caches().GetCacheSnapshot(ctx, "sl_pg_1", c1.Snapshot.GetId()); err == nil {
		t.Fatal("expected evicted c1 to be deleted")
	}

	trees, err := store.Caches().ListLiveCacheRootTrees(ctx, t0.Add(30*time.Second))
	if err != nil {
		t.Fatalf("ListLiveCacheRootTrees: %v", err)
	}
	if !reflect.DeepEqual(trees, []string{"tree_pg_2", "tree_pg_3"}) {
		t.Fatalf("ListLiveCacheRootTrees = %v, want [tree_pg_2 tree_pg_3]", trees)
	}
}
