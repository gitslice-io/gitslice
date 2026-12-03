package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"gitslice.io/gitslice/internal/sqldb"
)

var dbDialects sync.Map // map[*sql.DB]sqldb.Dialect

func registerDBDialect(db *sql.DB, dialect sqldb.Dialect) {
	if db == nil || dialect == nil {
		return
	}
	dbDialects.Store(db, dialect)
}

func unregisterDBDialect(db *sql.DB) {
	if db == nil {
		return
	}
	dbDialects.Delete(db)
}

func dialectForDB(db *sql.DB) sqldb.Dialect {
	if db != nil {
		if v, ok := dbDialects.Load(db); ok {
			if d, ok := v.(sqldb.Dialect); ok && d != nil {
				return d
			}
		}
	}
	return defaultDialect
}

func dialectOrDefault(d sqldb.Dialect) sqldb.Dialect {
	if d == nil {
		return defaultDialect
	}
	return d
}

func isMySQLDialect(d sqldb.Dialect) bool {
	if d == nil {
		return false
	}
	switch d.Name() {
	case "mysql", "tidb":
		return true
	default:
		return false
	}
}

func isMySQLDB(db *sql.DB) bool {
	return isMySQLDialect(dialectForDB(db))
}

const (
	// subjectPersonalAccountSubquery resolves each subject's oldest owned
	// personal account using standard window functions instead of LATERAL joins.
	subjectPersonalAccountSubquery = `(
		select subject_id, slug, display_name
		from (
			select pm.subject_id,
			       pa.slug,
			       pa.display_name,
			       row_number() over (partition by pm.subject_id order by pm.created_at, pa.id) as rn
			from account_memberships pm
			join accounts pa on pa.id = pm.account_id
			where pa.kind = 'personal'
			  and not exists (
				select 1 from agent_registrations r
				where r.account_id = pa.id and r.subject_id <> pm.subject_id
			  )
		) ranked
		where rn = 1
	)`
)

type dbtx = sqldb.DBTX
type scanner = sqldb.Scanner
type jsonColumn[T any] = sqldb.JSONColumn[T]

// inTx executes fn inside a database transaction, rolling back on error or
// panic and retrying transient serialization or deadlock aborts via sqldb.InTx.
func inTx[T any](ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) (T, error)) (T, error) {
	return sqldb.InTx(ctx, db, dialectForDB(db), fn)
}

// execInTx executes a void transactional callback via inTx.
func execInTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	return sqldb.ExecInTx(ctx, db, dialectForDB(db), fn)
}

func retryTx[T any](ctx context.Context, attempts int, baseWait time.Duration, run func() (T, error)) (T, error) {
	return sqldb.RetryTx(ctx, defaultDialect, attempts, baseWait, run)
}

// querySlice executes query against q and scans every row via scan, closing
// rows and checking rows.Err() automatically.
func querySlice[T any](ctx context.Context, q dbtx, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	return sqldb.QuerySlice(ctx, q, scan, query, args...)
}

func scanString(rows *sql.Rows) (string, error) {
	var s string
	err := rows.Scan(&s)
	return s, err
}

func jsonCol[T any](dst *T) jsonColumn[T] {
	return sqldb.JSONCol(dst)
}

func jsonVal[T any](val T) jsonColumn[T] {
	return sqldb.JSONVal(val)
}

func rowLockNoKeyUpdate() string {
	return defaultDialect.RowLock(sqldb.RowLockNoKeyUpdate)
}

func rowLockNoKeyUpdateFor(db *sql.DB) string {
	return dialectForDB(db).RowLock(sqldb.RowLockNoKeyUpdate)
}

func rowLockNoKeyUpdateDialect(d sqldb.Dialect) string {
	return dialectOrDefault(d).RowLock(sqldb.RowLockNoKeyUpdate)
}

// rowLockShareFor returns "for share" on PostgreSQL/MySQL and "for update" on
// TiDB, which rejects LOCK IN SHARE MODE / FOR SHARE with Error 1235 unless
// noop functions are enabled.
func rowLockShareFor(db *sql.DB) string {
	if dialectForDB(db).Name() == "tidb" {
		return "for update"
	}
	return "for share"
}

func inClauseStrings(startIdx int, vals []string) (string, []any) {
	return sqldb.InClause(startIdx, len(vals)), sqldb.AppendStrings(make([]any, 0, len(vals)), vals)
}

func inClauseInt64s(startIdx int, vals []int64) (string, []any) {
	return sqldb.InClause(startIdx, len(vals)), sqldb.AppendInt64s(make([]any, 0, len(vals)), vals)
}

// upsertDoNothingValuesSQL builds a single-row idempotent INSERT with arbitrary
// SQL value expressions (such as "$1", "now()", or "nullif($3, ”)").
func upsertDoNothingValuesSQL(d sqldb.Dialect, table string, cols, valueExprs, conflictCols []string) string {
	d = dialectOrDefault(d)
	if isMySQLDialect(d) {
		return fmt.Sprintf(
			"insert ignore into %s(%s) values (%s)",
			table, strings.Join(cols, ", "), strings.Join(valueExprs, ", "),
		)
	}
	if len(conflictCols) == 0 {
		return fmt.Sprintf(
			"insert into %s(%s) values (%s) on conflict do nothing",
			table, strings.Join(cols, ", "), strings.Join(valueExprs, ", "),
		)
	}
	return fmt.Sprintf(
		"insert into %s(%s) values (%s) on conflict (%s) do nothing",
		table, strings.Join(cols, ", "), strings.Join(valueExprs, ", "), strings.Join(conflictCols, ", "),
	)
}

// upsertDoUpdateValuesSQL builds a single-row UPSERT with arbitrary SQL value
// expressions and optional literal/expression override assignments in extraUpdates.
func upsertDoUpdateValuesSQL(d sqldb.Dialect, table string, cols, valueExprs, conflictCols, updateCols []string, extraUpdates map[string]string) string {
	d = dialectOrDefault(d)
	var b strings.Builder
	fmt.Fprintf(&b, "insert into %s(%s) values (%s)", table, strings.Join(cols, ", "), strings.Join(valueExprs, ", "))
	if isMySQLDialect(d) {
		b.WriteString(" on duplicate key update ")
	} else {
		fmt.Fprintf(&b, " on conflict (%s) do update set ", strings.Join(conflictCols, ", "))
	}
	parts := make([]string, 0, len(updateCols)+len(extraUpdates))
	for _, col := range updateCols {
		if isMySQLDialect(d) {
			parts = append(parts, fmt.Sprintf("%s = values(%s)", col, col))
		} else {
			parts = append(parts, fmt.Sprintf("%s = excluded.%s", col, col))
		}
	}
	if len(extraUpdates) > 0 {
		keys := make([]string, 0, len(extraUpdates))
		for k := range extraUpdates {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s = %s", k, extraUpdates[k]))
		}
	}
	b.WriteString(strings.Join(parts, ", "))
	return b.String()
}
