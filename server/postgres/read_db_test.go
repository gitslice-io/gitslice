package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/internal/sqldb"
	"gitslice.io/gitslice/server/storage"
)

type recordedSQLOp struct {
	dsn   string
	kind  string // "query", "exec", "begin", "ping"
	query string
	args  []driver.Value
}

type cannedSQLRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *cannedSQLRows) Columns() []string { return r.cols }
func (r *cannedSQLRows) Close() error      { return nil }
func (r *cannedSQLRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

type recordingSQLDriver struct {
	mu      sync.Mutex
	ops     []recordedSQLOp
	handler func(dsn, query string, args []driver.Value) (driver.Rows, bool)
}

func (d *recordingSQLDriver) record(dsn, kind, query string, args []driver.Value) {
	d.mu.Lock()
	var copied []driver.Value
	if len(args) > 0 {
		copied = append([]driver.Value(nil), args...)
	}
	d.ops = append(d.ops, recordedSQLOp{dsn: dsn, kind: kind, query: query, args: copied})
	d.mu.Unlock()
}

func (d *recordingSQLDriver) reset() {
	d.mu.Lock()
	d.ops = nil
	d.handler = nil
	d.mu.Unlock()
}

func (d *recordingSQLDriver) setHandler(fn func(dsn, query string, args []driver.Value) (driver.Rows, bool)) {
	d.mu.Lock()
	d.ops = nil
	d.handler = fn
	d.mu.Unlock()
}

func (d *recordingSQLDriver) snapshot() []recordedSQLOp {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]recordedSQLOp, len(d.ops))
	copy(out, d.ops)
	return out
}

func (d *recordingSQLDriver) queryRows(dsn, query string, args []driver.Value) driver.Rows {
	d.mu.Lock()
	h := d.handler
	d.mu.Unlock()
	if h != nil {
		if rows, ok := h(dsn, query, args); ok {
			return rows
		}
	}
	return &emptyRecordingRows{}
}

func (d *recordingSQLDriver) Open(name string) (driver.Conn, error) {
	return &recordingSQLConn{drv: d, dsn: name}, nil
}

type recordingSQLConn struct {
	drv *recordingSQLDriver
	dsn string
}

func (c *recordingSQLConn) Prepare(query string) (driver.Stmt, error) {
	return &recordingSQLStmt{conn: c, query: query}, nil
}
func (c *recordingSQLConn) Close() error { return nil }
func (c *recordingSQLConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *recordingSQLConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	c.drv.record(c.dsn, "begin", "", nil)
	return &recordingSQLTx{}, nil
}

func (c *recordingSQLConn) Ping(_ context.Context) error {
	c.drv.record(c.dsn, "ping", "", nil)
	return nil
}

func (c *recordingSQLConn) CheckNamedValue(_ *driver.NamedValue) error {
	return nil
}

func namedValuesToValues(in []driver.NamedValue) []driver.Value {
	if len(in) == 0 {
		return nil
	}
	out := make([]driver.Value, len(in))
	for i, nv := range in {
		out[i] = nv.Value
	}
	return out
}

func (c *recordingSQLConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	vals := namedValuesToValues(args)
	c.drv.record(c.dsn, "query", query, vals)
	return c.drv.queryRows(c.dsn, query, vals), nil
}

func (c *recordingSQLConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.drv.record(c.dsn, "exec", query, namedValuesToValues(args))
	return driver.RowsAffected(1), nil
}

type recordingSQLStmt struct {
	conn  *recordingSQLConn
	query string
}

func (s *recordingSQLStmt) Close() error  { return nil }
func (s *recordingSQLStmt) NumInput() int { return -1 }
func (s *recordingSQLStmt) Exec(args []driver.Value) (driver.Result, error) {
	s.conn.drv.record(s.conn.dsn, "exec", s.query, args)
	return driver.RowsAffected(1), nil
}
func (s *recordingSQLStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.conn.drv.record(s.conn.dsn, "query", s.query, args)
	return s.conn.drv.queryRows(s.conn.dsn, s.query, args), nil
}

type recordingSQLTx struct{}

func (t *recordingSQLTx) Commit() error   { return nil }
func (t *recordingSQLTx) Rollback() error { return nil }

type emptyRecordingRows struct{}

func (r *emptyRecordingRows) Columns() []string { return []string{"c"} }
func (r *emptyRecordingRows) Close() error      { return nil }
func (r *emptyRecordingRows) Next(_ []driver.Value) error {
	return io.EOF
}

var (
	recordingDriverOnce sync.Once
	testRecordingDriver = &recordingSQLDriver{}
)

const testRecordingDriverName = "gitslice-test-read-routing"

func registerTestRecordingDriver() {
	recordingDriverOnce.Do(func() {
		sql.Register(testRecordingDriverName, testRecordingDriver)
	})
}

type testRecordingDialect struct {
	sqldb.Dialect
}

func (testRecordingDialect) DriverName() string { return testRecordingDriverName }

func TestReadDBRoutingAndFallback(t *testing.T) {
	registerTestRecordingDriver()
	ctx := context.Background()
	dialect := testRecordingDialect{Dialect: defaultDialect}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// 1. Without ReadDatabaseURL, ReadSQLDB() reuses primary db and opens no read pool.
	testRecordingDriver.reset()
	primaryOnly, err := OpenWithDialectAndOptions(ctx, dialect, "primary-only", DBOptions{})
	if err != nil {
		t.Fatalf("OpenWithDialectAndOptions primary-only: %v", err)
	}
	if primaryOnly.ReadSQLDB() != primaryOnly.SQLDB() {
		t.Fatal("expected ReadSQLDB() == SQLDB() when ReadDatabaseURL is empty")
	}
	testRecordingDriver.reset()
	_, _ = primaryOnly.Repository().GetCommit(ctx, "sha256:abc")
	ops := testRecordingDriver.snapshot()
	if len(ops) != 1 || ops[0].dsn != "primary-only" {
		t.Fatalf("expected single query on primary-only, got ops=%+v", ops)
	}
	if err := primaryOnly.Close(); err != nil {
		t.Fatalf("close primaryOnly: %v", err)
	}

	// 2. With ReadDatabaseURL configured, Open validates replica once via Ping and routes
	// lag-tolerant read-only queries to replica while keeping linearizable/write queries on primary.
	testRecordingDriver.reset()
	t.Setenv("GITSLICE_DB_MAX_OPEN_CONNS", "2") // keep single primary pool (no publishDB) for clean assertions
	db, err := OpenWithDialectAndOptions(ctx, dialect, "primary", DBOptions{
		ReadDatabaseURL:  "replica",
		ReadMaxOpenConns: 7,
	})
	if err != nil {
		t.Fatalf("OpenWithDialectAndOptions with replica: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Fatalf("db.Close(): %v", err)
		}
	}()
	if db.ReadSQLDB() == db.SQLDB() {
		t.Fatal("expected ReadSQLDB() != SQLDB() when ReadDatabaseURL is set")
	}
	if got := db.ReadSQLDB().Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("ReadSQLDB MaxOpenConnections = %d, want 7", got)
	}
	startupOps := testRecordingDriver.snapshot()
	replicaPings := 0
	for _, op := range startupOps {
		if op.dsn == "replica" && op.kind == "ping" {
			replicaPings++
		}
	}
	if replicaPings != 1 {
		t.Fatalf("startup replica pings = %d, want 1 (ops=%+v)", replicaPings, startupOps)
	}

	assertAllOpsOnDSN := func(t *testing.T, label, wantDSN string, fn func()) {
		t.Helper()
		testRecordingDriver.reset()
		fn()
		recorded := testRecordingDriver.snapshot()
		if len(recorded) == 0 {
			t.Fatalf("%s: expected at least one SQL op, got 0", label)
		}
		for _, op := range recorded {
			if op.dsn != wantDSN {
				t.Fatalf("%s: op (%s %q) ran on %q, want %q", label, op.kind, strings.TrimSpace(op.query), op.dsn, wantDSN)
			}
		}
	}

	assertReplicaHitNoPrimary := func(t *testing.T, label string, handler func(dsn, query string, args []driver.Value) (driver.Rows, bool), fn func()) {
		t.Helper()
		testRecordingDriver.setHandler(handler)
		fn()
		recorded := testRecordingDriver.snapshot()
		if len(recorded) == 0 {
			t.Fatalf("%s: expected at least one SQL op, got 0", label)
		}
		for _, op := range recorded {
			if op.dsn != "replica" {
				t.Fatalf("%s (replica hit): op (%s %q) ran on %q, want 0 primary ops", label, op.kind, strings.TrimSpace(op.query), op.dsn)
			}
		}
	}

	// (a) Append-only/monotonic queries on replica HIT stay 100% on replica (0 primary queries).
	assertReplicaHitNoPrimary(t, "PackedObjects.Lookup hit", func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		return &cannedSQLRows{
			cols: []string{"pack_key", "byte_offset", "byte_length", "codec", "raw_length"},
			rows: [][]driver.Value{{"packs/p1", int64(10), int64(20), "raw", int64(20)}},
		}, true
	}, func() {
		loc, found, err := db.PackedObjects().Lookup(ctx, "blobs/abc")
		if err != nil || !found || loc.PackKey != "packs/p1" {
			t.Fatalf("PackedObjects.Lookup hit = (%+v, %v, %v)", loc, found, err)
		}
	})

	assertReplicaHitNoPrimary(t, "Repository.GetCommit hit", func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		return &cannedSQLRows{
			cols: []string{"id", "parent_ids", "root_tree_id", "author", "message", "created_at", "changed_paths"},
			rows: [][]driver.Value{{"sha256:c1", []byte(`[]`), "sha256:t1", "alice", "msg", now, []byte(`[]`)}},
		}, true
	}, func() {
		c, err := db.Repository().GetCommit(ctx, "sha256:c1")
		if err != nil || c.Id != "sha256:c1" {
			t.Fatalf("GetCommit hit = (%+v, %v)", c, err)
		}
	})

	assertReplicaHitNoPrimary(t, "Repository.GetCommits hit", func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		return &cannedSQLRows{
			cols: []string{"id", "parent_ids", "root_tree_id", "author", "message", "created_at", "changed_paths"},
			rows: [][]driver.Value{
				{"sha256:c1", []byte(`[]`), "sha256:t1", "alice", "m1", now, []byte(`[]`)},
				{"sha256:c2", []byte(`[]`), "sha256:t2", "alice", "m2", now, []byte(`[]`)},
			},
		}, true
	}, func() {
		got, err := db.Repository().GetCommits(ctx, []string{"sha256:c1", "sha256:c2", "sha256:c1"})
		if err != nil || len(got) != 2 {
			t.Fatalf("GetCommits hit = (%+v, %v)", got, err)
		}
	})

	assertReplicaHitNoPrimary(t, "Repository.RootTreeForCommit hit", func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		return &cannedSQLRows{
			cols: []string{"root_tree_id"},
			rows: [][]driver.Value{{"sha256:tree1"}},
		}, true
	}, func() {
		treeID, err := db.Repository().RootTreeForCommit(ctx, "sha256:c1")
		if err != nil || treeID != "sha256:tree1" {
			t.Fatalf("RootTreeForCommit hit = (%q, %v)", treeID, err)
		}
	})

	assertReplicaHitNoPrimary(t, "Repository.HasCommitWithRootTree hit", func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		return &cannedSQLRows{
			cols: []string{"exists"},
			rows: [][]driver.Value{{true}},
		}, true
	}, func() {
		exists, err := db.Repository().HasCommitWithRootTree(ctx, "sha256:t1")
		if err != nil || !exists {
			t.Fatalf("HasCommitWithRootTree hit = (%v, %v)", exists, err)
		}
	})

	assertReplicaHitNoPrimary(t, "Repository.ListCommitChain hit with FoundStop", func(dsn, query string, args []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		if strings.Contains(query, "from refs") {
			return &cannedSQLRows{cols: []string{"commit_id"}, rows: [][]driver.Value{{"sha256:head"}}}, true
		}
		if strings.Contains(query, "from commits") && len(args) > 0 && args[0] == "sha256:head" {
			return &cannedSQLRows{
				cols: []string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author", "message", "created_at", "changed_paths"},
				rows: [][]driver.Value{{"sha256:head", []byte(`["sha256:stop"]`), "sha256:stop", "sha256:t2", "alice", "head", now, []byte(`["/acme/a.txt"]`)}},
			}, true
		}
		if strings.Contains(query, "from commits") && len(args) > 0 && args[0] == "sha256:stop" {
			return &cannedSQLRows{
				cols: []string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author", "message", "created_at", "changed_paths"},
				rows: [][]driver.Value{{"sha256:stop", []byte(`[]`), "", "sha256:t1", "alice", "stop", now, []byte(`[]`)}},
			}, true
		}
		return nil, false
	}, func() {
		chain, err := db.Repository().ListCommitChain(ctx, DefaultTargetRef, "sha256:stop", []string{"/acme"})
		if err != nil || !chain.FoundStop || chain.HeadCommitID != "sha256:head" || len(chain.Commits) != 1 {
			t.Fatalf("ListCommitChain hit = (%+v, %v)", chain, err)
		}
	})

	assertReplicaHitNoPrimary(t, "Repository.CommitAncestry hit", func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
		if dsn != "replica" {
			return nil, false
		}
		return &cannedSQLRows{
			cols: []string{"first_parent_id", "parent_ids"},
			rows: [][]driver.Value{{"", []byte(`[]`)}},
		}, true
	}, func() {
		anc, err := db.Repository().CommitAncestry(ctx, "sha256:c1", 10)
		if err != nil || !reflect.DeepEqual(anc, []string{"sha256:c1"}) {
			t.Fatalf("CommitAncestry hit = (%v, %v)", anc, err)
		}
	})

	// (b) Append-only/monotonic queries on replica MISS fall back to primary.
	t.Run("replica miss falls back to primary", func(t *testing.T) {
		// PackedObjectStore.Lookup: miss on replica, hit on primary.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			if dsn == "primary" {
				return &cannedSQLRows{
					cols: []string{"pack_key", "byte_offset", "byte_length", "codec", "raw_length"},
					rows: [][]driver.Value{{"packs/fresh", int64(0), int64(42), "zstd", int64(100)}},
				}, true
			}
			return &emptyRecordingRows{}, true
		})
		loc, found, err := db.PackedObjects().Lookup(ctx, "blobs/fresh")
		if err != nil || !found || loc.PackKey != "packs/fresh" {
			t.Fatalf("PackedObjects.Lookup fallback = (%+v, %v, %v)", loc, found, err)
		}
		if got := testRecordingDriver.snapshot(); len(got) != 2 || got[0].dsn != "replica" || got[1].dsn != "primary" {
			t.Fatalf("PackedObjects.Lookup fallback ops = %+v, want [replica, primary]", got)
		}

		// PackedObjectStore.LookupBatch: full hit on replica avoids primary entirely.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			if dsn == "replica" {
				return &cannedSQLRows{
					cols: []string{"object_key", "pack_key", "byte_offset", "byte_length", "codec", "raw_length"},
					rows: [][]driver.Value{
						{"blobs/k1", "packs/p1", int64(0), int64(10), "raw", int64(10)},
						{"blobs/k2", "packs/p1", int64(10), int64(20), "zstd", int64(80)},
					},
				}, true
			}
			return &emptyRecordingRows{}, true
		})
		batchHit, err := db.PackedObjects().LookupBatch(ctx, []string{"blobs/k1", "blobs/k2", "blobs/k1"})
		if err != nil || len(batchHit) != 2 || batchHit["blobs/k1"].PackKey != "packs/p1" || batchHit["blobs/k2"].RawLength != 80 {
			t.Fatalf("PackedObjects.LookupBatch replica hit = (%+v, %v)", batchHit, err)
		}
		if got := testRecordingDriver.snapshot(); len(got) != 1 || got[0].dsn != "replica" {
			t.Fatalf("PackedObjects.LookupBatch full hit ops = %+v, want [replica]", got)
		}

		// PackedObjectStore.LookupBatch: partial hit on replica fetches ONLY missing key from primary.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			if dsn == "replica" {
				return &cannedSQLRows{
					cols: []string{"object_key", "pack_key", "byte_offset", "byte_length", "codec", "raw_length"},
					rows: [][]driver.Value{
						{"blobs/k1", "packs/p1", int64(0), int64(10), "raw", int64(10)},
					},
				}, true
			}
			return &cannedSQLRows{
				cols: []string{"object_key", "pack_key", "byte_offset", "byte_length", "codec", "raw_length"},
				rows: [][]driver.Value{
					{"blobs/k2", "packs/p2", int64(4), int64(16), "zstd", int64(64)},
				},
			}, true
		})
		batchPartial, err := db.PackedObjects().LookupBatch(ctx, []string{"blobs/k1", "blobs/k2"})
		if err != nil || len(batchPartial) != 2 || batchPartial["blobs/k1"].PackKey != "packs/p1" || batchPartial["blobs/k2"].PackKey != "packs/p2" {
			t.Fatalf("PackedObjects.LookupBatch partial fallback = (%+v, %v)", batchPartial, err)
		}
		batchOps := testRecordingDriver.snapshot()
		if len(batchOps) != 2 || batchOps[0].dsn != "replica" || batchOps[1].dsn != "primary" {
			t.Fatalf("PackedObjects.LookupBatch fallback ops = %+v, want [replica, primary]", batchOps)
		}
		if !reflect.DeepEqual(batchOps[1].args, []driver.Value{"blobs/k2"}) {
			t.Fatalf("PackedObjects.LookupBatch primary fallback args = %+v, want only missing [blobs/k2]", batchOps[1].args)
		}

		// RepositoryStore.GetCommit: miss on replica, hit on primary.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			if dsn == "primary" {
				return &cannedSQLRows{
					cols: []string{"id", "parent_ids", "root_tree_id", "author", "message", "created_at", "changed_paths"},
					rows: [][]driver.Value{{"sha256:fresh", []byte(`[]`), "sha256:tfresh", "alice", "fresh", now, []byte(`[]`)}},
				}, true
			}
			return &emptyRecordingRows{}, true
		})
		commit, err := db.Repository().GetCommit(ctx, "sha256:fresh")
		if err != nil || commit.Id != "sha256:fresh" {
			t.Fatalf("GetCommit fallback = (%+v, %v)", commit, err)
		}
		if got := testRecordingDriver.snapshot(); len(got) != 2 || got[0].dsn != "replica" || got[1].dsn != "primary" {
			t.Fatalf("GetCommit fallback ops = %+v, want [replica, primary]", got)
		}

		// RepositoryStore.GetCommits: partial hit on replica, fetches ONLY missing ID from primary.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			if dsn == "replica" {
				return &cannedSQLRows{
					cols: []string{"id", "parent_ids", "root_tree_id", "author", "message", "created_at", "changed_paths"},
					rows: [][]driver.Value{{"sha256:c1", []byte(`[]`), "sha256:t1", "alice", "m1", now, []byte(`[]`)}},
				}, true
			}
			return &cannedSQLRows{
				cols: []string{"id", "parent_ids", "root_tree_id", "author", "message", "created_at", "changed_paths"},
				rows: [][]driver.Value{{"sha256:c2", []byte(`[]`), "sha256:t2", "alice", "m2", now, []byte(`[]`)}},
			}, true
		})
		commits, err := db.Repository().GetCommits(ctx, []string{"sha256:c1", "sha256:c2"})
		if err != nil || len(commits) != 2 || commits["sha256:c1"] == nil || commits["sha256:c2"] == nil {
			t.Fatalf("GetCommits fallback = (%+v, %v)", commits, err)
		}
		gotOps := testRecordingDriver.snapshot()
		if len(gotOps) != 2 || gotOps[0].dsn != "replica" || gotOps[1].dsn != "primary" {
			t.Fatalf("GetCommits fallback ops = %+v, want [replica, primary]", gotOps)
		}
		if !reflect.DeepEqual(gotOps[1].args, []driver.Value{"sha256:c2"}) {
			t.Fatalf("GetCommits primary fallback args = %+v, want only missing [sha256:c2]", gotOps[1].args)
		}

		// RepositoryStore.RootTreeForCommit: miss on replica, hit on primary.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			if dsn == "primary" {
				return &cannedSQLRows{
					cols: []string{"root_tree_id"},
					rows: [][]driver.Value{{"sha256:tfresh"}},
				}, true
			}
			return &emptyRecordingRows{}, true
		})
		treeID, err := db.Repository().RootTreeForCommit(ctx, "sha256:fresh")
		if err != nil || treeID != "sha256:tfresh" {
			t.Fatalf("RootTreeForCommit fallback = (%q, %v)", treeID, err)
		}
		if got := testRecordingDriver.snapshot(); len(got) != 2 || got[0].dsn != "replica" || got[1].dsn != "primary" {
			t.Fatalf("RootTreeForCommit fallback ops = %+v, want [replica, primary]", got)
		}

		// RepositoryStore.HasCommitWithRootTree: false on replica, true on primary.
		testRecordingDriver.setHandler(func(dsn, _ string, _ []driver.Value) (driver.Rows, bool) {
			return &cannedSQLRows{
				cols: []string{"exists"},
				rows: [][]driver.Value{{dsn == "primary"}},
			}, true
		})
		exists, err := db.Repository().HasCommitWithRootTree(ctx, "sha256:tfresh")
		if err != nil || !exists {
			t.Fatalf("HasCommitWithRootTree fallback = (%v, %v)", exists, err)
		}
		if got := testRecordingDriver.snapshot(); len(got) != 2 || got[0].dsn != "replica" || got[1].dsn != "primary" {
			t.Fatalf("HasCommitWithRootTree fallback ops = %+v, want [replica, primary]", got)
		}

		// RepositoryStore.ListCommitChain: lagging replica lacks stopCommitID (FoundStop=false),
		// so it retries against primary and finds stopCommitID cleanly.
		testRecordingDriver.setHandler(func(dsn, query string, args []driver.Value) (driver.Rows, bool) {
			if dsn == "replica" {
				if strings.Contains(query, "from refs") {
					return &cannedSQLRows{cols: []string{"commit_id"}, rows: [][]driver.Value{{"sha256:old"}}}, true
				}
				if strings.Contains(query, "from commits") && len(args) > 0 && args[0] == "sha256:old" {
					return &cannedSQLRows{
						cols: []string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author", "message", "created_at", "changed_paths"},
						rows: [][]driver.Value{{"sha256:old", []byte(`[]`), "", "sha256:t0", "alice", "old", now, []byte(`[]`)}},
					}, true
				}
				return &emptyRecordingRows{}, true
			}
			// primary has head -> stop -> old
			if strings.Contains(query, "from refs") {
				return &cannedSQLRows{cols: []string{"commit_id"}, rows: [][]driver.Value{{"sha256:head"}}}, true
			}
			if strings.Contains(query, "from commits") && len(args) > 0 && args[0] == "sha256:head" {
				return &cannedSQLRows{
					cols: []string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author", "message", "created_at", "changed_paths"},
					rows: [][]driver.Value{{"sha256:head", []byte(`["sha256:stop"]`), "sha256:stop", "sha256:t2", "alice", "head", now, []byte(`["/acme/a.txt"]`)}},
				}, true
			}
			if strings.Contains(query, "from commits") && len(args) > 0 && args[0] == "sha256:stop" {
				return &cannedSQLRows{
					cols: []string{"id", "parent_ids", "first_parent_id", "root_tree_id", "author", "message", "created_at", "changed_paths"},
					rows: [][]driver.Value{{"sha256:stop", []byte(`["sha256:old"]`), "sha256:old", "sha256:t1", "alice", "stop", now, []byte(`[]`)}},
				}, true
			}
			return &emptyRecordingRows{}, true
		})
		chain, err := db.Repository().ListCommitChain(ctx, DefaultTargetRef, "sha256:stop", []string{"/acme"})
		if err != nil || !chain.FoundStop || chain.HeadCommitID != "sha256:head" {
			t.Fatalf("ListCommitChain fallback = (%+v, %v)", chain, err)
		}
		sawReplica, sawPrimary := false, false
		for _, op := range testRecordingDriver.snapshot() {
			if op.dsn == "replica" {
				sawReplica = true
			}
			if op.dsn == "primary" {
				sawPrimary = true
			}
		}
		if !sawReplica || !sawPrimary {
			t.Fatalf("ListCommitChain fallback expected both replica and primary ops, saw replica=%v primary=%v", sawReplica, sawPrimary)
		}
	})

	// (c) Direct lag-tolerant readDB queries stay 100% on replica.
	assertAllOpsOnDSN(t, "Repository.ListCommitPage", "replica", func() {
		_, _ = db.Repository().ListCommitPage(ctx, DefaultTargetRef, 10, "")
	})
	assertAllOpsOnDSN(t, "Repository.ListCommitPageByPathPrefixes", "replica", func() {
		_, _ = db.Repository().ListCommitPageByPathPrefixes(ctx, DefaultTargetRef, []string{"/acme"}, 10, "")
	})
	assertAllOpsOnDSN(t, "Repository.ListCommitPageByEntityRefs", "replica", func() {
		_, _ = db.Repository().ListCommitPageByEntityRefs(ctx, DefaultTargetRef, []HistoryEntityRef{{AccountID: "a", EntityID: "e"}}, 10, "")
	})
	assertAllOpsOnDSN(t, "Repository.ListCommitPageByEntityRefsOrPathPrefixes", "replica", func() {
		_, _ = db.Repository().ListCommitPageByEntityRefsOrPathPrefixes(ctx, DefaultTargetRef, []HistoryEntityRef{{AccountID: "a", EntityID: "e"}}, []string{"/acme"}, 10, "")
	})
	assertAllOpsOnDSN(t, "Repository.ResolveCommitCandidates", "replica", func() {
		_, _ = db.Repository().ResolveCommitCandidates(ctx, storage.CommitResolveFilter{RefName: DefaultTargetRef, IDPrefix: "sha256:ab", Limit: 2})
	})
	assertAllOpsOnDSN(t, "Repository.FileChanges", "replica", func() {
		_, _ = db.Repository().FileChanges(ctx, DefaultTargetRef, []string{"sha256:c1"})
	})
	assertAllOpsOnDSN(t, "Repository.CurrentPathEntitiesByPrefixes", "replica", func() {
		_, _ = db.Repository().CurrentPathEntitiesByPrefixes(ctx, DefaultTargetRef, []string{"/acme"})
	})
	assertAllOpsOnDSN(t, "Repository.CurrentPathEntitiesByPrefixesLimited", "replica", func() {
		_, _ = db.Repository().CurrentPathEntitiesByPrefixesLimited(ctx, DefaultTargetRef, []string{"/acme"}, 257)
	})
	assertAllOpsOnDSN(t, "Repository.CurrentPathEntitiesByPaths", "replica", func() {
		_, _ = db.Repository().CurrentPathEntitiesByPaths(ctx, DefaultTargetRef, []string{"/acme/a.txt"})
	})
	assertAllOpsOnDSN(t, "Repository.ExpandEntityLineage", "replica", func() {
		_, _ = db.Repository().ExpandEntityLineage(ctx, []HistoryEntityRef{{AccountID: "a", EntityID: "e"}}, 4)
	})
	assertAllOpsOnDSN(t, "Repository.GitImportsForCommits", "replica", func() {
		_, _ = db.Repository().GitImportsForCommits(ctx, []string{"sha256:c1"})
	})
	assertAllOpsOnDSN(t, "Blames.BlameSnapshots", "replica", func() {
		_, _ = db.Blames().BlameSnapshots(ctx, []string{"sha256:c1"})
	})
	assertAllOpsOnDSN(t, "Blobs.ListMissingGitBlobIDs", "replica", func() {
		_, _ = db.Blobs().ListMissingGitBlobIDs(ctx, 10)
	})
	assertAllOpsOnDSN(t, "Slices.ListSorted(name)", "replica", func() {
		_, _, _ = db.Slices().ListSorted(ctx, "acme", "public", "", "", 10, false, storage.SliceSortName)
	})
	assertAllOpsOnDSN(t, "Slices.ListSorted(active)", "replica", func() {
		_, _, _ = db.Slices().ListSorted(ctx, "acme", "public", "", "", 10, false, storage.SliceSortActive)
	})
	assertAllOpsOnDSN(t, "Slices.ListDefinitionVersions", "replica", func() {
		_, _ = db.Slices().ListDefinitionVersions(ctx, "slice_1", 10)
	})
	assertAllOpsOnDSN(t, "Auth.GetAccountProfile", "replica", func() {
		_, _ = db.Auth().GetAccountProfile(ctx, "acme")
	})

	// (d) Queries that MUST stay on primary even when ReadDatabaseURL is configured.
	assertAllOpsOnDSN(t, "Repository.GetRef", "primary", func() {
		_, _ = db.Repository().GetRef(ctx, DefaultTargetRef)
	})
	assertAllOpsOnDSN(t, "Repository.ChangesetsForCommits", "primary", func() {
		_, _ = db.Repository().ChangesetsForCommits(ctx, []string{"sha256:c1"})
	})
	assertAllOpsOnDSN(t, "Slices.Resolve", "primary", func() {
		_, _ = db.Slices().Resolve(ctx, &corev1.SliceRef{Account: "acme", Slice: "payment"})
	})
	assertAllOpsOnDSN(t, "Slices.Get", "primary", func() {
		_, _ = db.Slices().Get(ctx, "slice_1")
	})
	assertAllOpsOnDSN(t, "Blobs.GetByID", "primary", func() {
		_, _ = db.Blobs().GetByID(ctx, "blob_1")
	})
	assertAllOpsOnDSN(t, "Changesets.Get", "primary", func() {
		_, _ = db.Changesets().Get(ctx, "cs_1")
	})
	assertAllOpsOnDSN(t, "Auth.UsernameAvailable", "primary", func() {
		_, _, _, _ = db.Auth().UsernameAvailable(ctx, "acme")
	})
	assertAllOpsOnDSN(t, "Auth.UpdateAccountProfile (write + read-back)", "primary", func() {
		_, _ = db.Auth().UpdateAccountProfile(ctx, "acme", storage.AccountProfile{DisplayName: "Acme"})
	})
}

func TestOpenWithReadDatabaseURL(t *testing.T) {
	databaseURL := os.Getenv("GITSLICE_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("set GITSLICE_TEST_DATABASE_URL to run Postgres storage tests")
	}
	ctx := context.Background()
	schema := "gitslice_readdb_" + sanitizeSchemaName(t.Name()) + "_" + time.Now().Format("150405000000")
	createTestSchema(t, databaseURL, schema)
	t.Cleanup(func() {
		dropTestSchema(t, databaseURL, schema)
	})

	scopedURL := databaseURLWithSearchPath(t, databaseURL, schema)
	store, err := OpenWithOptions(ctx, scopedURL, DBOptions{
		ReadDatabaseURL:  scopedURL,
		ReadMaxOpenConns: 4,
	})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}()
	if store.ReadSQLDB() == store.SQLDB() {
		t.Fatal("expected distinct read pool when ReadDatabaseURL is set")
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	ref, err := store.Repository().GetRef(ctx, DefaultTargetRef)
	if err != nil {
		t.Fatalf("GetRef: %v", err)
	}
	commit, err := store.Repository().GetCommit(ctx, ref.CommitId)
	if err != nil {
		t.Fatalf("GetCommit via readDB: %v", err)
	}
	if commit.Id != ref.CommitId {
		t.Fatalf("GetCommit id = %q, want %q", commit.Id, ref.CommitId)
	}
}
