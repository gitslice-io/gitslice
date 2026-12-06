package postgres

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
)

var (
	pgTestDBSeq    atomic.Uint64
	pgTemplateMu   sync.Mutex
	pgTemplateBase string
	pgTemplateName string
	// Cap concurrent Postgres test stores so parallel tests never exhaust
	// Postgres's default max_connections=100.
	pgTestSlots = make(chan struct{}, 6)
)

// dropPostgresTemplateDB removes the lazily created template database at TestMain exit.
func dropPostgresTemplateDB() {
	pgTemplateMu.Lock()
	baseURL := pgTemplateBase
	tmpl := pgTemplateName
	pgTemplateBase = ""
	pgTemplateName = ""
	pgTemplateMu.Unlock()
	if baseURL == "" || tmpl == "" {
		return
	}
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		return
	}
	defer db.Close()
	_, _ = db.Exec(`drop database if exists ` + pqIdent(tmpl) + ` with (force)`)
}

func pqIdent(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func uniquePGDBName(prefix string, t *testing.T) string {
	const maxLen = 63
	token := strings.Join([]string{
		strconv.FormatInt(time.Now().UnixNano(), 36),
		strconv.FormatInt(int64(os.Getpid()), 36),
		strconv.FormatUint(pgTestDBSeq.Add(1), 36),
	}, "_")
	hint := sanitizeSchemaName(t.Name())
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

func databaseURLWithDBName(t *testing.T, rawURL, dbName string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	parsed.Path = "/" + dbName
	return parsed.String()
}

// createPostgresTestDBFromTemplate lazily migrates one template database per
// test process and clones a fresh database from it in ~20ms, avoiding running
// all ~88 SQL migrations from scratch for every Postgres store test.
func createPostgresTestDBFromTemplate(t *testing.T, baseURL string) (dbURL, dbName string) {
	t.Helper()
	dbName = uniquePGDBName("gs_pg_", t)

	pgTemplateMu.Lock()
	defer pgTemplateMu.Unlock()

	adminDB, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()

	if pgTemplateName == "" || pgTemplateBase != baseURL {
		tmpl := fmt.Sprintf("gs_pg_tmpl_%s_%s", strconv.FormatInt(int64(os.Getpid()), 36), strconv.FormatInt(time.Now().UnixNano(), 36))
		if _, err := adminDB.Exec(`drop database if exists ` + pqIdent(tmpl) + ` with (force)`); err != nil {
			t.Fatalf("drop old template db %s: %v", tmpl, err)
		}
		if _, err := adminDB.Exec(`create database ` + pqIdent(tmpl)); err != nil {
			t.Fatalf("create template db %s: %v", tmpl, err)
		}
		tmplURL := databaseURLWithDBName(t, baseURL, tmpl)
		store, err := Open(context.Background(), tmplURL)
		if err != nil {
			_, _ = adminDB.Exec(`drop database if exists ` + pqIdent(tmpl) + ` with (force)`)
			t.Fatalf("open template db %s: %v", tmpl, err)
		}
		if err := store.Migrate(context.Background()); err != nil {
			_ = store.Close()
			_, _ = adminDB.Exec(`drop database if exists ` + pqIdent(tmpl) + ` with (force)`)
			t.Fatalf("migrate template db %s: %v", tmpl, err)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close template db %s: %v", tmpl, err)
		}
		pgTemplateBase = baseURL
		pgTemplateName = tmpl
	}

	var cloneErr error
	for attempt := 0; attempt < 10; attempt++ {
		_, cloneErr = adminDB.Exec(`create database ` + pqIdent(dbName) + ` template ` + pqIdent(pgTemplateName))
		if cloneErr == nil {
			break
		}
		if !strings.Contains(cloneErr.Error(), "is being accessed by other users") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if cloneErr != nil {
		t.Fatalf("clone template db %s -> %s: %v", pgTemplateName, dbName, cloneErr)
	}
	return databaseURLWithDBName(t, baseURL, dbName), dbName
}

func dropPostgresTestDB(t *testing.T, baseURL, dbName string) {
	t.Helper()
	db, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Logf("open db for cleanup: %v", err)
		return
	}
	defer db.Close()
	if _, err := db.Exec(`drop database if exists ` + pqIdent(dbName) + ` with (force)`); err != nil {
		t.Logf("drop database %s: %v", dbName, err)
	}
}

func createTestSchema(t *testing.T, databaseURL, schema string) {
	t.Helper()
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`create schema ` + schema); err != nil {
		t.Fatal(err)
	}
}

func dropTestSchema(t *testing.T, databaseURL, schema string) {
	t.Helper()
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`drop schema if exists ` + schema + ` cascade`); err != nil {
		t.Fatal(err)
	}
}

func databaseURLWithSearchPath(t *testing.T, rawURL, schema string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

func sanitizeSchemaName(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	if b.Len() == 0 {
		return "test"
	}
	return fmt.Sprintf("%.48s", b.String())
}
