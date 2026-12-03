package postgres

import (
	"sync"
	"testing"

	"gitslice.io/gitslice/internal/storage"
)

func TestMigrationsTrackedOncePreservesBlameSnapshots(t *testing.T) {
	ctx, store := newPostgresTestStore(t)

	snapshot := storage.BlameSnapshot{
		CommitID:    "sha256:keep",
		Path:        "/acme/payment/keep.go",
		ContentHash: "sha256:keepcontent",
		Owners:      []string{"sha256:keep"},
	}
	if err := store.Blames().PutBlameSnapshot(ctx, snapshot); err != nil {
		t.Fatal(err)
	}

	// A second Migrate (a restart or deploy) skips applied migrations, so
	// 0042_clear_blame_snapshots.sql does not run again.
	if err := store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := store.Blames().BlameSnapshots(ctx, []string{"sha256:keep"})
	if err != nil {
		t.Fatal(err)
	}
	if got["sha256:keep"]["/acme/payment/keep.go"] == nil {
		t.Fatalf("blame snapshot wiped on second Migrate(): %+v", got)
	}

	var applied int
	if err := store.db.QueryRowContext(ctx, `select count(*) from schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if want := len(loadMigrations()); applied != want {
		t.Fatalf("schema_migrations has %d rows, want %d", applied, want)
	}
}

func TestMigrateConcurrentRunsApplyOnce(t *testing.T) {
	ctx, store := newPostgresTestStore(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- store.Migrate(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// The row lock on schema_migration_locks is transaction-scoped: once
	// Migrate finishes, another transaction can lock it immediately without waiting.
	lockTx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lockTx.Rollback()
	var name string
	if err := lockTx.QueryRowContext(ctx, `select name from schema_migration_locks where name = $1 for update nowait`, migrationLockName).Scan(&name); err != nil {
		t.Fatalf("expected schema_migration_locks row to be unlocked after Migrate: %v", err)
	}
	if err := lockTx.Commit(); err != nil {
		t.Fatal(err)
	}
}
