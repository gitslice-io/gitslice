package sqldb

import (
	"fmt"
	"strings"
)

type postgresDialect struct {
	classify func(error) ErrorKind
}

// NewPostgresDialect constructs the PostgreSQL dialect with an optional driver
// error classifier (e.g. mapping pgconn.PgError SQLSTATE codes).
func NewPostgresDialect(classify func(error) ErrorKind) Dialect {
	return &postgresDialect{classify: classify}
}

func (d *postgresDialect) Name() string                   { return "postgres" }
func (d *postgresDialect) DriverName() string             { return "pgx" }
func (d *postgresDialect) Placeholder(index int) string   { return fmt.Sprintf("$%d", index) }
func (d *postgresDialect) SupportsSkipLocked() bool       { return true }
func (d *postgresDialect) SupportsReturning() bool        { return true }
func (d *postgresDialect) SupportsTransactionalDDL() bool { return true }
func (d *postgresDialect) SupportsArrayParams() bool      { return true }
func (d *postgresDialect) Rebind(q string, a []any) (string, []any) {
	return q, a
}

func (d *postgresDialect) RowLock(mode RowLockMode) string {
	switch mode {
	case RowLockNoKeyUpdate:
		return "for no key update"
	case RowLockSkipLocked:
		return "for update skip locked"
	case RowLockKeyShare:
		return "for key share"
	default:
		return "for update"
	}
}

func (d *postgresDialect) UpsertDoNothingSQL(table string, cols, conflictCols []string, rows int) string {
	return postgresUpsertSQL(table, cols, conflictCols, nil, rows)
}

func (d *postgresDialect) UpsertDoUpdateSQL(table string, cols, conflictCols, updateCols []string, rows int) string {
	return postgresUpsertSQL(table, cols, conflictCols, updateCols, rows)
}

func (d *postgresDialect) ClassifyError(err error) ErrorKind {
	if err == nil || d.classify == nil {
		return ErrKindNone
	}
	return d.classify(err)
}

type mysqlDialect struct {
	name       string
	driverName string
	classify   func(error) ErrorKind
}

// NewMySQLDialect constructs a MySQL 8.0 / TiDB compatible dialect. Pass
// name="tidb" or name="mysql".
func NewMySQLDialect(name string, classify func(error) ErrorKind) Dialect {
	return NewMySQLDialectWithDriver(name, "mysql", classify)
}

// NewMySQLDialectWithDriver constructs a MySQL 8.0 / TiDB compatible dialect
// backed by a specific database/sql driver name (such as a rebinding wrapper).
func NewMySQLDialectWithDriver(name, driverName string, classify func(error) ErrorKind) Dialect {
	if strings.TrimSpace(name) == "" {
		name = "mysql"
	}
	if strings.TrimSpace(driverName) == "" {
		driverName = "mysql"
	}
	return &mysqlDialect{name: name, driverName: driverName, classify: classify}
}

func (d *mysqlDialect) Name() string                   { return d.name }
func (d *mysqlDialect) DriverName() string             { return d.driverName }
func (d *mysqlDialect) Placeholder(_ int) string       { return "?" }
func (d *mysqlDialect) SupportsSkipLocked() bool       { return true }
func (d *mysqlDialect) SupportsReturning() bool        { return false }
func (d *mysqlDialect) SupportsTransactionalDDL() bool { return false }
func (d *mysqlDialect) SupportsArrayParams() bool      { return false }

func (d *mysqlDialect) Rebind(query string, args []any) (string, []any) {
	return RebindQuestion(query, args)
}

func (d *mysqlDialect) RowLock(mode RowLockMode) string {
	switch mode {
	case RowLockSkipLocked:
		return "for update skip locked"
	case RowLockKeyShare:
		if d.name == "tidb" {
			// TiDB rejects FOR SHARE / LOCK IN SHARE MODE with Error 1235 unless
			// tidb_enable_noop_functions=ON; fall back to FOR UPDATE.
			return "for update"
		}
		return "for share"
	default:
		// MySQL/TiDB do not support FOR NO KEY UPDATE.
		return "for update"
	}
}

func (d *mysqlDialect) UpsertDoNothingSQL(table string, cols, _ []string, rows int) string {
	var b strings.Builder
	b.WriteString("insert ignore into ")
	b.WriteString(table)
	b.WriteString("(")
	b.WriteString(strings.Join(cols, ", "))
	b.WriteString(") values ")
	b.WriteString(ValuesClause(1, rows, len(cols)))
	return b.String()
}

func (d *mysqlDialect) UpsertDoUpdateSQL(table string, cols, _, updateCols []string, rows int) string {
	var b strings.Builder
	b.WriteString("insert into ")
	b.WriteString(table)
	b.WriteString("(")
	b.WriteString(strings.Join(cols, ", "))
	b.WriteString(") values ")
	b.WriteString(ValuesClause(1, rows, len(cols)))
	if len(updateCols) > 0 {
		b.WriteString(" on duplicate key update ")
		for i, col := range updateCols {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(col)
			b.WriteString(" = values(")
			b.WriteString(col)
			b.WriteString(")")
		}
	}
	return b.String()
}

func (d *mysqlDialect) ClassifyError(err error) ErrorKind {
	if err == nil || d.classify == nil {
		return ErrKindNone
	}
	return d.classify(err)
}

// ClassifyMySQLErrorCode maps MySQL 8 and TiDB numeric error codes into
// portable ErrorKind values.
func ClassifyMySQLErrorCode(code uint16) ErrorKind {
	switch code {
	case 1062: // ER_DUP_ENTRY
		return ErrKindUniqueViolation
	case 1451, 1452: // ER_ROW_IS_REFERENCED_2, ER_NO_REFERENCED_ROW_2
		return ErrKindForeignKeyViolation
	case 1205, // ER_LOCK_WAIT_TIMEOUT
		1213, // ER_LOCK_DEADLOCK
		8002, // TiDB SELECT FOR UPDATE write conflict
		8028, // TiDB info schema changed
		9007: // TiDB write conflict
		return ErrKindRetryable
	default:
		return ErrKindNone
	}
}

type spannerPGDialect struct {
	classify func(error) ErrorKind
}

// NewSpannerPGDialect constructs a dialect targeting Google Cloud Spanner's
// PostgreSQL interface (via go-sql-spanner or PGAdapter).
func NewSpannerPGDialect(classify func(error) ErrorKind) Dialect {
	return &spannerPGDialect{classify: classify}
}

func (d *spannerPGDialect) Name() string                   { return "spanner" }
func (d *spannerPGDialect) DriverName() string             { return "spanner" }
func (d *spannerPGDialect) Placeholder(index int) string   { return fmt.Sprintf("$%d", index) }
func (d *spannerPGDialect) SupportsSkipLocked() bool       { return false }
func (d *spannerPGDialect) SupportsReturning() bool        { return true }
func (d *spannerPGDialect) SupportsTransactionalDDL() bool { return false }
func (d *spannerPGDialect) SupportsArrayParams() bool      { return true }
func (d *spannerPGDialect) Rebind(q string, a []any) (string, []any) {
	return q, a
}

func (d *spannerPGDialect) RowLock(_ RowLockMode) string {
	// Spanner supports FOR UPDATE but not FOR NO KEY UPDATE or SKIP LOCKED.
	return "for update"
}

func (d *spannerPGDialect) UpsertDoNothingSQL(table string, cols, conflictCols []string, rows int) string {
	return postgresUpsertSQL(table, cols, conflictCols, nil, rows)
}

func (d *spannerPGDialect) UpsertDoUpdateSQL(table string, cols, conflictCols, updateCols []string, rows int) string {
	return postgresUpsertSQL(table, cols, conflictCols, updateCols, rows)
}

func (d *spannerPGDialect) ClassifyError(err error) ErrorKind {
	if err == nil || d.classify == nil {
		return ErrKindNone
	}
	return d.classify(err)
}

func postgresUpsertSQL(table string, cols, conflictCols, updateCols []string, rows int) string {
	var b strings.Builder
	b.WriteString("insert into ")
	b.WriteString(table)
	b.WriteString("(")
	b.WriteString(strings.Join(cols, ", "))
	b.WriteString(") values ")
	b.WriteString(ValuesClause(1, rows, len(cols)))
	b.WriteString(" on conflict")
	if len(conflictCols) > 0 {
		b.WriteString(" (")
		b.WriteString(strings.Join(conflictCols, ", "))
		b.WriteString(")")
	}
	if len(updateCols) == 0 {
		b.WriteString(" do nothing")
		return b.String()
	}
	b.WriteString(" do update set ")
	for i, col := range updateCols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(col)
		b.WriteString(" = excluded.")
		b.WriteString(col)
	}
	return b.String()
}
