package postgres

import (
	"context"
	"database/sql"
	"time"

	"gitslice.io/gitslice/internal/sqldb"
)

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
	return sqldb.InTx(ctx, db, defaultDialect, fn)
}

// execInTx executes a void transactional callback via inTx.
func execInTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) error {
	return sqldb.ExecInTx(ctx, db, defaultDialect, fn)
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
