package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

const (
	mysqlRebindDriverName = "gitslice-mysql"
	defaultMySQLSQLMode   = "'STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION,NO_BACKSLASH_ESCAPES,ANSI_QUOTES'"
)

var (
	mysqlDialect = sqldb.NewMySQLDialectWithDriver("mysql", mysqlRebindDriverName, classifyError)
	tidbDialect  = sqldb.NewMySQLDialectWithDriver("tidb", mysqlRebindDriverName, classifyError)
)

func init() {
	sql.Register(mysqlRebindDriverName, sqldb.WrapQuestionRebindDriver(&mysql.MySQLDriver{}, true))
	storage.RegisterDriverWithOptions("mysql", OpenMySQLBackendWithOptions)
	storage.RegisterDriverWithOptions("tidb", OpenTiDBBackendWithOptions)
}

// OpenMySQL opens a MySQL 8.0+ metadata database using the shared SQL store.
func OpenMySQL(ctx context.Context, databaseURL string) (*DB, error) {
	return OpenMySQLWithOptions(ctx, databaseURL, DBOptions{})
}

// OpenMySQLWithOptions opens a MySQL 8.0+ metadata database with optional pool
// configuration such as a read-replica DSN/URL.
func OpenMySQLWithOptions(ctx context.Context, databaseURL string, opts DBOptions) (*DB, error) {
	return openMySQLDialectWithOptions(ctx, mysqlDialect, databaseURL, opts)
}

// OpenTiDB opens a TiDB metadata database using the shared MySQL-compatible SQL store.
func OpenTiDB(ctx context.Context, databaseURL string) (*DB, error) {
	return OpenTiDBWithOptions(ctx, databaseURL, DBOptions{})
}

// OpenTiDBWithOptions opens a TiDB metadata database with optional pool
// configuration such as a read-replica DSN/URL.
func OpenTiDBWithOptions(ctx context.Context, databaseURL string, opts DBOptions) (*DB, error) {
	return openMySQLDialectWithOptions(ctx, tidbDialect, databaseURL, opts)
}

func openMySQLDialectWithOptions(ctx context.Context, dialect sqldb.Dialect, databaseURL string, opts DBOptions) (*DB, error) {
	dsn, err := NormalizeMySQLDSN(databaseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.ReadDatabaseURL) != "" {
		readDSN, err := NormalizeMySQLDSN(opts.ReadDatabaseURL)
		if err != nil {
			return nil, fmt.Errorf("read replica url: %w", err)
		}
		opts.ReadDatabaseURL = readDSN
	}
	return OpenWithDialectAndOptions(ctx, dialect, dsn, opts)
}

// OpenMySQLBackend opens a MySQL 8.0+ database and returns it as a storage.Backend.
func OpenMySQLBackend(ctx context.Context, databaseURL string) (storage.Backend, error) {
	return OpenMySQLBackendWithOptions(ctx, databaseURL, storage.OpenOptions{})
}

// OpenMySQLBackendWithOptions opens a MySQL 8.0+ database with optional pool
// configuration and returns it as a storage.Backend.
func OpenMySQLBackendWithOptions(ctx context.Context, databaseURL string, opts storage.OpenOptions) (storage.Backend, error) {
	db, err := OpenMySQLWithOptions(ctx, databaseURL, DBOptions{
		ReadDatabaseURL:  opts.ReadDatabaseURL,
		ReadMaxOpenConns: opts.ReadMaxOpenConns,
		PerAccountRefs:   opts.PerAccountRefs,
		FreezeGlobalRef:  opts.FreezeGlobalRef,
	})
	if err != nil {
		return nil, err
	}
	return db.Backend(), nil
}

// OpenTiDBBackend opens a TiDB database and returns it as a storage.Backend.
func OpenTiDBBackend(ctx context.Context, databaseURL string) (storage.Backend, error) {
	return OpenTiDBBackendWithOptions(ctx, databaseURL, storage.OpenOptions{})
}

// OpenTiDBBackendWithOptions opens a TiDB database with optional pool
// configuration and returns it as a storage.Backend.
func OpenTiDBBackendWithOptions(ctx context.Context, databaseURL string, opts storage.OpenOptions) (storage.Backend, error) {
	db, err := OpenTiDBWithOptions(ctx, databaseURL, DBOptions{
		ReadDatabaseURL:  opts.ReadDatabaseURL,
		ReadMaxOpenConns: opts.ReadMaxOpenConns,
		PerAccountRefs:   opts.PerAccountRefs,
		FreezeGlobalRef:  opts.FreezeGlobalRef,
	})
	if err != nil {
		return nil, err
	}
	return db.Backend(), nil
}

func classifyMySQLError(err error) sqldb.ErrorKind {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return sqldb.ErrKindNone
	}
	return sqldb.ClassifyMySQLErrorCode(mysqlErr.Number)
}

// NormalizeMySQLDSN converts either a URL (mysql://... or tidb://...) or a
// native go-sql-driver/mysql DSN into a canonical DSN with UTC timestamps,
// parseTime=true, utf8mb4_bin collation, strict SQL mode with
// NO_BACKSLASH_ESCAPES, and multiStatements disabled.
func NormalizeMySQLDSN(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("database URL is required")
	}

	var cfg *mysql.Config
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "mysql://") || strings.HasPrefix(lower, "tidb://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("parse mysql url: %w", err)
		}
		cfg = mysql.NewConfig()
		cfg.Net = "tcp"
		host := u.Hostname()
		if host == "" {
			host = "127.0.0.1"
		}
		port := u.Port()
		if port == "" {
			if strings.HasPrefix(lower, "tidb://") {
				port = "4000"
			} else {
				port = "3306"
			}
		}
		cfg.Addr = net.JoinHostPort(host, port)
		if u.User != nil {
			cfg.User = u.User.Username()
			if pass, ok := u.User.Password(); ok {
				cfg.Passwd = pass
			}
		}
		cfg.DBName = strings.TrimPrefix(u.Path, "/")
		if cfg.Params == nil {
			cfg.Params = map[string]string{}
		}
		for k, vals := range u.Query() {
			if len(vals) == 0 {
				continue
			}
			v := vals[len(vals)-1]
			switch strings.ToLower(k) {
			case "tls":
				cfg.TLSConfig = v
			case "sslmode", "ssl-mode":
				switch strings.ToLower(strings.TrimSpace(v)) {
				case "", "disable", "disabled", "false", "0":
					cfg.TLSConfig = "false"
				case "preferred", "prefer":
					cfg.TLSConfig = "preferred"
				case "skip-verify", "allow":
					cfg.TLSConfig = "skip-verify"
				case "require", "required", "verify-ca", "verify_ca", "verify-full", "verify_identity", "true", "1":
					cfg.TLSConfig = "true"
				default:
					return "", fmt.Errorf("unsupported mysql sslmode %q", v)
				}
			case "collation":
				cfg.Collation = v
			case "timeout":
				d, err := time.ParseDuration(v)
				if err != nil {
					return "", fmt.Errorf("invalid mysql timeout %q: %w", v, err)
				}
				cfg.Timeout = d
			case "readtimeout":
				d, err := time.ParseDuration(v)
				if err != nil {
					return "", fmt.Errorf("invalid mysql readTimeout %q: %w", v, err)
				}
				cfg.ReadTimeout = d
			case "writetimeout":
				d, err := time.ParseDuration(v)
				if err != nil {
					return "", fmt.Errorf("invalid mysql writeTimeout %q: %w", v, err)
				}
				cfg.WriteTimeout = d
			case "parsetime", "loc", "multistatements", "interpolateparams":
				// Managed below to keep Gitslice semantics consistent.
			default:
				cfg.Params[k] = v
			}
		}
	} else {
		var err error
		cfg, err = mysql.ParseDSN(raw)
		if err != nil {
			return "", fmt.Errorf("parse mysql dsn: %w", err)
		}
	}

	if cfg.DBName == "" {
		return "", fmt.Errorf("mysql database name is required in database URL")
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.MultiStatements = false
	if strings.TrimSpace(cfg.Collation) == "" {
		cfg.Collation = "utf8mb4_bin"
	}
	if cfg.Params == nil {
		cfg.Params = map[string]string{}
	}
	if _, ok := cfg.Params["time_zone"]; !ok {
		cfg.Params["time_zone"] = "'+00:00'"
	}
	if _, ok := cfg.Params["sql_mode"]; !ok {
		cfg.Params["sql_mode"] = defaultMySQLSQLMode
	}
	return cfg.FormatDSN(), nil
}
