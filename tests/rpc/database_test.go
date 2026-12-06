package rpc_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"gitslice.io/gitslice/internal/postgres"
)

var (
	rpcDBSeq        atomic.Uint64
	rpcTemplateMu   sync.Mutex
	rpcTemplateBase string
	rpcTemplateName string
	// Cap concurrent in-process test servers so parallel RPC tests never exhaust
	// Postgres's default max_connections=100 or thrash CPU.
	rpcServerSlots = make(chan struct{}, 6)
)

func TestMain(m *testing.M) {
	// Import e2e tests clone from local temp repos, which the production import
	// allowlist rejects; set once process-wide so tests can run with t.Parallel().
	_ = os.Setenv("GITSLICE_IMPORT_ALLOW_LOCAL", "1")
	if strings.TrimSpace(os.Getenv("GITSLICE_DB_MAX_OPEN_CONNS")) == "" {
		_ = os.Setenv("GITSLICE_DB_MAX_OPEN_CONNS", "6")
	}
	code := m.Run()
	dropRPCTemplateDB()
	os.Exit(code)
}

func dropRPCTemplateDB() {
	rpcTemplateMu.Lock()
	baseURL := rpcTemplateBase
	tmpl := rpcTemplateName
	rpcTemplateBase = ""
	rpcTemplateName = ""
	rpcTemplateMu.Unlock()
	if baseURL == "" || tmpl == "" {
		return
	}
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		return
	}
	defer db.Close()
	_, _ = db.Exec(`drop database if exists ` + pqIdentifier(tmpl) + ` with (force)`)
}

// uniqueDBName builds a Postgres-safe, unique database name within the 63-byte
// identifier limit across concurrent processes and parallel tests.
func uniqueDBName(prefix string, t *testing.T) string {
	const maxLen = 63 // Postgres NAMEDATALEN - 1
	token := strings.Join([]string{
		strconv.FormatInt(time.Now().UnixNano(), 36),
		strconv.FormatInt(int64(os.Getpid()), 36),
		strconv.FormatUint(rpcDBSeq.Add(1), 36),
	}, "_")
	hint := strings.ToLower(strings.ReplaceAll(t.Name(), "/", "_"))
	budget := maxLen - len(prefix) - len(token) - 1
	if budget < 0 {
		name := prefix + token
		if len(name) > maxLen {
			name = name[:maxLen]
		}
		return name
	}
	if len(hint) > budget {
		hint = hint[:budget]
	}
	return prefix + hint + "_" + token
}

// createTestDBFromTemplate lazily migrates one template database per test
// process and clones a fresh database from it in ~20ms, avoiding running all
// ~88 SQL migrations from scratch for every RPC test.
func createTestDBFromTemplate(t *testing.T, baseURL string) (dbURL, dbName string) {
	t.Helper()
	dbName = uniqueDBName("gs_rpc_", t)

	rpcTemplateMu.Lock()
	defer rpcTemplateMu.Unlock()

	adminDB, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()

	if rpcTemplateName == "" || rpcTemplateBase != baseURL {
		tmpl := fmt.Sprintf("gs_rpc_tmpl_%s_%s", strconv.FormatInt(int64(os.Getpid()), 36), strconv.FormatInt(time.Now().UnixNano(), 36))
		if _, err := adminDB.Exec(`drop database if exists ` + pqIdentifier(tmpl) + ` with (force)`); err != nil {
			t.Fatalf("drop old template db %s: %v", tmpl, err)
		}
		if _, err := adminDB.Exec(`create database ` + pqIdentifier(tmpl)); err != nil {
			t.Fatalf("create template db %s: %v", tmpl, err)
		}
		tmplURL := databaseURLWithDBName(t, baseURL, tmpl)
		store, err := postgres.Open(context.Background(), tmplURL)
		if err != nil {
			_, _ = adminDB.Exec(`drop database if exists ` + pqIdentifier(tmpl) + ` with (force)`)
			t.Fatalf("open template db %s: %v", tmpl, err)
		}
		if err := store.Migrate(context.Background()); err != nil {
			_ = store.Close()
			_, _ = adminDB.Exec(`drop database if exists ` + pqIdentifier(tmpl) + ` with (force)`)
			t.Fatalf("migrate template db %s: %v", tmpl, err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close template db %s: %v", tmpl, err)
		}
		rpcTemplateBase = baseURL
		rpcTemplateName = tmpl
	}

	var cloneErr error
	for attempt := 0; attempt < 10; attempt++ {
		_, cloneErr = adminDB.Exec(`create database ` + pqIdentifier(dbName) + ` template ` + pqIdentifier(rpcTemplateName))
		if cloneErr == nil {
			break
		}
		if !strings.Contains(cloneErr.Error(), "is being accessed by other users") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cloneErr != nil {
		t.Fatalf("clone template db %s -> %s: %v", rpcTemplateName, dbName, cloneErr)
	}
	return databaseURLWithDBName(t, baseURL, dbName), dbName
}

func dropTestDatabase(t *testing.T, baseURL, dbName string) {
	t.Helper()
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Logf("open db for cleanup: %v", err)
		return
	}
	defer db.Close()
	if _, err := db.Exec(`drop database if exists ` + pqIdentifier(dbName) + ` with (force)`); err != nil {
		t.Logf("drop database %s: %v", dbName, err)
	}
}

func pqIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func databaseURLWithDBName(t *testing.T, databaseURL, dbName string) string {
	t.Helper()
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed.Scheme == "" {
		t.Fatalf("GITSLICE_TEST_DATABASE_URL must be a URL connection string for RPC e2e tests")
	}
	parsed.Path = "/" + dbName
	return parsed.String()
}

func databaseURLWithSearchPath(t *testing.T, databaseURL, schema string) string {
	t.Helper()
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed.Scheme == "" {
		t.Fatalf("GITSLICE_TEST_DATABASE_URL must be a URL connection string for RPC e2e tests")
	}
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	return parsed.String()
}
