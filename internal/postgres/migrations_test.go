package postgres

import (
	"reflect"
	"strings"
	"sync"
	"testing"

	"gitslice.io/gitslice/internal/storage"
)

func TestPostgresAndMySQLMigrationsParity(t *testing.T) {
	pg := loadMigrationsFor(defaultDialect)
	my := loadMigrationsFor(mysqlDialect)
	pgNames := make([]string, len(pg))
	for i, m := range pg {
		pgNames[i] = m.filename
	}
	myNames := make([]string, len(my))
	for i, m := range my {
		myNames[i] = m.filename
	}
	if !reflect.DeepEqual(pgNames, myNames) {
		t.Fatalf("migrations/ and migrations_mysql/ diverged:\n  postgres: %v\n  mysql:    %v\nEvery SQL migration must exist in both directories (see AGENTS.md).", pgNames, myNames)
	}
}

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

	// A second Migrate (a restart or deploy) skips applied migrations and
	// preserves existing data.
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

func TestMigrateSkipsSquashedBaselineOnUpgradedLegacyDatabase(t *testing.T) {
	ctx, store := newPostgresTestStore(t)

	// Simulate an existing production DB that was upgraded through legacy
	// 0001..0079 before the squash: 0079_portable_columns.sql is present,
	// 0001_baseline.sql is not yet recorded.
	if _, err := store.db.ExecContext(ctx, `delete from schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into schema_migrations(filename)
		values ('0001_init.sql'), ($1)
	`, legacySquashFinalMarker); err != nil {
		t.Fatal(err)
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate on upgraded legacy DB failed: %v", err)
	}
	var recorded bool
	if err := store.db.QueryRowContext(ctx, `select exists(select 1 from schema_migrations where filename = $1)`, baselineMigrationName).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	if !recorded {
		t.Fatalf("expected %s to be marked applied on upgraded legacy DB", baselineMigrationName)
	}

	// An incomplete legacy DB (pre-0079) must fail loudly instead of colliding
	// with existing constraints.
	if _, err := store.db.ExecContext(ctx, `delete from schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `insert into schema_migrations(filename) values ('0001_init.sql')`); err != nil {
		t.Fatal(err)
	}
	err := store.Migrate(ctx)
	if err == nil || !strings.Contains(err.Error(), legacySquashFinalMarker) {
		t.Fatalf("expected legacy upgrade guard error mentioning %s, got %v", legacySquashFinalMarker, err)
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
