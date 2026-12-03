package postgres

import (
	"context"
	"embed"
	"fmt"
	"sort"
	"strings"
)

const migrationLockName = "default"

func (d *DB) Migrate(ctx context.Context) error {
	// Each migration runs in its own transaction, serialized by a row lock on
	// schema_migration_locks so two migrate runs never apply the same file twice.
	// Using a standard row lock (rather than a PostgreSQL advisory lock) stays
	// portable across distributed SQL engines and releases automatically on
	// commit/rollback behind transaction-mode poolers.
	if err := d.ensureMigrationTables(ctx); err != nil {
		return err
	}
	for _, m := range loadMigrations() {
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
	ddls := []string{
		`create table if not exists schema_migrations(
			filename text primary key,
			applied_at timestamptz not null default now()
		)`,
		`create table if not exists schema_migration_locks(
			name text primary key
		)`,
	}
	for _, stmt := range ddls {
		if _, err := d.db.ExecContext(ctx, stmt); err != nil && !isUniqueViolation(err) {
			return err
		}
	}
	_, err := d.db.ExecContext(ctx, `
		insert into schema_migration_locks(name)
		values ($1)
		on conflict (name) do nothing
	`, migrationLockName)
	return err
}

func (d *DB) applyMigration(ctx context.Context, m sqlMigration) error {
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

//go:embed migrations/*.sql
var migrationFS embed.FS

type sqlMigration struct {
	filename   string
	statements []string
}

func loadMigrations() []sqlMigration {
	entries, err := migrationFS.ReadDir("migrations")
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
		raw, err := migrationFS.ReadFile("migrations/" + name)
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
