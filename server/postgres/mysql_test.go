package postgres

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"gitslice.io/gitslice/core/objectid"
	"gitslice.io/gitslice/core/objectstore/filesystem"
	"gitslice.io/gitslice/core/objectstore/packed"
	"gitslice.io/gitslice/core/treestore"
	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/secretbox"
	"gitslice.io/gitslice/server/storage"
	"gitslice.io/gitslice/server/storage/storagetest"
)

func TestNormalizeMySQLDSN(t *testing.T) {
	t.Run("mysql url with sslmode", func(t *testing.T) {
		dsn, err := NormalizeMySQLDSN("mysql://alice:s3cr3t@db.example.com:3306/gitslice?sslmode=require&timeout=5s")
		if err != nil {
			t.Fatalf("NormalizeMySQLDSN: %v", err)
		}
		cfg, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("ParseDSN: %v", err)
		}
		if cfg.User != "alice" || cfg.Passwd != "s3cr3t" || cfg.Addr != "db.example.com:3306" || cfg.DBName != "gitslice" {
			t.Fatalf("unexpected parsed config: %+v", cfg)
		}
		if cfg.TLSConfig != "true" || !cfg.ParseTime || cfg.Loc != time.UTC || cfg.MultiStatements {
			t.Fatalf("unexpected tls/time/multistatements: tls=%q parseTime=%v loc=%v multi=%v", cfg.TLSConfig, cfg.ParseTime, cfg.Loc, cfg.MultiStatements)
		}
		if cfg.Collation != "utf8mb4_bin" {
			t.Fatalf("collation = %q, want utf8mb4_bin", cfg.Collation)
		}
		if cfg.Params["time_zone"] != "'+00:00'" {
			t.Fatalf("time_zone = %q", cfg.Params["time_zone"])
		}
		if !strings.Contains(cfg.Params["sql_mode"], "NO_BACKSLASH_ESCAPES") {
			t.Fatalf("sql_mode = %q", cfg.Params["sql_mode"])
		}
	})

	t.Run("tidb url defaults to port 4000", func(t *testing.T) {
		dsn, err := NormalizeMySQLDSN("tidb://root:pw@gateway.tidbcloud.com/gitslice?tls=true")
		if err != nil {
			t.Fatalf("NormalizeMySQLDSN: %v", err)
		}
		cfg, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("ParseDSN: %v", err)
		}
		if cfg.Addr != "gateway.tidbcloud.com:4000" || cfg.TLSConfig != "true" {
			t.Fatalf("unexpected tidb config: addr=%q tls=%q", cfg.Addr, cfg.TLSConfig)
		}
	})

	t.Run("native dsn", func(t *testing.T) {
		dsn, err := NormalizeMySQLDSN("root:gitslice@tcp(127.0.0.1:13306)/gitslice_test")
		if err != nil {
			t.Fatalf("NormalizeMySQLDSN: %v", err)
		}
		cfg, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("ParseDSN: %v", err)
		}
		if !cfg.ParseTime || cfg.DBName != "gitslice_test" {
			t.Fatalf("unexpected native dsn config: %+v", cfg)
		}
	})

	t.Run("missing database name rejected", func(t *testing.T) {
		if _, err := NormalizeMySQLDSN("mysql://root:pw@127.0.0.1:3306/"); err == nil {
			t.Fatal("expected error for missing database name")
		}
	})
}

func TestMySQLDriversRegistered(t *testing.T) {
	if !storage.HasDriver("mysql") {
		t.Fatal("mysql driver not registered")
	}
	if !storage.HasDriver("tidb") {
		t.Fatal("tidb driver not registered")
	}
}

type sharedMySQLState struct {
	mu      sync.Mutex
	rawURL  string
	adminDB *sql.DB
	dbName  string
	store   *DB
	tables  []string
}

var sharedMySQL sharedMySQLState

func TestMain(m *testing.M) {
	if strings.TrimSpace(os.Getenv("GITSLICE_DB_MAX_OPEN_CONNS")) == "" {
		_ = os.Setenv("GITSLICE_DB_MAX_OPEN_CONNS", "6")
	}
	code := m.Run()
	sharedMySQL.close()
	dropPostgresTemplateDB()
	os.Exit(code)
}

func (s *sharedMySQLState) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.store != nil {
		_ = s.store.Close()
		s.store = nil
	}
	if s.adminDB != nil {
		if s.dbName != "" {
			_, _ = s.adminDB.ExecContext(context.Background(), fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", s.dbName))
		}
		_ = s.adminDB.Close()
		s.adminDB = nil
	}
	s.dbName = ""
	s.rawURL = ""
	s.tables = nil
}

// newMySQLTestDB returns a clean, fully migrated MySQL/TiDB database under
// GITSLICE_TEST_MYSQL_URL. To avoid running ~88 DDL migrations per subtest
// (which takes ~40s per DB on TiDB), it migrates one shared database per test
// process and resets all user tables via DELETE FROM between tests.
func newMySQLTestDB(t *testing.T) (context.Context, *DB, *filesystem.Store) {
	t.Helper()
	rawURL := strings.TrimSpace(os.Getenv("GITSLICE_TEST_MYSQL_URL"))
	if rawURL == "" {
		t.Skip("GITSLICE_TEST_MYSQL_URL is not set")
	}
	ctx := context.Background()

	sharedMySQL.mu.Lock()
	if sharedMySQL.store == nil || sharedMySQL.rawURL != rawURL {
		sharedMySQL.mu.Unlock()
		sharedMySQL.close()
		sharedMySQL.mu.Lock()
		if err := sharedMySQL.initLocked(ctx, rawURL); err != nil {
			sharedMySQL.mu.Unlock()
			t.Fatalf("%v", err)
		}
	}
	store := sharedMySQL.store
	tables := sharedMySQL.tables
	sharedMySQL.mu.Unlock()

	resetMySQLTables(t, ctx, store, tables)

	objectStore, err := filesystem.New(t.TempDir())
	if err != nil {
		t.Fatalf("filesystem.New: %v", err)
	}
	trees := treestore.New(objectStore)
	store.SetTreeStore(trees)
	store.SetSecretsBox(nil)
	if err := trees.EnsureEmptyRoot(ctx); err != nil {
		t.Fatalf("EnsureEmptyRoot: %v", err)
	}
	if err := store.seedBootstrap(ctx); err != nil {
		t.Fatalf("seedBootstrap: %v", err)
	}
	return ctx, store, objectStore
}

func (s *sharedMySQLState) initLocked(ctx context.Context, rawURL string) error {
	baseDSN, err := NormalizeMySQLDSN(rawURL)
	if err != nil {
		return fmt.Errorf("NormalizeMySQLDSN: %w", err)
	}
	baseCfg, err := mysql.ParseDSN(baseDSN)
	if err != nil {
		return fmt.Errorf("ParseDSN: %w", err)
	}

	adminDB, err := sql.Open("mysql", baseDSN)
	if err != nil {
		return fmt.Errorf("open mysql admin db: %w", err)
	}
	if err := adminDB.PingContext(ctx); err != nil {
		_ = adminDB.Close()
		return fmt.Errorf("ping mysql admin db: %w", err)
	}

	id, err := objectid.RandomID("gs")
	if err != nil {
		_ = adminDB.Close()
		return fmt.Errorf("RandomID: %w", err)
	}
	dbName := "test_" + strings.ReplaceAll(id, "-", "_")
	if len(dbName) > 48 {
		dbName = dbName[:48]
	}

	if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE `%s` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin", dbName)); err != nil {
		_ = adminDB.Close()
		return fmt.Errorf("create test database %s: %w", dbName, err)
	}

	testCfg := *baseCfg
	testCfg.DBName = dbName
	isTiDB := strings.HasPrefix(strings.ToLower(rawURL), "tidb://")
	var store *DB
	if isTiDB {
		store, err = OpenTiDB(ctx, testCfg.FormatDSN())
	} else {
		store, err = OpenMySQL(ctx, testCfg.FormatDSN())
	}
	if err != nil {
		_, _ = adminDB.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		_ = adminDB.Close()
		return fmt.Errorf("open mysql/tidb: %w", err)
	}

	if err := store.Migrate(ctx); err != nil {
		_ = store.Close()
		_, _ = adminDB.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		_ = adminDB.Close()
		return fmt.Errorf("Migrate(mysql): %w", err)
	}

	rows, err := store.db.QueryContext(ctx, `
		select table_name
		from information_schema.tables
		where table_schema = database()
		  and table_type = 'BASE TABLE'
		  and table_name not in ('schema_migrations', 'schema_migration_locks')
		order by table_name
	`)
	if err != nil {
		_ = store.Close()
		_, _ = adminDB.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		_ = adminDB.Close()
		return fmt.Errorf("list mysql tables: %w", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			_ = store.Close()
			_, _ = adminDB.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
			_ = adminDB.Close()
			return fmt.Errorf("scan mysql table name: %w", err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil {
		_ = store.Close()
		_, _ = adminDB.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", dbName))
		_ = adminDB.Close()
		return fmt.Errorf("close mysql table rows: %w", err)
	}

	s.rawURL = rawURL
	s.adminDB = adminDB
	s.dbName = dbName
	s.store = store
	s.tables = tables
	return nil
}

// resetMySQLTables clears all user tables on a single pinned connection using
// DELETE FROM (DML, <1ms per empty/small table on TiDB, avoiding TiDB's slow
// global DDL lock on TRUNCATE TABLE).
func resetMySQLTables(t *testing.T, ctx context.Context, store *DB, tables []string) {
	t.Helper()
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn for mysql table reset: %v", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "SET FOREIGN_KEY_CHECKS = 0"); err != nil {
		t.Fatalf("disable foreign_key_checks: %v", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "SET FOREIGN_KEY_CHECKS = 1")
	}()
	for _, tbl := range tables {
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("DELETE FROM `%s`", tbl)); err != nil {
			t.Fatalf("reset table %s: %v", tbl, err)
		}
	}
}

func TestMySQLMigrateIdempotentAndConcurrent(t *testing.T) {
	ctx, store, _ := newMySQLTestDB(t)

	// Re-running Migrate concurrently must succeed cleanly without errors.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- store.Migrate(ctx)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Migrate failed: %v", err)
		}
	}

	// Verify backend does not advertise Postgres native cluster bus.
	backend := store.Backend()
	wantDriver := "mysql"
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(os.Getenv("GITSLICE_TEST_MYSQL_URL"))), "tidb://") {
		wantDriver = "tidb"
	}
	if backend.Driver() != wantDriver {
		t.Fatalf("Driver() = %q, want %s", backend.Driver(), wantDriver)
	}
	if _, ok := backend.(storage.ClusterBusProvider); ok {
		t.Fatal("MySQL backend should not implement storage.ClusterBusProvider")
	}
}

func TestMySQLStorageConformance(t *testing.T) {
	storagetest.RunContractSuite(t, func(t *testing.T) storagetest.Fixture {
		ctx, store, objectStore := newMySQLTestDB(t)
		box, err := secretbox.New(base64.StdEncoding.EncodeToString(make([]byte, 32)))
		if err != nil {
			t.Fatalf("secretbox.New: %v", err)
		}
		store.SetSecretsBox(box)
		seedMySQLDevFixture(t, ctx, store)
		backend := store.Backend()
		return storagetest.Fixture{
			Auth:        backend.Auth(),
			Blobs:       backend.Blobs(),
			Changesets:  backend.Changesets(),
			Derived:     backend.Changesets(),
			Repository:  backend.Repository(),
			Slices:      backend.Slices(),
			Runners:     backend.Runners(),
			Workflows:   backend.Workflows(),
			Coordinator: backend.Coordinator(),
			NewLimiter:  backend.NewRateLimiter,
			Objects:     objectStore,
			AccountSlug: "acme",
			AuthorID:    "user_alice",
			ReviewerID:  "user_bob",
			SliceID:     "slice_acme_payment",
			SliceRef:    &corev1.SliceRef{Account: "acme", Slice: "payment"},
			PathPrefix:  "/acme/payment",
		}
	})
}

func seedMySQLDevFixture(t *testing.T, ctx context.Context, store *DB) {
	t.Helper()
	seedStoreTestFixture(t, ctx, store)
}

// TestMySQLStoresExtended exercises the secondary metadata stores beyond the
// core storagetest contract suite (agents, automations, events, feedback,
// blame, git mirrors, orgs/invites/scoped API keys, stacks, tags, and packed
// objects) against a real MySQL or TiDB instance.
func TestMySQLStoresExtended(t *testing.T) {
	ctx, store, objectStore := newMySQLTestDB(t)
	seedMySQLDevFixture(t, ctx, store)
	b := store.Backend()

	t.Run("RunnerStore", func(t *testing.T) {
		r1, err := b.Runners().RegisterRunner(ctx, storage.RunnerInput{
			SubjectID: "user_alice",
			Account:   "acme",
			Name:      "runner-1",
			Runtime:   "claude",
			Version:   "1.0.0",
		})
		if err != nil {
			t.Fatalf("RegisterRunner 1: %v", err)
		}
		r2, err := b.Runners().RegisterRunner(ctx, storage.RunnerInput{
			SubjectID: "user_alice",
			Account:   "acme",
			Name:      "runner-2",
			Runtime:   "claude",
			Version:   "1.0.0",
		})
		if err != nil {
			t.Fatalf("RegisterRunner 2: %v", err)
		}
		renamed, err := b.Runners().RenameRunner(ctx, r1.Id, "Primary Runner")
		if err != nil || renamed.DisplayName != "Primary Runner" {
			t.Fatalf("RenameRunner: %v, %+v", err, renamed)
		}
		if _, err := b.Runners().RenameRunner(ctx, r2.Id, "primary runner"); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("expected ErrConflict on duplicate display name, got %v", err)
		}
		if err := b.Runners().ExposeRunner(ctx, r1.Id, "slice_acme_payment", "user_alice"); err != nil {
			t.Fatalf("ExposeRunner: %v", err)
		}
		if err := b.Runners().ExposeRunner(ctx, r1.Id, "slice_acme_payment", "user_alice"); err != nil {
			t.Fatalf("ExposeRunner idempotent: %v", err)
		}
		exposures, err := b.Runners().ListRunnerExposures(ctx, []string{r1.Id, r2.Id})
		if err != nil || len(exposures[r1.Id]) != 1 {
			t.Fatalf("ListRunnerExposures: err=%v exposures=%v", err, exposures)
		}
		byIDs, err := b.Runners().GetRunnersByIDs(ctx, []string{r1.Id, r2.Id})
		if err != nil || len(byIDs) != 2 {
			t.Fatalf("GetRunnersByIDs: err=%v len=%d", err, len(byIDs))
		}
		forAcct, err := b.Runners().ListRunnersForAccounts(ctx, []string{"acme"})
		if err != nil || len(forAcct) != 2 {
			t.Fatalf("ListRunnersForAccounts: err=%v len=%d", err, len(forAcct))
		}
	})

	t.Run("WorkflowV2Store", func(t *testing.T) {
		if err := b.Workflows().PutRevision(ctx, storage.WorkflowRevisionRecord{
			RevisionDigest:   "sha256:mysql_ext_rev",
			AccountID:        "acme",
			WorkflowID:       "payment/ci-lint",
			CompiledSpecJSON: `{"id":"payment/ci-lint"}`,
			AuthorityDigest:  "sha256:mysql_ext_auth",
		}); err != nil {
			t.Fatalf("PutRevision: %v", err)
		}
		evID, _, err := b.Workflows().IngestDeduplicatedEvent(ctx, storage.WorkflowEventRecord{
			ID: "evt_mysql_ext_1", AccountID: "acme", Kind: "changeset.submitted", RootEventID: "evt_mysql_ext_1", TrustLevel: "trusted",
		}, "", "", "", 0)
		if err != nil {
			t.Fatalf("IngestDeduplicatedEvent: %v", err)
		}
		inv, _, err := b.Workflows().CreateOrGetInvocation(ctx, storage.WorkflowInvocationRecord{
			ID:             "inv_mysql_ext_1",
			AccountID:      "acme",
			WorkflowID:     "payment/ci-lint",
			EventID:        evID,
			RevisionDigest: "sha256:mysql_ext_rev",
			InvocationKey:  "mysql-ext-1",
			TrustLevel:     "trusted",
			MaxAttempts:    2,
		})
		if err != nil || inv.ID != "inv_mysql_ext_1" {
			t.Fatalf("CreateOrGetInvocation: err=%v inv=%+v", err, inv)
		}
		run := storage.WorkflowRunRecord{
			ID:              "wrun_mysql_ext_1",
			InvocationID:    inv.ID,
			AccountID:       "acme",
			WorkflowID:      "payment/ci-lint",
			Folder:          "/acme/payment",
			Action:          "http",
			EventID:         "evt_wf_1",
			EventKind:       "changeset.submitted",
			TriggeredBy:     "user_alice",
			ExecutionTarget: "hosted",
			TrustClass:      "hosted",
		}
		if err := b.Workflows().CreateRootRun(ctx, run); err != nil {
			t.Fatalf("CreateRootRun: %v", err)
		}
		started, lease, err := b.Workflows().StartHostedRun(ctx, run.ID, "lease_mysql_ext_1", 0, time.Minute)
		if err != nil || started.Phase != "running" || lease.ExecutionEpoch != 1 {
			t.Fatalf("StartHostedRun: err=%v run=%+v lease=%+v", err, started, lease)
		}
		if err := b.Workflows().SetRunOutput(ctx, run.ID, lease.ExecutionEpoch, "artifact_url", "https://example.com/a"); err != nil {
			t.Fatalf("SetRunOutput: %v", err)
		}
		_, seq1, err := b.Workflows().AppendRunLog(ctx, run.ID, lease.ExecutionEpoch, 0, "stdout", "line 1\n")
		if err != nil || seq1 != 1 {
			t.Fatalf("AppendRunLog 1: err=%v seq=%d", err, seq1)
		}
		_, seq2, err := b.Workflows().AppendRunLog(ctx, run.ID, lease.ExecutionEpoch, 0, "stderr", "line 2\n")
		if err != nil || seq2 != 2 {
			t.Fatalf("AppendRunLog 2: err=%v seq=%d", err, seq2)
		}
		logs, _, _, _, err := b.Workflows().ListRunLogs(ctx, run.ID, 0, 10)
		if err != nil || len(logs) != 2 {
			t.Fatalf("ListRunLogs: err=%v len=%d", err, len(logs))
		}
		if err := b.Workflows().StageArtifact(ctx, storage.WorkflowArtifactRecord{
			ID:        "art_mysql_ext_1",
			AccountID: "acme",
			RunID:     run.ID,
			RootRunID: run.ID,
			Attempt:   1,
			Folder:    "/acme/payment",
			Name:      "report.txt",
			SHA256:    strings.Repeat("a", 64),
			SizeBytes: 123,
			State:     "staged",
			ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
		}, lease.ExecutionEpoch); err != nil {
			t.Fatalf("StageArtifact: %v", err)
		}
		if err := b.Workflows().UpsertWorkflowCache(ctx, storage.WorkflowCacheRecord{
			AccountID:   "acme",
			Folder:      "/acme/payment",
			CacheKey:    "go-mod-v1-abc",
			RuntimeArch: "linux/amd64",
			SHA256:      strings.Repeat("b", 64),
			SizeBytes:   456,
			ExpiresAt:   time.Now().UTC().Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("UpsertWorkflowCache: %v", err)
		}
		cached, err := b.Workflows().GetWorkflowCache(ctx, "acme", "/acme/payment", "go-mod-v1-abc", "linux/amd64")
		if err != nil || cached.CacheKey != "go-mod-v1-abc" {
			t.Fatalf("GetWorkflowCache: err=%v cached=%+v", err, cached)
		}
		exit0 := 0
		if _, err := b.Workflows().FinishRunAndPromoteStaged(ctx, run.ID, lease.ExecutionEpoch, "success", "none", &exit0); err != nil {
			t.Fatalf("FinishRunAndPromoteStaged: %v", err)
		}
		arts, err := b.Workflows().ListRunArtifacts(ctx, run.ID, 1, true)
		if err != nil || len(arts) != 1 || arts[0].Name != "report.txt" {
			t.Fatalf("ListRunArtifacts(promoted): err=%v arts=%+v", err, arts)
		}
		outs, err := b.Workflows().ListRunOutputs(ctx, run.ID)
		if err != nil || outs["artifact_url"] != "https://example.com/a" {
			t.Fatalf("ListRunOutputs: err=%v outs=%+v", err, outs)
		}
	})

	t.Run("EventAndFeedbackAndBlameStores", func(t *testing.T) {
		evt, err := b.Events().AppendEvent(ctx, storage.Event{
			Kind:           "slice.tag.created",
			SliceID:        "slice_acme_payment",
			ActorSubjectID: "user_alice",
			ChangedPaths:   []string{"/acme/payment/a.txt"},
		})
		if err != nil {
			t.Fatalf("AppendEvent: %v", err)
		}
		claimed, err := b.Events().ClaimEvents(ctx, 10, time.Minute)
		if err != nil || len(claimed) == 0 || claimed[len(claimed)-1].ID != evt.ID {
			t.Fatalf("ClaimEvents: err=%v claimed=%+v", err, claimed)
		}
		if err := b.Events().CompleteEvent(ctx, evt.ID); err != nil {
			t.Fatalf("CompleteEvent: %v", err)
		}

		ref, err := b.Repository().GetRef(ctx, storage.DefaultTargetRef)
		if err != nil {
			t.Fatalf("GetRef: %v", err)
		}
		if err := b.Blames().PutBlameSnapshot(ctx, storage.BlameSnapshot{
			CommitID:    ref.CommitId,
			Path:        "/acme/payment/readme.txt",
			ContentHash: strings.Repeat("c", 64),
			Owners:      []string{ref.CommitId, ref.CommitId},
		}); err != nil {
			t.Fatalf("PutBlameSnapshot: %v", err)
		}
		snaps, err := b.Blames().BlameSnapshots(ctx, []string{ref.CommitId})
		if err != nil || len(snaps[ref.CommitId]) != 1 {
			t.Fatalf("BlameSnapshots: err=%v snaps=%+v", err, snaps)
		}
	})

	t.Run("GitMirrorStore", func(t *testing.T) {
		m, err := b.GitMirrors().PutGitMirror(ctx, storage.GitMirror{
			SliceID:   "slice_acme_payment",
			URL:       "https://github.com/acme/payment.git",
			Branch:    "main",
			CreatedBy: "user_alice",
		})
		if err != nil || m.URL != "https://github.com/acme/payment.git" {
			t.Fatalf("PutGitMirror: err=%v m=%+v", err, m)
		}
		if err := b.GitMirrors().MarkGitMirrorsPending(ctx, []string{"slice_acme_payment"}, true); err != nil {
			t.Fatalf("MarkGitMirrorsPending: %v", err)
		}
		due, err := b.GitMirrors().ClaimDueGitMirrors(ctx, 10, time.Minute)
		if err != nil || len(due) != 1 {
			t.Fatalf("ClaimDueGitMirrors: err=%v len=%d", err, len(due))
		}
		if err := b.GitMirrors().FinishGitMirror(ctx, "slice_acme_payment", storage.GitMirrorPush{
			OK:  true,
			Seq: due[0].PendingSeq,
		}); err != nil {
			t.Fatalf("FinishGitMirror: %v", err)
		}
		if err := b.GitMirrors().EnqueueChangesetMirror(ctx, "slice_acme_payment", "cs_mirror_1", "ps_1", storage.GitMirrorChangesetActionPush); err != nil {
			t.Fatalf("EnqueueChangesetMirror: %v", err)
		}
		tasks, err := b.GitMirrors().ClaimDueChangesetMirrors(ctx, 10, time.Minute)
		if err != nil || len(tasks) != 1 || tasks[0].ChangesetID != "cs_mirror_1" {
			t.Fatalf("ClaimDueChangesetMirrors: err=%v tasks=%+v", err, tasks)
		}
		if err := b.GitMirrors().RenewChangesetMirrorLease(ctx, "slice_acme_payment", "cs_mirror_1", 2*time.Minute); err != nil {
			t.Fatalf("RenewChangesetMirrorLease: %v", err)
		}
		if err := b.GitMirrors().ResetPendingChangesetMirrors(ctx, "slice_acme_payment"); err != nil {
			t.Fatalf("ResetPendingChangesetMirrors: %v", err)
		}
		byCS, err := b.GitMirrors().GetChangesetMirrorsByChangesets(ctx, []string{"cs_mirror_1"})
		if err != nil || byCS["cs_mirror_1"].ChangesetID != "cs_mirror_1" {
			t.Fatalf("GetChangesetMirrorsByChangesets: err=%v byCS=%+v", err, byCS)
		}
	})

	t.Run("AuthOrgsAgentsAndScopedKeys", func(t *testing.T) {
		extID, err := b.Auth().EnsureExternalSubject(ctx, "clerk", "ext_user_1", "External User")
		if err != nil || extID == "" {
			t.Fatalf("EnsureExternalSubject: err=%v id=%q", err, extID)
		}
		if err := b.Auth().CreateOrganization(ctx, "beta-org", []string{"user_alice"}, "user_alice"); err != nil {
			t.Fatalf("CreateOrganization: %v", err)
		}
		inv, err := b.Auth().UpsertAccountInvitation(ctx, "beta-org", "user_bob", "member", "user_alice")
		if err != nil || inv.Role != "member" {
			t.Fatalf("UpsertAccountInvitation: err=%v inv=%+v", err, inv)
		}
		role, err := b.Auth().AcceptAccountInvitation(ctx, "beta-org", "user_bob")
		if err != nil || role != "member" {
			t.Fatalf("AcceptAccountInvitation: err=%v role=%q", err, role)
		}
		prev, err := b.Auth().SetAccountAvatar(ctx, "beta-org", "avatars/beta.png")
		if err != nil || prev != "" {
			t.Fatalf("SetAccountAvatar 1: err=%v prev=%q", err, prev)
		}
		prev, err = b.Auth().SetAccountAvatar(ctx, "beta-org", "avatars/beta2.png")
		if err != nil || prev != "avatars/beta.png" {
			t.Fatalf("SetAccountAvatar 2: err=%v prev=%q", err, prev)
		}

		// Scoped API key with JSON slice_ids array.
		key, secret, _, _, err := b.Auth().CreateAPIKey(ctx, storage.CreateAPIKeyInput{
			ActorID:       "user_alice",
			Name:          "scoped-key",
			HasSliceScope: true,
			SliceIDs:      []string{"slice_acme_payment"},
			MaxRole:       "reader",
		})
		if err != nil || !key.HasSliceScope || len(key.SliceIDs) != 1 || key.SliceIDs[0] != "slice_acme_payment" {
			t.Fatalf("CreateAPIKey scoped: err=%v key=%+v", err, key)
		}
		resolved, err := b.Auth().AuthenticateToken(ctx, secret)
		if err != nil || !resolved.HasSliceScope || len(resolved.SliceIDs) != 1 || resolved.SliceIDs[0] != "slice_acme_payment" {
			t.Fatalf("AuthenticateToken scoped: err=%v principal=%+v", err, resolved)
		}

		// Delegated agent + agent invite.
		delegated, err := b.Auth().CreateDelegatedAgent(ctx, storage.CreateDelegatedAgentInput{
			ActorID:   "user_alice",
			Username:  "bot-alpha",
			SliceID:   "slice_acme_payment",
			SliceRole: "writer",
		})
		if err != nil || delegated.Account != "bot-alpha" {
			t.Fatalf("CreateDelegatedAgent: err=%v res=%+v", err, delegated)
		}
		invite, err := b.Auth().CreateAgentInvite(ctx, storage.CreateAgentInviteInput{
			ActorID:           "user_alice",
			SuggestedUsername: "bot-beta",
			SliceID:           "slice_acme_payment",
			SliceAccount:      "acme",
			SliceSlug:         "payment",
			SliceRole:         "reader",
		})
		if err != nil || invite.Token == "" {
			t.Fatalf("CreateAgentInvite: err=%v res=%+v", err, invite)
		}
		joined, err := b.Auth().JoinAgentInvite(ctx, storage.JoinAgentInviteInput{Token: invite.Token})
		if err != nil || joined.Account != "bot-beta" {
			t.Fatalf("JoinAgentInvite: err=%v res=%+v", err, joined)
		}
	})

	t.Run("SlicesTagsStacksAndPackedObjects", func(t *testing.T) {
		listed, _, err := b.Slices().ListSorted(ctx, "acme", "all", "user_alice", "", 20, true, storage.SliceSortActive)
		if err != nil || len(listed) == 0 {
			t.Fatalf("ListSorted: err=%v len=%d", err, len(listed))
		}
		ref, err := b.Repository().GetRef(ctx, storage.DefaultTargetRef)
		if err != nil {
			t.Fatalf("GetRef: %v", err)
		}
		tag, created, err := b.Slices().CreateTag(ctx, storage.SliceTag{
			SliceID:   "slice_acme_payment",
			Name:      "v1.0.0",
			CommitID:  ref.CommitId,
			Message:   "release 1",
			CreatedBy: "user_alice",
		})
		if err != nil || !created || tag.Name != "v1.0.0" {
			t.Fatalf("CreateTag: err=%v created=%v tag=%+v", err, created, tag)
		}
		tags, err := b.Slices().ListTags(ctx, "slice_acme_payment")
		if err != nil || len(tags) != 1 {
			t.Fatalf("ListTags: err=%v len=%d", err, len(tags))
		}
		stack, err := b.Changesets().CreateStack(ctx, "user_alice", &corev1.CreateStackRequest{
			AuthoringSlice: &corev1.SliceRef{Account: "acme", Slice: "payment"},
			Title:          "MySQL stack",
		})
		if err != nil || stack.Title != "MySQL stack" {
			t.Fatalf("CreateStack: err=%v stack=%+v", err, stack)
		}
		if err := b.PackedObjects().RecordPack(ctx, "pack_1", []packed.IndexedEntry{
			{ObjectKey: "blobs/obj1", Offset: 0, Length: 128},
			{ObjectKey: "blobs/obj2", Offset: 128, Length: 256},
		}); err != nil {
			t.Fatalf("RecordPack: %v", err)
		}
		loc, ok, err := b.PackedObjects().Lookup(ctx, "blobs/obj2")
		if err != nil || !ok || loc.PackKey != "pack_1" || loc.Offset != 128 {
			t.Fatalf("PackedObjects.Lookup: err=%v ok=%v loc=%+v", err, ok, loc)
		}
	})

	t.Run("ProvisionalPathHeads", func(t *testing.T) {
		check := func(targetRef string, exactPaths, deletePrefixes []string) bool {
			t.Helper()
			var conflict bool
			err := execInTx(ctx, store.db, func(tx *sql.Tx) error {
				var err error
				conflict, err = hasConflictingProvisionalPathHeadsTx(ctx, tx, targetRef, exactPaths, deletePrefixes)
				return err
			})
			if err != nil {
				t.Fatalf("hasConflictingProvisionalPathHeadsTx(%q): %v", targetRef, err)
			}
			return conflict
		}
		if check(DefaultTargetRef, []string{"/acme/payment/provisional.go"}, []string{"/acme/payment"}) {
			t.Fatal("expected false with empty pending_publish on MySQL")
		}
		base := getTestRef(t, ctx, store)
		blobID, hash := upsertTestBlobObject(t, ctx, store, objectStore, "package payment\nconst MySQL = 1\n")
		ps := createDraftPatchsetWithEdits(t, ctx, store, base.CommitId, []*corev1.FileEdit{
			{Op: "upsert", Path: "/acme/payment/mysql_sub/provisional.go", BlobId: blobID, ContentHash: hash, Mode: 0o100644},
		})
		if _, err := store.Changesets().Submit(ctx, ps.ChangesetId, ps.Id); err != nil {
			t.Fatalf("Submit: %v", err)
		}
		if !check(DefaultTargetRef, []string{"/acme/payment/mysql_sub/provisional.go"}, nil) {
			t.Fatal("expected exact-path provisional conflict on MySQL")
		}
		if !check(DefaultTargetRef, nil, []string{"/acme/payment/mysql_sub"}) {
			t.Fatal("expected delete-prefix provisional conflict on MySQL")
		}
		if check(DefaultTargetRef, []string{"/acme/payment/mysql_sub/other.go"}, []string{"/acme/payment/mysql_sub2"}) {
			t.Fatal("expected no provisional conflict for unrelated path/prefix on MySQL")
		}
		if check(storage.AccountMainRef("other"), []string{"/acme/payment/mysql_sub/provisional.go"}, []string{"/acme/payment/mysql_sub"}) {
			t.Fatal("pending row on DefaultTargetRef unexpectedly blocked another ref on MySQL")
		}
		if n, err := store.Changesets().PublishPending(ctx, 10); err != nil || n != 1 {
			t.Fatalf("PublishPending = (%d, %v), want (1, nil)", n, err)
		}
		if check(DefaultTargetRef, []string{"/acme/payment/mysql_sub/provisional.go"}, []string{"/acme/payment/mysql_sub"}) {
			t.Fatal("expected fast-path false after publish drained pending_publish on MySQL")
		}
	})

	t.Run("CodeIntelStore", func(t *testing.T) {
		ci, err := b.CodeIntel().CreateCodeIntelIndex(ctx, storage.CreateCodeIntelIndexInput{
			SliceID:             "slice_acme_payment",
			Slice:               &corev1.SliceRef{Account: "acme", Slice: "payment"},
			CommitID:            "sha256:mysql_commit_1",
			IndexerName:         "scip-go",
			IndexerVersion:      "0.1.25",
			RootObjectKey:       "codeintel/slice_acme_payment/ci_mysql_1",
			DocumentCount:       12,
			SymbolCount:         48,
			OccurrenceCount:     320,
			SizeBytes:           4096,
			UploadedBySubjectID: "user_alice",
		})
		if err != nil {
			t.Fatalf("CreateCodeIntelIndex: %v", err)
		}
		got, err := b.CodeIntel().GetCodeIntelIndex(ctx, ci.Index.GetId())
		if err != nil || got.RootObjectKey != "codeintel/slice_acme_payment/ci_mysql_1" {
			t.Fatalf("GetCodeIntelIndex: %v, %+v", err, got)
		}
		byCommit, err := b.CodeIntel().ListCodeIntelIndexes(ctx, "slice_acme_payment", "sha256:mysql_commit_1", 10)
		if err != nil || len(byCommit) != 1 {
			t.Fatalf("ListCodeIntelIndexes(commit): err=%v len=%d", err, len(byCommit))
		}
		all, err := b.CodeIntel().ListCodeIntelIndexes(ctx, "slice_acme_payment", "", 10)
		if err != nil || len(all) != 1 {
			t.Fatalf("ListCodeIntelIndexes(all): err=%v len=%d", err, len(all))
		}
		if err := b.CodeIntel().DeleteCodeIntelIndex(ctx, ci.Index.GetId()); err != nil {
			t.Fatalf("DeleteCodeIntelIndex: %v", err)
		}
		if _, err := b.CodeIntel().GetCodeIntelIndex(ctx, ci.Index.GetId()); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("expected ErrNotFound after delete, got %v", err)
		}
	})
}
