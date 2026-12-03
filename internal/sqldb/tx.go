package sqldb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"time"
)

const (
	DefaultTxRetryAttempts = 5
	DefaultTxRetryBaseWait = 5 * time.Millisecond
)

// DBTX abstracts query and statement execution across *sql.DB, *sql.Tx, and
// dialect-rebinding wrappers.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Scanner abstracts *sql.Row and *sql.Rows for shared row-decoding helpers.
type Scanner interface {
	Scan(dest ...any) error
}

// Runner wraps a DBTX with a Dialect so every statement written in canonical
// $1..$N placeholder syntax is transparently rebound for the active engine.
type Runner struct {
	Raw     DBTX
	Dialect Dialect
}

// NewRunner binds a DBTX to dialect.
func NewRunner(raw DBTX, dialect Dialect) Runner {
	return Runner{Raw: raw, Dialect: dialect}
}

func (r Runner) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if r.Dialect != nil {
		query, args = r.Dialect.Rebind(query, args)
	}
	return r.Raw.ExecContext(ctx, query, args...)
}

func (r Runner) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if r.Dialect != nil {
		query, args = r.Dialect.Rebind(query, args)
	}
	return r.Raw.QueryContext(ctx, query, args...)
}

func (r Runner) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if r.Dialect != nil {
		query, args = r.Dialect.Rebind(query, args)
	}
	return r.Raw.QueryRowContext(ctx, query, args...)
}

// InTx executes fn inside a database transaction, rolling back on error or
// panic and retrying transient conflict/deadlock errors according to dialect.
func InTx[T any](ctx context.Context, db *sql.DB, dialect Dialect, fn func(tx *sql.Tx) (T, error)) (T, error) {
	return RetryTx(ctx, dialect, DefaultTxRetryAttempts, DefaultTxRetryBaseWait, func() (T, error) {
		var zero T
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return zero, err
		}
		defer tx.Rollback()
		out, err := fn(tx)
		if err != nil {
			return zero, err
		}
		if err := tx.Commit(); err != nil {
			return zero, err
		}
		return out, nil
	})
}

// ExecInTx executes a void transactional callback via InTx.
func ExecInTx(ctx context.Context, db *sql.DB, dialect Dialect, fn func(tx *sql.Tx) error) error {
	_, err := InTx(ctx, db, dialect, func(tx *sql.Tx) (struct{}, error) {
		return struct{}{}, fn(tx)
	})
	return err
}

// RetryTx retries run with jittered exponential backoff whenever dialect
// classifies the returned error as ErrKindRetryable.
func RetryTx[T any](ctx context.Context, dialect Dialect, attempts int, baseWait time.Duration, run func() (T, error)) (T, error) {
	var zero T
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		out, err := run()
		if err == nil {
			return out, nil
		}
		retryable := dialect != nil && dialect.ClassifyError(err) == ErrKindRetryable
		if !retryable || attempt+1 == attempts {
			return zero, err
		}
		lastErr = err
		wait := baseWait << attempt
		if wait > 0 {
			jitter := time.Duration(rand.Int64N(int64(wait)/2 + 1))
			wait += jitter
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return zero, ctx.Err()
		case <-timer.C:
		}
	}
	return zero, lastErr
}

// QuerySlice executes query against q and scans every row via scan.
func QuerySlice[T any](ctx context.Context, q DBTX, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// JSONColumn adapts a typed Go value for JSON/JSONB SQL scanning and parameter
// binding via sql.Scanner and driver.Valuer.
type JSONColumn[T any] struct {
	V *T
}

func JSONCol[T any](dst *T) JSONColumn[T] {
	return JSONColumn[T]{V: dst}
}

func JSONVal[T any](val T) JSONColumn[T] {
	return JSONColumn[T]{V: &val}
}

func (c JSONColumn[T]) Scan(src any) error {
	if c.V == nil {
		return nil
	}
	var raw []byte
	switch val := src.(type) {
	case nil:
		raw = []byte("null")
	case []byte:
		raw = val
	case string:
		raw = []byte(val)
	default:
		return fmt.Errorf("sqldb: unsupported json column source %T", src)
	}
	if len(raw) == 0 {
		raw = []byte("null")
	}
	return json.Unmarshal(raw, c.V)
}

func (c JSONColumn[T]) Value() (driver.Value, error) {
	if c.V == nil {
		var zero T
		return json.Marshal(zero)
	}
	return json.Marshal(*c.V)
}
