package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/storage"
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

func TestMigration0092BlameSnapshotsPathIndexValidForPostgresAndMySQL(t *testing.T) {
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

	pg := findMigration(loadMigrationsFor(defaultDialect), "0092_blame_snapshots_path_index.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	if !strings.Contains(pgJoined, "blame_snapshots_path_commit_idx") || !strings.Contains(pgJoined, "ON blame_snapshots (path, commit_id)") {
		t.Fatalf("postgres 0092_blame_snapshots_path_index.sql unexpected:\n%s", pgJoined)
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0092_blame_snapshots_path_index.sql")
	if len(my.statements) != 1 {
		t.Fatalf("mysql 0092_blame_snapshots_path_index.sql statements = %d, want 1", len(my.statements))
	}
	stmt := my.statements[0]
	upperSQL := strings.ToUpper(stmt)
	if strings.Contains(upperSQL, "IF NOT EXISTS") {
		t.Fatalf("mysql 0092_blame_snapshots_path_index.sql uses unsupported IF NOT EXISTS: %s", stmt)
	}
	if !strings.Contains(stmt, "blame_snapshots_path_commit_idx") || !strings.Contains(stmt, "ON blame_snapshots (path, commit_id)") {
		t.Fatalf("mysql 0092_blame_snapshots_path_index.sql unexpected:\n%s", stmt)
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
	// 0001..0079 before the squash (with post-baseline 0080+ already applied):
	// 0079_portable_columns.sql is present, 0001_baseline.sql is not yet recorded.
	if _, err := store.db.ExecContext(ctx, `delete from schema_migrations where filename = $1`, baselineMigrationName); err != nil {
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

func TestMigration0083PerAccountRefsValidForPostgresAndMySQL(t *testing.T) {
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

	my := findMigration(loadMigrationsFor(mysqlDialect), "0083_per_account_refs.sql")
	if len(my.statements) == 0 {
		t.Fatal("mysql 0083_per_account_refs.sql has no statements")
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql 0083_per_account_refs.sql statement %d is comment-only: %q", i, stmt)
		}
		upper := strings.ToUpper(strings.Join(sqlLines, " "))
		if upper == "DROP TABLE PATH_HEADS" {
			t.Fatalf("mysql 0083_per_account_refs.sql must use atomic RENAME TABLE swap, not DROP TABLE path_heads")
		}
	}
	joined := strings.Join(my.statements, ";\n")
	for _, want := range []string{
		"RENAME TABLE path_heads TO path_heads_old, path_heads_v2 TO path_heads",
		"DROP TABLE path_heads_old",
		"ADD CONSTRAINT path_heads_accepted_changeset_id_fkey",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("mysql 0083_per_account_refs.sql missing %q:\n%s", want, joined)
		}
	}
}

func TestMySQLMigration0083PopulatedPathHeadsUpgrade(t *testing.T) {
	rawURL := strings.TrimSpace(os.Getenv("GITSLICE_TEST_MYSQL_URL"))
	if rawURL == "" {
		t.Skip("GITSLICE_TEST_MYSQL_URL is not set")
	}
	ctx := context.Background()
	baseDSN, err := NormalizeMySQLDSN(rawURL)
	if err != nil {
		t.Fatalf("NormalizeMySQLDSN: %v", err)
	}
	baseCfg, err := mysql.ParseDSN(baseDSN)
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	adminDB, err := sql.Open("mysql", baseDSN)
	if err != nil {
		t.Fatalf("open mysql admin db: %v", err)
	}
	if err := adminDB.PingContext(ctx); err != nil {
		_ = adminDB.Close()
		t.Fatalf("ping mysql admin db: %v", err)
	}
	id, err := objectid.RandomID("gs")
	if err != nil {
		_ = adminDB.Close()
		t.Fatalf("RandomID: %v", err)
	}
	dbName := "test_m83_" + strings.ReplaceAll(id, "-", "_")
	if len(dbName) > 48 {
		dbName = dbName[:48]
	}
	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin", dbName)); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create test database %s: %v", dbName, err)
	}

	testCfg := *baseCfg
	testCfg.DBName = dbName
	isTiDB := strings.HasPrefix(strings.ToLower(rawURL), "tidb://")
	var store *DB
	if isTiDB {
		store, err = OpenTiDB(ctx, testCfg.FormatDSN())
	} else {
		store, err = OpenMySQL(ctx, testCfg.FormatDSN())
	}
	if err != nil {
		_, _ = adminDB.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		_ = adminDB.Close()
		t.Fatalf("open mysql/tidb: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		_, _ = adminDB.ExecContext(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		_ = adminDB.Close()
	})

	objectStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}
	store.SetTreeStore(treestore.New(objectStore))

	// Apply every MySQL migration prior to 0083_per_account_refs.sql.
	if err := store.ensureMigrationTables(ctx); err != nil {
		t.Fatalf("ensureMigrationTables: %v", err)
	}
	for _, m := range loadMigrationsFor(store.Dialect()) {
		if m.filename >= "0083_per_account_refs.sql" {
			break
		}
		if err := store.applyMigration(ctx, m); err != nil {
			t.Fatalf("pre-0083 migration %s: %v", m.filename, err)
		}
	}

	// A real pre-0083 database already had the initial bootstrap commit and
	// refs/global/main row before any accounts were provisioned.
	if _, err := store.db.ExecContext(ctx, `
		insert into commits (id, parent_ids, root_tree_id, author_subject_id, message, created_at, changed_paths, metadata)
		values ($1, '[]', 'tree_empty', 'system', 'Initial empty tree', now(), '[]', '{}')
	`, "sha256:base"); err != nil {
		t.Fatalf("seed bootstrap commit: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into refs (name, commit_id, version, updated_at, updated_by)
		values ($1, $2, 1, now(), 'system')
	`, DefaultTargetRef, "sha256:base"); err != nil {
		t.Fatalf("seed bootstrap global ref: %v", err)
	}

	// Populate legacy accounts, subjects, changesets, and path_heads rows.
	if _, err := store.db.ExecContext(ctx, `
		insert into accounts (id, slug, kind)
		values ($1, $2, $3)
	`, "acct_acme", "acme", "organization"); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into subjects (id, kind, display_name)
		values ($1, $2, $3)
	`, "user_alice", "user", "Alice"); err != nil {
		t.Fatalf("seed subject: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into changesets (
			id, authoring_account, authoring_slice, authoring_slice_id,
			author_subject_id, target_ref, base_commit_id, title, description,
			status, affected_paths, number
		)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
	`, "cs_pre83", "acme", "app", "slice_acme_app", "user_alice", DefaultTargetRef, "sha256:base", "Pre-83", "", "submitted", `["/acme/app/a.txt"]`, 1); err != nil {
		t.Fatalf("seed changeset: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
		insert into path_heads (path, `+"`exists`"+`, entry_fingerprint, blob_id, content_hash, mode, size, accepted_changeset_id, accepted_patchset_id)
		values
			($1, 1, $2, $3, $4, 420, 12, $5, $6),
			($7, 0, $8, null, null, null, null, null, null)
	`, "/acme/app/a.txt", "fp:a", "sha256:bloba", "sha256:hasha", "cs_pre83", "ps_1", "/acme/app/deleted.txt", "fp:del"); err != nil {
		t.Fatalf("seed path_heads: %v", err)
	}
	// Seed a check_runs row before applying 0088 to verify populated-table upgrade on MySQL/TiDB.
	if _, err := store.db.ExecContext(ctx, `
		insert into check_runs (id, changeset_id, patchset_id, check_name, daemon_id, provenance, attempt, status, duration_ms, started_at, finished_at)
		values ($1, $2, $3, $4, $5, 'ci', 1, 'passed', 1500, now(), now())
	`, "run_pre88_my", "cs_pre83", "ps_1", "unit", "daemon_pre88"); err != nil {
		t.Fatalf("seed pre-0088 check_run: %v", err)
	}

	// Run full Migrate() to apply 0083_per_account_refs.sql via atomic RENAME TABLE swap.
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate through 0083 failed: %v", err)
	}

	// 1. Existing rows must be preserved with target_ref='refs/global/main'.
	var gotRef, gotFP, gotCS string
	var gotExists bool
	if err := store.db.QueryRowContext(ctx, `
		select target_ref, `+"`exists`"+`, entry_fingerprint, coalesce(accepted_changeset_id, '')
		from path_heads
		where target_ref = $1 and path = $2
	`, DefaultTargetRef, "/acme/app/a.txt").Scan(&gotRef, &gotExists, &gotFP, &gotCS); err != nil {
		t.Fatalf("query migrated row a.txt: %v", err)
	}
	if gotRef != DefaultTargetRef || !gotExists || gotFP != "fp:a" || gotCS != "cs_pre83" {
		t.Fatalf("migrated row a.txt = (%q, %v, %q, %q), want (%q, true, fp:a, cs_pre83)", gotRef, gotExists, gotFP, gotCS, DefaultTargetRef)
	}
	var deletedCount int
	if err := store.db.QueryRowContext(ctx, `
		select count(*) from path_heads where target_ref = $1 and path = $2 and `+"`exists`"+` = 0
	`, DefaultTargetRef, "/acme/app/deleted.txt").Scan(&deletedCount); err != nil || deletedCount != 1 {
		t.Fatalf("migrated deleted row count = (%d, %v), want 1", deletedCount, err)
	}

	// 2. Temporary swap tables must not remain behind.
	var leftover int
	if err := store.db.QueryRowContext(ctx, `
		select count(*)
		from information_schema.tables
		where table_schema = database()
		  and table_name in ('path_heads_old', 'path_heads_v2')
	`).Scan(&leftover); err != nil || leftover != 0 {
		t.Fatalf("leftover swap tables = (%d, %v), want 0", leftover, err)
	}

	// 3. Composite PK (target_ref, path) permits same path under another target_ref.
	if _, err := store.db.ExecContext(ctx, `
		insert into path_heads (target_ref, path, `+"`exists`"+`, entry_fingerprint, accepted_changeset_id)
		values ($1, $2, 1, $3, $4)
	`, storage.AccountMainRef("acme"), "/acme/app/a.txt", "fp:a-acct", "cs_pre83"); err != nil {
		t.Fatalf("insert same path under per-account ref failed: %v", err)
	}

	// 4. FK path_heads_accepted_changeset_id_fkey must still be present and enforced.
	if _, err := store.db.ExecContext(ctx, `
		insert into path_heads (target_ref, path, `+"`exists`"+`, entry_fingerprint, accepted_changeset_id)
		values ($1, $2, 1, $3, $4)
	`, storage.AccountMainRef("acme"), "/acme/app/badfk.txt", "fp:bad", "cs_does_not_exist"); err == nil {
		t.Fatal("expected FK violation for nonexistent accepted_changeset_id, got nil")
	}

	// 5. accounts.default_target_ref defaulted to refs/global/main.
	var acctDefaultRef string
	if err := store.db.QueryRowContext(ctx, `select default_target_ref from accounts where id = $1`, "acct_acme").Scan(&acctDefaultRef); err != nil {
		t.Fatalf("query accounts.default_target_ref: %v", err)
	}
	if acctDefaultRef != DefaultTargetRef {
		t.Fatalf("accounts.default_target_ref = %q, want %q", acctDefaultRef, DefaultTargetRef)
	}

	// 6. Migration 0119 dropped legacy check_runs and created/extended v2 workflow_runs.
	var legacyExists int
	if err := store.db.QueryRowContext(ctx, `
		select count(*)
		from information_schema.tables
		where table_schema = database()
		  and table_name in ('check_runs', 'automation_runs', 'agent_daemons')
	`).Scan(&legacyExists); err != nil || legacyExists != 0 {
		t.Fatalf("expected 0 retired legacy tables after full Migrate(), got %d (err=%v)", legacyExists, err)
	}
	var v2Exists int
	if err := store.db.QueryRowContext(ctx, `
		select count(*)
		from information_schema.tables
		where table_schema = database()
		  and table_name in ('workflow_runs', 'runners', 'workflow_idempotency_keys')
	`).Scan(&v2Exists); err != nil || v2Exists != 3 {
		t.Fatalf("expected 3 v2 tables after full Migrate(), got %d (err=%v)", v2Exists, err)
	}
}

func TestMigration0088DaemonCreatedIndexValidForPostgresAndMySQL(t *testing.T) {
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

	pg := findMigration(loadMigrationsFor(defaultDialect), "0088_check_runs_daemon_created_idx.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	if !strings.Contains(pgJoined, "check_runs_daemon_created_idx") || !strings.Contains(pgJoined, "check_runs") {
		t.Fatalf("postgres 0088_check_runs_daemon_created_idx.sql missing expected index definition:\n%s", pgJoined)
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0088_check_runs_daemon_created_idx.sql")
	if len(my.statements) == 0 {
		t.Fatal("mysql 0088_check_runs_daemon_created_idx.sql has no statements")
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql 0088 statement %d is comment-only: %q", i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.Contains(upperSQL, "CREATE INDEX IF NOT EXISTS") {
			t.Fatalf("mysql 0088 uses unsupported CREATE INDEX IF NOT EXISTS: %s", stmt)
		}
		if strings.Contains(upperSQL, " WHERE ") {
			t.Fatalf("mysql 0088 uses unsupported partial index WHERE clause: %s", stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	if !strings.Contains(myJoined, "check_runs_daemon_created_idx") || !strings.Contains(myJoined, "check_runs") {
		t.Fatalf("mysql 0088_check_runs_daemon_created_idx.sql missing expected index definition:\n%s", myJoined)
	}
}

func TestMigration0088DaemonCreatedIndexAppliedAndUpgrade(t *testing.T) {
	databaseURL := os.Getenv("GITSLICE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set GITSLICE_TEST_DATABASE_URL to run Postgres migration tests")
	}
	ctx := context.Background()
	schema := "gitslice_m88_" + sanitizeSchemaName(t.Name()) + "_" + time.Now().Format("150405000000")
	createTestSchema(t, databaseURL, schema)
	store, err := Open(ctx, databaseURLWithSearchPath(t, databaseURL, schema))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		dropTestSchema(t, databaseURL, schema)
	})

	// Apply every migration prior to 0088_check_runs_daemon_created_idx.sql.
	if err := store.ensureMigrationTables(ctx); err != nil {
		t.Fatalf("ensureMigrationTables: %v", err)
	}
	for _, m := range loadMigrationsFor(store.Dialect()) {
		if m.filename >= "0088_check_runs_daemon_created_idx.sql" {
			break
		}
		if err := store.applyMigration(ctx, m); err != nil {
			t.Fatalf("pre-0088 migration %s: %v", m.filename, err)
		}
	}

	// Seed a check_runs row before applying 0088 to verify populated-table upgrade.
	if _, err := store.db.ExecContext(ctx, `
		insert into check_runs (id, changeset_id, patchset_id, check_name, daemon_id, provenance, attempt, status, duration_ms, started_at, finished_at)
		values ($1, $2, $3, $4, $5, 'ci', 1, 'passed', 1200, now(), now())
	`, "run_pre88_pg", "cs_pre88", "ps_pre88", "unit", "daemon_pre88"); err != nil {
		t.Fatalf("seed pre-0088 check_run: %v", err)
	}

	// Apply 0088 specifically and verify the index exists on populated check_runs,
	// then run full Migrate() through 0119 and verify legacy tables are dropped cleanly.
	for _, m := range loadMigrationsFor(store.Dialect()) {
		if m.filename == "0088_check_runs_daemon_created_idx.sql" {
			if err := store.applyMigration(ctx, m); err != nil {
				t.Fatalf("apply 0088 failed: %v", err)
			}
			break
		}
	}

	var exists bool
	if err := store.db.QueryRowContext(ctx, `
		select exists(
			select 1
			from pg_indexes
			where schemaname = current_schema()
			  and tablename = 'check_runs'
			  and indexname = 'check_runs_daemon_created_idx'
		)
	`).Scan(&exists); err != nil {
		t.Fatalf("check pg_indexes for check_runs_daemon_created_idx: %v", err)
	}
	if !exists {
		t.Fatal("expected check_runs_daemon_created_idx to exist on check_runs after 0088")
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("full Migrate() through 0119 failed: %v", err)
	}
	var legacyExists bool
	if err := store.db.QueryRowContext(ctx, `
		select exists(
			select 1 from information_schema.tables
			where table_schema = current_schema() and table_name = 'check_runs'
		)
	`).Scan(&legacyExists); err != nil || legacyExists {
		t.Fatalf("expected check_runs to be dropped by 0119, exists=%v err=%v", legacyExists, err)
	}
}

func TestMigration0089RunLogObjectKeyValidForPostgresAndMySQL(t *testing.T) {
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

	pg := findMigration(loadMigrationsFor(defaultDialect), "0089_run_log_object_key.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{"check_runs", "automation_runs", "log_object_key", "log_archived_seq"} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0089 missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0089_run_log_object_key.sql")
	if len(my.statements) != 4 {
		t.Fatalf("mysql 0089 statement count = %d, want 4", len(my.statements))
	}
	for i, stmt := range my.statements {
		upper := strings.ToUpper(stmt)
		if strings.Contains(upper, "IF NOT EXISTS") {
			t.Fatalf("mysql 0089 statement %d uses unsupported IF NOT EXISTS: %s", i, stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{"check_runs", "automation_runs", "log_object_key", "log_archived_seq"} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql 0089 missing %q:\n%s", want, myJoined)
		}
	}
}

func TestMigration0091SQLStorageOffloadValidForPostgresAndMySQL(t *testing.T) {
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

	pg := findMigration(loadMigrationsFor(defaultDialect), "0091_sql_storage_offload.sql")
	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{"blame_snapshots", "object_key", "patchsets", "payload_object_key", "automation_runs", "spec_object_key", "data_object_key"} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres 0091 missing %q:\n%s", want, pgJoined)
		}
	}

	my := findMigration(loadMigrationsFor(mysqlDialect), "0091_sql_storage_offload.sql")
	if len(my.statements) != 4 {
		t.Fatalf("mysql 0091 statement count = %d, want 4", len(my.statements))
	}
	for i, stmt := range my.statements {
		if strings.Contains(strings.ToUpper(stmt), "IF NOT EXISTS") {
			t.Fatalf("mysql 0091 statement %d uses unsupported IF NOT EXISTS: %s", i, stmt)
		}
	}
	myJoined := strings.Join(my.statements, ";\n")
	for _, want := range []string{"blame_snapshots", "object_key", "patchsets", "payload_object_key", "automation_runs", "spec_object_key", "data_object_key"} {
		if !strings.Contains(myJoined, want) {
			t.Fatalf("mysql 0091 missing %q:\n%s", want, myJoined)
		}
	}
}

func TestMigration0090LegacyBYOACleanupValidForPostgresAndMySQL(t *testing.T) {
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

	const filename = "0090_cleanup_legacy_byoa_conversations.sql"
	pg := findMigration(loadMigrationsFor(defaultDialect), filename)
	my := findMigration(loadMigrationsFor(mysqlDialect), filename)

	pgJoined := strings.Join(pg.statements, ";\n")
	for _, want := range []string{
		"DROP TABLE IF EXISTS agent_conversation_events",
		"DROP TABLE IF EXISTS agent_conversations",
		"DROP INDEX IF EXISTS patchsets_conversation_idx",
		"DROP COLUMN IF EXISTS authoring_conversation_id",
		"DROP COLUMN IF EXISTS authoring_conversation_seq",
		"DELETE FROM api_keys WHERE conversation_id <> ''",
	} {
		if !strings.Contains(pgJoined, want) {
			t.Fatalf("postgres %s missing %q:\n%s", filename, want, pgJoined)
		}
	}

	if len(my.statements) == 0 {
		t.Fatalf("mysql %s has no statements", filename)
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql %s statement %d is comment-only: %q", filename, i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.Contains(upperSQL, "DROP INDEX IF EXISTS") {
			t.Fatalf("mysql %s uses unsupported DROP INDEX IF EXISTS: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, "DROP COLUMN IF EXISTS") {
			t.Fatalf("mysql %s uses unsupported DROP COLUMN IF EXISTS: %s", filename, stmt)
		}
	}
	if !isMySQLDDLAlreadyExists(&mysql.MySQLError{Number: 1091}) {
		t.Fatal("expected MySQL error 1091 (ER_CANT_DROP_FIELD_OR_KEY) to be treated as idempotent")
	}
}

func TestMigration0090LegacyBYOACleanupApplied(t *testing.T) {
	databaseURL := os.Getenv("GITSLICE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("GITSLICE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	schema := "gitslice_m90_" + sanitizeSchemaName(t.Name()) + "_" + time.Now().Format("150405000000")
	createTestSchema(t, databaseURL, schema)
	store, err := Open(ctx, databaseURLWithSearchPath(t, databaseURL, schema))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		_ = store.Close()
		dropTestSchema(t, databaseURL, schema)
	})

	if err := store.ensureMigrationTables(ctx); err != nil {
		t.Fatalf("ensureMigrationTables: %v", err)
	}
	for _, m := range loadMigrationsFor(store.Dialect()) {
		if m.filename >= "0090_cleanup_legacy_byoa_conversations.sql" {
			break
		}
		if err := store.applyMigration(ctx, m); err != nil {
			t.Fatalf("pre-0090 migration %s: %v", m.filename, err)
		}
	}

	// Seed legacy BYOA tables, per-conversation child API key, normal API key,
	// and legacy conversation_id references on changesets/patchsets.
	for _, q := range []string{
		`insert into subjects (id, kind, display_name) values ('sub_m90', 'user', 'M90 User')`,
		`insert into agent_daemons (id, subject_id, account, name) values ('daemon_m90', 'sub_m90', 'm90user', 'runner')`,
		`insert into agent_conversations (id, daemon_id, subject_id, slice_id) values ('cv_legacy_1', 'daemon_m90', 'sub_m90', 'slice_m90')`,
		`insert into agent_conversation_events (id, conversation_id, seq, role, type, text) values ('ev_legacy_1', 'cv_legacy_1', 1, 'user', 'message', 'old prompt')`,
		`insert into api_keys (id, subject_id, name, token_hash, conversation_id) values ('key_keep', 'sub_m90', 'personal', 'hash_keep', '')`,
		`insert into api_keys (id, subject_id, name, token_hash, parent_key_id, conversation_id) values ('key_legacy_conv', 'sub_m90', 'conv child', 'hash_conv', 'key_keep', 'cv_legacy_1')`,
	} {
		if _, err := store.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed pre-0090 data (%s): %v", q, err)
		}
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate through 0090 failed: %v", err)
	}

	// Both legacy BYOA tables must be dropped.
	for _, tbl := range []string{"agent_conversations", "agent_conversation_events"} {
		var exists bool
		if err := store.db.QueryRowContext(ctx, `
			select exists(
				select 1 from information_schema.tables
				where table_schema = current_schema() and table_name = $1
			)
		`, tbl).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", tbl, err)
		}
		if exists {
			t.Fatalf("expected legacy table %s to be dropped", tbl)
		}
	}

	// Legacy authoring_conversation_* columns on patchsets must be dropped.
	for _, col := range []string{"authoring_conversation_id", "authoring_conversation_seq"} {
		var exists bool
		if err := store.db.QueryRowContext(ctx, `
			select exists(
				select 1 from information_schema.columns
				where table_schema = current_schema() and table_name = 'patchsets' and column_name = $1
			)
		`, col).Scan(&exists); err != nil {
			t.Fatalf("check column patchsets.%s: %v", col, err)
		}
		if exists {
			t.Fatalf("expected legacy column patchsets.%s to be dropped", col)
		}
	}

	// Legacy per-conversation API key must be deleted, while normal API key remains.
	var keepCount, convKeyCount int
	if err := store.db.QueryRowContext(ctx, `select count(*) from api_keys where id = 'key_keep'`).Scan(&keepCount); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `select count(*) from api_keys where id = 'key_legacy_conv'`).Scan(&convKeyCount); err != nil {
		t.Fatal(err)
	}
	if keepCount != 1 || convKeyCount != 0 {
		t.Fatalf("api_keys cleanup mismatch: keep=%d legacy_conv=%d", keepCount, convKeyCount)
	}
}

func TestMigration0119DropLegacyValidForPostgresAndMySQL(t *testing.T) {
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

	const filename = "0119_drop_legacy_automations_and_checks.sql"
	pg := findMigration(loadMigrationsFor(defaultDialect), filename)
	my := findMigration(loadMigrationsFor(mysqlDialect), filename)

	if len(pg.statements) == 0 || len(my.statements) == 0 {
		t.Fatalf("%s has empty statements (pg=%d my=%d)", filename, len(pg.statements), len(my.statements))
	}
	for i, stmt := range my.statements {
		var sqlLines []string
		for _, line := range strings.Split(stmt, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "--") {
				sqlLines = append(sqlLines, trimmed)
			}
		}
		if len(sqlLines) == 0 {
			t.Fatalf("mysql %s statement %d is comment-only: %q", filename, i, stmt)
		}
		upperSQL := strings.ToUpper(strings.Join(sqlLines, " "))
		if strings.Contains(upperSQL, "ADD COLUMN IF NOT EXISTS") {
			t.Fatalf("mysql %s uses unsupported ADD COLUMN IF NOT EXISTS: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, "CREATE INDEX IF NOT EXISTS") {
			t.Fatalf("mysql %s uses unsupported CREATE INDEX IF NOT EXISTS: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, "DROP COLUMN IF EXISTS") {
			t.Fatalf("mysql %s uses unsupported DROP COLUMN IF EXISTS: %s", filename, stmt)
		}
		if strings.Contains(upperSQL, "JSONB") {
			t.Fatalf("mysql %s uses unsupported JSONB: %s", filename, stmt)
		}
	}
	for _, want := range []string{
		"workflow_idempotency_keys",
		"callback_token_hash",
		"DROP TABLE IF EXISTS automation_runs",
		"DROP TABLE IF EXISTS check_runs",
		"DROP TABLE IF EXISTS check_results",
		"DROP TABLE IF EXISTS agent_daemons",
		"DROP TABLE IF EXISTS webhook_events",
	} {
		if !strings.Contains(strings.Join(pg.statements, ";\n"), want) {
			t.Fatalf("postgres %s missing %q", filename, want)
		}
		if !strings.Contains(strings.Join(my.statements, ";\n"), want) {
			t.Fatalf("mysql %s missing %q", filename, want)
		}
	}
}
