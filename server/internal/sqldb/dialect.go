// Package sqldb provides dialect-neutral SQL primitives, query builders,
// placeholder rebinding, error classification, and retryable transactions
// shared across Gitslice's SQL storage backends (PostgreSQL, MySQL 8 / TiDB,
// and Google Cloud Spanner's PostgreSQL dialect).
package sqldb

// ErrorKind classifies driver-specific database errors into portable categories.
type ErrorKind int

const (
	ErrKindNone ErrorKind = iota
	ErrKindUniqueViolation
	ErrKindForeignKeyViolation
	ErrKindRetryable
)

// RowLockMode identifies row-level lock intent inside a transaction.
type RowLockMode int

const (
	// RowLockUpdate acquires an exclusive row lock ("for update").
	RowLockUpdate RowLockMode = iota
	// RowLockNoKeyUpdate acquires a non-key exclusive row lock on PostgreSQL
	// ("for no key update") and falls back to "for update" on engines without
	// key-share FK locks (MySQL/TiDB/Spanner).
	RowLockNoKeyUpdate
	// RowLockSkipLocked acquires row locks while skipping rows locked by other
	// transactions ("for update skip locked"). Callers should check
	// Dialect.SupportsSkipLocked() before emitting this clause.
	RowLockSkipLocked
	// RowLockKeyShare acquires a shared row lock compatible with non-key updates
	// ("for key share" on PostgreSQL, "for share" on MySQL/TiDB).
	RowLockKeyShare
)

// Dialect encapsulates the SQL syntax, locking, upsert, placeholder, and error
// classification differences between supported relational backends.
type Dialect interface {
	// Name returns the canonical dialect name ("postgres", "mysql", "tidb", "spanner").
	Name() string
	// DriverName returns the database/sql driver name ("pgx", "mysql", "spanner").
	DriverName() string

	// Placeholder renders the 1-based positional parameter marker ("$1" or "?").
	Placeholder(index int) string
	// Rebind rewrites a query written with PostgreSQL-style $1..$N placeholders
	// (including repeated references) into the dialect's native parameter syntax
	// and corresponding argument slice.
	Rebind(query string, args []any) (string, []any)

	// RowLock returns the SQL locking clause for mode.
	RowLock(mode RowLockMode) string
	// SupportsSkipLocked reports whether the engine supports FOR UPDATE SKIP LOCKED.
	SupportsSkipLocked() bool
	// SupportsReturning reports whether DML statements support RETURNING clauses.
	SupportsReturning() bool
	// SupportsTransactionalDDL reports whether DDL executes atomically inside a transaction.
	SupportsTransactionalDDL() bool
	// SupportsArrayParams reports whether the engine supports array bind
	// parameters (such as = ANY($1) and UNNEST($1::text[])).
	SupportsArrayParams() bool

	// UpsertDoNothingSQL builds a multi-row idempotent INSERT that ignores
	// duplicates on conflictCols. Values use $1..$N placeholders so callers may
	// pass the result through Rebind.
	UpsertDoNothingSQL(table string, cols []string, conflictCols []string, rows int) string
	// UpsertDoUpdateSQL builds a multi-row UPSERT that updates updateCols on
	// conflict with conflictCols. Values use $1..$N placeholders.
	UpsertDoUpdateSQL(table string, cols []string, conflictCols []string, updateCols []string, rows int) string

	// ClassifyError maps a driver error into a portable ErrorKind.
	ClassifyError(err error) ErrorKind
}
