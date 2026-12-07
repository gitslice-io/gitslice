package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-sql-driver/mysql"

	"gitslice.io/gitslice/server/internal/sqldb"
)

const (
	migrationLockName = "default"
	// baselineMigrationName is the squashed schema equivalent to legacy
	// migrations 0001_init.sql through 0079_portable_columns.sql. Add future
	// incremental migrations starting at 0080_<name>.sql so they sort cleanly
	// after both the squashed baseline and legacy migration records.
	baselineMigrationName   = "0001_baseline.sql"
	legacySquashFinalMarker = "0079_portable_columns.sql"
)

func (d *DB) Migrate(ctx context.Context) error {
	// Each migration runs serialized across replicas. PostgreSQL runs DDL inside
	// a transaction guarded by a row lock on schema_migration_locks; MySQL/TiDB
	// implicitly commit on DDL, so migrations serialize on a session lock (where
	// supported) and record completion idempotently.
	if err := d.ensureMigrationTables(ctx); err != nil {
		return err
	}
	for _, m := range loadMigrationsFor(d.Dialect()) {
		if err := d.applyMigration(ctx, m); err != nil {
			return fmt.Errorf("migration %s: %w", m.filename, err)
		}
	}

	if d.repository.trees != nil {
		if err := d.repository.trees.EnsureEmptyRoot(ctx); err != nil {
			return err
		}
	}
	return d.seedBootstrap(ctx)
}

func (d *DB) ensureMigrationTables(ctx context.Context) error {
	var ddls []string
	if isMySQLDialect(d.Dialect()) {
		ddls = []string{
			`create table if not exists schema_migrations(
				filename varchar(255) primary key,
				applied_at datetime(6) not null default current_timestamp(6)
			) engine=InnoDB default charset=utf8mb4 collate=utf8mb4_bin`,
			`create table if not exists schema_migration_locks(
				name varchar(128) primary key
			) engine=InnoDB default charset=utf8mb4 collate=utf8mb4_bin`,
		}
	} else {
		ddls = []string{
			`create table if not exists schema_migrations(
				filename text primary key,
				applied_at timestamptz not null default now()
			)`,
			`create table if not exists schema_migration_locks(
				name text primary key
			)`,
		}
	}
	for _, stmt := range ddls {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil && !isUniqueViolation(err) && !isMySQLDDLAlreadyExists(err) {
			return err
		}
	}
	lockSQL := d.Dialect().UpsertDoNothingSQL("schema_migration_locks", []string{"name"}, []string{"name"}, 1)
	_, err := d.db.ExecContext(ctx, lockSQL, migrationLockName)
	return err
}

func (d *DB) applyMigration(ctx context.Context, m sqlMigration) error {
	if !d.Dialect().SupportsTransactionalDDL() {
		return d.applyMigrationNonTransactional(ctx, m)
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var lockedName string
	if err := tx.QueryRowContext(ctx, `select name from schema_migration_locks where name = $1 for update`, migrationLockName).Scan(&lockedName); err != nil {
		return err
	}
	var applied bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from schema_migrations where filename = $1)`, m.filename).Scan(&applied); err != nil {
		return err
	}
	if applied {
		return nil
	}
	if m.filename == baselineMigrationName {
		var hasLegacyFinal bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from schema_migrations where filename = $1)`, legacySquashFinalMarker).Scan(&hasLegacyFinal); err != nil {
			return err
		}
		if hasLegacyFinal {
			if _, err := tx.ExecContext(ctx, `insert into schema_migrations(filename) values ($1)`, m.filename); err != nil {
				return err
			}
			return tx.Commit()
		}
		var existingCount int
		if err := tx.QueryRowContext(ctx, `select count(*) from schema_migrations`).Scan(&existingCount); err != nil {
			return err
		}
		if existingCount > 0 {
			return fmt.Errorf("database has %d legacy schema_migrations rows without %s; upgrade through %s before applying squashed %s", existingCount, legacySquashFinalMarker, legacySquashFinalMarker, baselineMigrationName)
		}
	}
	for _, stmt := range m.statements {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `insert into schema_migrations(filename) values ($1)`, m.filename); err != nil {
		return err
	}
	return tx.Commit()
}

func (d *DB) applyMigrationNonTransactional(ctx context.Context, m sqlMigration) error {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	// Acquire a MySQL/TiDB advisory lock scoped to the current database so
	// concurrent migrations do not race on non-transactional DDL.
	var lockAcquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, `select get_lock(concat('gitslice_migrate:', coalesce(database(), '')), 60)`).Scan(&lockAcquired); err == nil && lockAcquired.Valid {
		defer func() {
			_, _ = conn.ExecContext(context.Background(), `select release_lock(concat('gitslice_migrate:', coalesce(database(), '')))`)
		}()
	}

	var applied bool
	if err := conn.QueryRowContext(ctx, `select exists(select 1 from schema_migrations where filename = $1)`, m.filename).Scan(&applied); err != nil {
		return err
	}
	if applied {
		return nil
	}
	for _, stmt := range m.statements {
		if _, err := conn.ExecContext(ctx, stmt); err != nil && !isMySQLDDLAlreadyExists(err) {
			return err
		}
	}
	insertSQL := d.Dialect().UpsertDoNothingSQL("schema_migrations", []string{"filename"}, []string{"filename"}, 1)
	_, err = conn.ExecContext(ctx, insertSQL, m.filename)
	return err
}

func isMySQLDDLAlreadyExists(err error) bool {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	switch mysqlErr.Number {
	case 1050, // ER_TABLE_EXISTS_ERROR
		1060, // ER_DUP_FIELDNAME
		1061, // ER_DUP_KEYNAME
		1022, // ER_DUP_KEY
		1091, // ER_CANT_DROP_FIELD_OR_KEY (already dropped on retry)
		1826: // ER_FK_DUP_NAME
		return true
	default:
		return false
	}
}

//go:embed migrations/*.sql
var migrationFS embed.FS

//go:embed migrations_mysql/*.sql
var mysqlMigrationFS embed.FS

type sqlMigration struct {
	filename   string
	statements []string
}

func loadMigrations() []sqlMigration {
	return loadMigrationsFor(defaultDialect)
}

func loadMigrationsFor(dialect sqldb.Dialect) []sqlMigration {
	fsys := migrationFS
	dir := "migrations"
	if isMySQLDialect(dialect) {
		fsys = mysqlMigrationFS
		dir = "migrations_mysql"
	}
	entries, err := fsys.ReadDir(dir)
	if err != nil {
		panic(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	out := make([]sqlMigration, 0, len(names))
	for _, name := range names {
		raw, err := fsys.ReadFile(dir + "/" + name)
		if err != nil {
			panic(err)
		}
		var statements []string
		for _, stmt := range strings.Split(string(raw), ";") {
			stmt = strings.TrimSpace(stmt)
			if stmt != "" {
				statements = append(statements, stmt)
			}
		}
		out = append(out, sqlMigration{filename: name, statements: statements})
	}
	return out
}
