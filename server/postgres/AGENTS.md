# Storage & Migrations Agent Guide (`internal/postgres/`)

Scoped rules and commands for PostgreSQL, MySQL 8, and TiDB storage and SQL migrations.

## Layout

- One file per store: `auth_store.go`, `slice_store.go`, `check_store.go`, etc.
- Changeset store: `changeset_store.go` alongside `changeset_submit.go`, `changeset_publish*.go`, `changeset_patchset.go`, `changeset_requirements.go`, `stack_*.go`, `path_heads.go`, `path_bases.go`, `entity_*.go`.
- Repository store: `repository_store.go` alongside `commit_*.go`, `materialized_heads.go`, `tree_reads.go`.
- In-memory mirrors used by `service/` unit tests live in `internal/storage/memory/`. Keep interfaces and behaviors aligned when changing store contracts.

## Dual Migration Parity (`0080+`)

- Legacy migrations `0001..0079` were squashed into `0001_baseline.sql` (guarded by `legacySquashFinalMarker` on existing DBs).
- Every new schema change MUST add identically named `0080+` migration files (e.g. `0081_<slug>.sql`) to **both**:
  - `internal/postgres/migrations/` (PostgreSQL DDL)
  - `internal/postgres/migrations_mysql/` (MySQL 8 / TiDB DDL)
- Never put DDL in embedded Go string literals.
- Parity is enforced offline by `TestPostgresAndMySQLMigrationsParity` in `migrations_test.go`.
- Full checklist & MySQL/TiDB DDL pitfalls: `.agents/skills/sql-migration/SKILL.md`.

## Dialect Portability (`internal/sqldb/`)

- Write parameterized queries with PostgreSQL-style `$1..$N` placeholders; `internal/sqldb` rebinds them (including repeated placeholders) to `?` on MySQL/TiDB via `Dialect.Rebind`.
- Use `sqldb.Dialect` helpers instead of hardcoding engine-specific syntax:
  - Row locks: `Dialect.RowLock(sqldb.RowLockUpdate | RowLockNoKeyUpdate | RowLockSkipLocked | RowLockKeyShare)` and check `SupportsSkipLocked()`.
  - Feature gates: `SupportsReturning()`, `SupportsTransactionalDDL()`, `SupportsArrayParams()` (do not assume `= ANY($1)` or `UNNEST` works on MySQL/TiDB).
  - Error checks: classify driver errors via `sqldb.ErrorKind` (`ErrKindUniqueViolation`, `ErrKindForeignKeyViolation`, `ErrKindRetryable`), never raw pgx error strings alone.
- Keep commit rows lightweight: store root tree hashes in PostgreSQL and tree payloads in object storage.

## Scoped Test Commands

Run from `gitslice/`:

```bash
# Fast offline migration parity check (no DB needed)
go test -count=1 ./internal/postgres -run TestPostgresAndMySQLMigrationsParity

# Dialect rebinding, locking, and transaction helpers (no DB needed)
go test -count=1 ./internal/sqldb

# Real PostgreSQL store & migration tests (export directly; avoid quoted values in env.local)
GITSLICE_TEST_DATABASE_URL="postgres://postgres@127.0.0.1:5432/gitslice_test?sslmode=disable" \
  go test -count=1 ./internal/postgres -run TestMigrationsTrackedOncePreservesBlameSnapshots

# Full real PostgreSQL storage suite
GITSLICE_TEST_DATABASE_URL="postgres://..." go test -count=1 ./internal/postgres

# Real MySQL 8 / TiDB migration and conformance suite
GITSLICE_TEST_MYSQL_URL="mysql://root:gitslice@127.0.0.1:3306/gitslice_test" \
  go test -count=1 ./internal/postgres -run "TestNormalizeMySQLDSN|TestMySQL"
```

When changing submit, conflict detection, locking, or schema migrations, also run `GITSLICE_TEST_DATABASE_URL=... go test -count=1 ./tests/cli ./tests/rpc`.
