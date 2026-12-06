package postgres

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/treestore"
	"gitslice.io/gitslice/server/internal/sqldb"
)

func newPostgresTestStore(t *testing.T) (context.Context, *DB) {
	t.Helper()
	ctx, store, _ := newPostgresTestStoreWithObjects(t)
	return ctx, store
}

func newPostgresTestStoreWithObjects(t *testing.T) (context.Context, *DB, *filesystem.Store) {
	t.Helper()
	databaseURL := os.Getenv("GITSLICE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set GITSLICE_TEST_DATABASE_URL to run Postgres storage tests")
	}
	ctx := context.Background()
	pgTestSlots <- struct{}{}
	t.Cleanup(func() { <-pgTestSlots })
	testDBURL, dbName := createPostgresTestDBFromTemplate(t, databaseURL)
	t.Cleanup(func() { dropPostgresTestDB(t, databaseURL, dbName) })
	store, err := Open(ctx, testDBURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}
	})
	objectStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	trees := treestore.New(objectStore)
	store.SetTreeStore(trees)
	if err := trees.EnsureEmptyRoot(ctx); err != nil {
		t.Fatal(err)
	}
	seedStoreTestFixture(t, ctx, store)
	return ctx, store, objectStore
}

// seedStoreTestFixture provisions the acme account, dev subjects, and the
// payment/backend slices the lower-level storage tests operate against. Prod no
// longer seeds dev data (it is created at runtime via ChooseUsername), so the
// fixture lives here in test code.
func seedStoreTestFixture(t *testing.T, ctx context.Context, store *DB) {
	t.Helper()
	d := store.Dialect()
	now := time.Now().UTC()
	if _, err := store.db.ExecContext(ctx, d.UpsertDoNothingSQL(
		"subjects",
		[]string{"id", "kind", "display_name", "created_at"},
		[]string{"id"},
		3,
	),
		"user_alice", "user", "Alice", now,
		"user_bob", "user", "Bob", now,
		"ci_bot", "service_account", "CI Bot", now,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
		update subjects set controller_subject_id = id where id in ('user_alice', 'user_bob') and controller_subject_id is null
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, d.UpsertDoNothingSQL(
		"accounts",
		[]string{"id", "slug", "kind", "created_at", "updated_at"},
		[]string{"id"},
		1,
	), "acct_acme", "acme", "org", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, d.UpsertDoNothingSQL(
		"account_memberships",
		[]string{"account_id", "subject_id", "role", "created_at"},
		[]string{"account_id", "subject_id", "role"},
		3,
	),
		"acct_acme", "user_alice", "admin", now,
		"acct_acme", "user_bob", "writer", now,
		"acct_acme", "ci_bot", "writer", now,
	); err != nil {
		t.Fatal(err)
	}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	seedStoreTestSlice(t, ctx, tx, d, "slice_acme_payment", "payment", []string{"/acme/payment"})
	seedStoreTestSlice(t, ctx, tx, d, "slice_acme_backend", "backend", []string{"/acme/backend", "/acme/payment/shared"})
	if err := ensureAccountRootDirectoryTx(ctx, tx, d, "acme", "system", store.repository.trees); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func seedStoreTestSlice(t *testing.T, ctx context.Context, tx *sql.Tx, d sqldb.Dialect, id, slug string, included []string) {
	t.Helper()
	includedJSON, err := encodeJSON(included)
	if err != nil {
		t.Fatal(err)
	}
	hash := definitionHash(id, 1, included, "private", 0)
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, d.UpsertDoNothingSQL(
		"slices",
		[]string{"id", "account_id", "slug", "version", "definition_hash", "visibility", "included_paths", "required_checks", "created_at", "updated_at"},
		[]string{"id"},
		1,
	), id, "acct_acme", slug, 1, hash, "private", includedJSON, "[]", now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, d.UpsertDoNothingSQL(
		"slice_definition_versions",
		[]string{"slice_id", "version", "definition_hash", "visibility", "included_paths", "required_checks", "required_approvals", "created_at", "created_by"},
		[]string{"slice_id", "version"},
		1,
	), id, 1, hash, "private", includedJSON, "[]", 0, now, "system"); err != nil {
		t.Fatal(err)
	}
	if err := syncSliceIncludedPathsTx(ctx, tx, d, id, included); err != nil {
		t.Fatal(err)
	}
}
