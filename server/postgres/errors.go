package postgres

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

var (
	ErrConflict        = storage.ErrConflict
	ErrInvalid         = storage.ErrInvalid
	ErrNotFound        = storage.ErrNotFound
	ErrUnauthenticated = storage.ErrUnauthenticated
	ErrUnauthorized    = storage.ErrUnauthorized
)

var defaultDialect = sqldb.NewPostgresDialect(classifyError)

func classifyError(err error) sqldb.ErrorKind {
	if kind := classifyPgError(err); kind != sqldb.ErrKindNone {
		return kind
	}
	return classifyMySQLError(err)
}

func classifyPgError(err error) sqldb.ErrorKind {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return sqldb.ErrKindNone
	}
	switch pgErr.Code {
	case "23505":
		return sqldb.ErrKindUniqueViolation
	case "23503":
		return sqldb.ErrKindForeignKeyViolation
	case "40001", "40P01":
		return sqldb.ErrKindRetryable
	default:
		return sqldb.ErrKindNone
	}
}

func isUniqueViolation(err error) bool {
	return classifyError(err) == sqldb.ErrKindUniqueViolation
}

func isForeignKeyViolation(err error) bool {
	return classifyError(err) == sqldb.ErrKindForeignKeyViolation
}

func isRetryableTxError(err error) bool {
	return classifyError(err) == sqldb.ErrKindRetryable
}
