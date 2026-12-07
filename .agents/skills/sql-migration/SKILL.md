---
name: sql-migration
description: Add dual PostgreSQL and MySQL/TiDB SQL migrations (0080+) with dialect portability and parity verification.
---

# SQL Migration Checklist

Use this skill for any relational schema change in `server/postgres/`. Never put DDL in Go string literals.

## 1. Check Next Migration Number

Legacy migrations `0001..0079` were squashed into `0001_baseline.sql`. All new migrations are numbered `0080+`:

```bash
ls server/postgres/migrations | tail -n 5
ls server/postgres/migrations_mysql | tail -n 5
```

## 2. Create Matching Files in BOTH Directories

Add identically named `NNNN_<slug>.sql` files to:
- `server/postgres/migrations/NNNN_<slug>.sql` (PostgreSQL)
- `server/postgres/migrations_mysql/NNNN_<slug>.sql` (MySQL 8 / TiDB)

### MySQL 8 / TiDB DDL Pitfalls to Avoid

- Do not use `TEXT` in primary keys or `UNIQUE`/composite indexes without key lengths — use bounded `VARCHAR(...)` matching `0001_baseline.sql` conventions.
- Replace PostgreSQL-only types: `TIMESTAMPTZ` -> `DATETIME(6)` / `TIMESTAMP(6)`, `JSONB` -> `JSON` or `LONGTEXT`, `BYTEA` -> `LONGBLOB`, `BOOLEAN` -> `BOOLEAN` (TINYINT(1)).
- Do not rely on transactional DDL (`SupportsTransactionalDDL()` is false on MySQL/TiDB) — keep statements idempotent where possible (`CREATE TABLE IF NOT EXISTS`, etc.).
- Avoid partial indexes (`WHERE ...`) and `GIN` indexes in `migrations_mysql/`.

## 3. Keep Stores & In-Memory Mirrors Portable

- Write Go SQL queries with `$1..$N` placeholders; let `server/internal/sqldb` rebind to `?` on MySQL/TiDB.
- Use `sqldb.Dialect` helpers (`RowLock`, `SupportsSkipLocked`, `SupportsReturning`, `SupportsArrayParams`, `ErrorKind`).
- If storage interfaces or behavior changed, update `server/storage/memory/` to match.

## 4. Verify

```bash
# Offline parity & dialect checks (fast, no DB required)
(cd server && GOWORK=off go test -count=1 ./postgres -run TestPostgresAndMySQLMigrationsParity)
(cd server && GOWORK=off go test -count=1 ./internal/sqldb)

# Real PostgreSQL verification (export directly; avoid quoted values in env.local)
(cd server && GITSLICE_TEST_DATABASE_URL="postgres://..." GOWORK=off go test -count=1 ./postgres)

# Real MySQL 8 / TiDB verification (when available)
(cd server && GITSLICE_TEST_MYSQL_URL="mysql://..." GOWORK=off go test -count=1 ./postgres -run "TestNormalizeMySQLDSN|TestMySQL")
```
