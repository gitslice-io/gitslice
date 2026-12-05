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

func TestMigration0082ScalingIndexesValidForPostgresAndMySQL(t *testing.T) {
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

	pg := findMigration(loadMigrationsFor(defaultDialect), "0082_scaling_indexes.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"idx_current_path_entities_automations_yaml",
		"%/.gitslice/automations.yaml",
		"idx_path_heads_accepted_changeset",
		"idx_blobs_missing_git_blob_id",
		"DROP INDEX IF EXISTS idx_current_path_entities_ref_prefix",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0082_scaling_indexes.sql missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0082_scaling_indexes.sql")
	if len(my.statements) == 0 {
		t.Fatal("mysql 0082_scaling_indexes.sql has no statements")
	}
	for i, stmt := range my.statements {
		// Guard against trailing comment-only chunks which MySQL rejects (1065).
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql 0082_scaling_indexes.sql statement %d is comment-only: %q", i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		// MySQL 8.0 rejects CREATE INDEX IF NOT EXISTS and DROP INDEX IF EXISTS.
		if strings.Contains(upperSQL, "CREATE INDEX IF NOT EXISTS") {
			t.Fatalf("mysql 0082_scaling_indexes.sql uses unsupported CREATE INDEX IF NOT EXISTS: %s", stmt)
		}
		if strings.Contains(upperSQL, "DROP INDEX") {
			t.Fatalf("mysql 0082_scaling_indexes.sql uses non-idempotent DROP INDEX: %s", stmt)
		}
		if strings.Contains(upperSQL, " WHERE ") {
			t.Fatalf("mysql 0082_scaling_indexes.sql uses unsupported partial index WHERE clause: %s", stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"idx_path_heads_accepted_changeset ON path_heads (accepted_changeset_id)",
		"idx_blobs_missing_git_blob_id ON blobs (state, git_blob_id, created_at, id)",
	} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql 0082_scaling_indexes.sql missing %q:\n%s", want, myJoined)
		}
	}
}

func TestMigration0082ScalingIndexesApplied(t *testing.T) {
	ctx, store := newPostgresTestStore(t)

	checkIndex := func(name string, wantExists bool) {
		t.Helper()
		var exists bool
		err := store.db.QueryRowContext(ctx, `
			select exists(
				select 1
				from pg_indexes
				where schemaname = current_schema()
				  and indexname = $1
			)
		`, name).Scan(&exists)
		if err != nil {
			t.Fatalf("check index %s: %v", name, err)
		}
		if exists != wantExists {
			t.Fatalf("index %s exists = %v, want %v", name, exists, wantExists)
		}
	}

	checkIndex("idx_current_path_entities_automations_yaml", true)
	checkIndex("idx_path_heads_accepted_changeset", true)
	checkIndex("idx_blobs_missing_git_blob_id", true)
	checkIndex("idx_current_path_entities_ref_prefix", false)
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
