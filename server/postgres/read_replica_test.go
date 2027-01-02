package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

// replicaFakePool is a lightweight sql.OpenDB driver.Connector that counts
// queries/execs independently per pool (primary vs read replica) and supports
// optional canned row responses for verifying multi-step read hydration.
type replicaFakePool struct {
	name    string
	queries atomic.Int64
	execs   atomic.Int64

	mu      sync.Mutex
	handler func(query string, args []driver.Value) (driver.Rows, bool)
}

func (p *replicaFakePool) reset() {
	p.queries.Store(0)
	p.execs.Store(0)
	p.mu.Lock()
	p.handler = nil
	p.mu.Unlock()
}

func (p *replicaFakePool) setHandler(fn func(query string, args []driver.Value) (driver.Rows, bool)) {
	p.queries.Store(0)
	p.execs.Store(0)
	p.mu.Lock()
	p.handler = fn
	p.mu.Unlock()
}

func (p *replicaFakePool) Connect(_ context.Context) (driver.Conn, error) {
	return &replicaFakeConn{pool: p}, nil
}

func (p *replicaFakePool) Driver() driver.Driver { return replicaFakeDriver{} }

type replicaFakeDriver struct{}

func (replicaFakeDriver) Open(string) (driver.Conn, error) {
	return &replicaFakeConn{pool: &replicaFakePool{}}, nil
}

type replicaFakeConn struct {
	pool *replicaFakePool
}

func (c *replicaFakeConn) Prepare(query string) (driver.Stmt, error) {
	return &replicaFakeStmt{conn: c, query: query}, nil
}
func (c *replicaFakeConn) Close() error              { return nil }
func (c *replicaFakeConn) Begin() (driver.Tx, error) { return &replicaFakeTx{}, nil }
func (c *replicaFakeConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return &replicaFakeTx{}, nil
}
func (c *replicaFakeConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (c *replicaFakeConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.pool.queries.Add(1)
	vals := make([]driver.Value, len(args))
	for i, nv := range args {
		vals[i] = nv.Value
	}
	c.pool.mu.Lock()
	h := c.pool.handler
	c.pool.mu.Unlock()
	if h != nil {
		if rows, ok := h(query, vals); ok {
			return rows, nil
		}
	}
	return &replicaFakeRows{}, nil
}

func (c *replicaFakeConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	c.pool.execs.Add(1)
	return driver.RowsAffected(1), nil
}

type replicaFakeStmt struct {
	conn  *replicaFakeConn
	query string
}

func (s *replicaFakeStmt) Close() error  { return nil }
func (s *replicaFakeStmt) NumInput() int { return -1 }
func (s *replicaFakeStmt) Exec(_ []driver.Value) (driver.Result, error) {
	s.conn.pool.execs.Add(1)
	return driver.RowsAffected(1), nil
}
func (s *replicaFakeStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.conn.pool.queries.Add(1)
	s.conn.pool.mu.Lock()
	h := s.conn.pool.handler
	s.conn.pool.mu.Unlock()
	if h != nil {
		if rows, ok := h(s.query, args); ok {
			return rows, nil
		}
	}
	return &replicaFakeRows{}, nil
}

type replicaFakeTx struct{}

func (t *replicaFakeTx) Commit() error   { return nil }
func (t *replicaFakeTx) Rollback() error { return nil }

type replicaFakeRows struct {
	cols []string
	rows [][]driver.Value
	idx  int
}

func (r *replicaFakeRows) Columns() []string {
	if len(r.cols) == 0 {
		return []string{"c"}
	}
	return r.cols
}
func (r *replicaFakeRows) Close() error { return nil }
func (r *replicaFakeRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.rows) {
		return io.EOF
	}
	copy(dest, r.rows[r.idx])
	r.idx++
	return nil
}

func openDualFakePools(t *testing.T) (primaryDB, readDB *sql.DB, primary, replica *replicaFakePool) {
	t.Helper()
	primary = &replicaFakePool{name: "primary"}
	replica = &replicaFakePool{name: "replica"}
	primaryDB = sql.OpenDB(primary)
	readDB = sql.OpenDB(replica)
	t.Cleanup(func() {
		_ = readDB.Close()
		_ = primaryDB.Close()
	})
	return primaryDB, readDB, primary, replica
}

func TestReadReplicaOffloading(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 16, 2, 0, 0, 0, time.UTC)
	primaryDB, readDB, primary, replica := openDualFakePools(t)

	assertReadOnly := func(t *testing.T, name string, minReadQueries int64, fn func()) {
		t.Helper()
		primary.reset()
		replica.reset()
		fn()
		if got := primary.queries.Load(); got != 0 {
			t.Fatalf("%s: primaryQueries = %d, want 0 (readQueries=%d)", name, got, replica.queries.Load())
		}
		if got := primary.execs.Load(); got != 0 {
			t.Fatalf("%s: primaryExecs = %d, want 0", name, got)
		}
		if got := replica.execs.Load(); got != 0 {
			t.Fatalf("%s: readExecs = %d, want 0", name, got)
		}
		if got := replica.queries.Load(); got < minReadQueries {
			t.Fatalf("%s: readQueries = %d, want >= %d", name, got, minReadQueries)
		}
	}

	t.Run("BlobStore", func(t *testing.T) {
		store := &BlobStore{db: primaryDB, readPool: readDB}

		// GetByIDs: full replica hit incurs 0 primary queries.
		primary.reset()
		replica.setHandler(func(_ string, _ []driver.Value) (driver.Rows, bool) {
			return &replicaFakeRows{
				cols: []string{"id", "content_hash", "size", "storage_location", "state"},
				rows: [][]driver.Value{
					{"blob_1", "sha256:h1", int64(12), "blobs/h1", "available"},
					{"blob_2", "sha256:h2", int64(34), "blobs/h2", "available"},
				},
			}, true
		})
		got, err := store.GetByIDs(ctx, []string{"blob_1", "blob_2", "blob_1"})
		if err != nil || len(got) != 2 {
			t.Fatalf("GetByIDs replica hit = (%+v, %v)", got, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 1 {
			t.Fatalf("GetByIDs hit counts: primary=%d replica=%d, want 0/1", primary.queries.Load(), replica.queries.Load())
		}

		// GetByIDs: partial replica miss fetches only missing IDs from primary.
		primary.setHandler(func(_ string, _ []driver.Value) (driver.Rows, bool) {
			return &replicaFakeRows{
				cols: []string{"id", "content_hash", "size", "storage_location", "state"},
				rows: [][]driver.Value{{"blob_2", "sha256:h2", int64(34), "blobs/h2", "available"}},
			}, true
		})
		replica.setHandler(func(_ string, _ []driver.Value) (driver.Rows, bool) {
			return &replicaFakeRows{
				cols: []string{"id", "content_hash", "size", "storage_location", "state"},
				rows: [][]driver.Value{{"blob_1", "sha256:h1", int64(12), "blobs/h1", "available"}},
			}, true
		})
		got, err = store.GetByIDs(ctx, []string{"blob_1", "blob_2"})
		if err != nil || len(got) != 2 {
			t.Fatalf("GetByIDs partial fallback = (%+v, %v)", got, err)
		}
		if primary.queries.Load() != 1 || replica.queries.Load() != 1 {
			t.Fatalf("GetByIDs fallback counts: primary=%d replica=%d, want 1/1", primary.queries.Load(), replica.queries.Load())
		}

		assertReadOnly(t, "BlobStore.GetByContentHash", 1, func() {
			if _, err := store.GetByContentHash(ctx, []string{"sha256:h1"}); err != nil {
				t.Fatalf("GetByContentHash: %v", err)
			}
		})
		assertReadOnly(t, "BlobStore.SliceAssociations", 1, func() {
			if _, err := store.SliceAssociations(ctx, "slice_1", []string{"sha256:h1"}); err != nil {
				t.Fatalf("SliceAssociations: %v", err)
			}
		})
		assertReadOnly(t, "BlobStore.PathsByContentHash", 1, func() {
			if _, err := store.PathsByContentHash(ctx, []string{"sha256:h1"}); err != nil {
				t.Fatalf("PathsByContentHash: %v", err)
			}
		})
		assertReadOnly(t, "BlobStore.GitBlobIDs", 1, func() {
			if _, err := store.GitBlobIDs(ctx, []string{"sha256:h1"}); err != nil {
				t.Fatalf("GitBlobIDs: %v", err)
			}
		})
		assertReadOnly(t, "BlobStore.BlobsByGitIDs", 1, func() {
			if _, err := store.BlobsByGitIDs(ctx, []string{"git_1"}); err != nil {
				t.Fatalf("BlobsByGitIDs: %v", err)
			}
		})
		assertReadOnly(t, "BlobStore.ListMissingGitBlobIDs", 1, func() {
			if _, err := store.ListMissingGitBlobIDs(ctx, 10); err != nil {
				t.Fatalf("ListMissingGitBlobIDs: %v", err)
			}
		})

		// Primary-pinned read and writes must not touch read replica.
		primary.reset()
		replica.reset()
		_, _ = store.GetByID(ctx, "blob_1")
		if err := store.Upsert(ctx, "blob_1", "sha256:h1", 10, "blobs/h1"); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		if err := store.AssociateSlices(ctx, "slice_1", []string{"sha256:h1"}); err != nil {
			t.Fatalf("AssociateSlices: %v", err)
		}
		if replica.queries.Load() != 0 || replica.execs.Load() != 0 {
			t.Fatalf("BlobStore primary ops touched replica: queries=%d execs=%d", replica.queries.Load(), replica.execs.Load())
		}
		if primary.queries.Load() != 1 || primary.execs.Load() != 2 {
			t.Fatalf("BlobStore primary ops counts: queries=%d execs=%d, want 1/2", primary.queries.Load(), primary.execs.Load())
		}
	})

	t.Run("SliceStore", func(t *testing.T) {
		store := &SliceStore{db: primaryDB, readPool: readDB}

		assertReadOnly(t, "SliceStore.CoveringIDsByPath", 1, func() {
			if _, err := store.CoveringIDsByPath(ctx, []string{"/acme/payment/a.go"}); err != nil {
				t.Fatalf("CoveringIDsByPath: %v", err)
			}
		})
		assertReadOnly(t, "SliceStore.ListAllSlices", 1, func() {
			if _, err := store.ListAllSlices(ctx, false); err != nil {
				t.Fatalf("ListAllSlices: %v", err)
			}
		})
		assertReadOnly(t, "SliceStore.ListSorted", 1, func() {
			if _, _, err := store.ListSorted(ctx, "acme", "public", "", "", 10, false, storage.SliceSortName); err != nil {
				t.Fatalf("ListSorted: %v", err)
			}
		})
		assertReadOnly(t, "SliceStore.ListDefinitionVersions", 1, func() {
			if _, err := store.ListDefinitionVersions(ctx, "slice_1", 10); err != nil {
				t.Fatalf("ListDefinitionVersions: %v", err)
			}
		})

		// Resolve and Get stay on primary for strict read-after-write consistency.
		primary.reset()
		replica.reset()
		_, _ = store.Get(ctx, "slice_1")
		_, _ = store.Resolve(ctx, &corev1.SliceRef{Account: "acme", Slice: "payment"})
		if replica.queries.Load() != 0 || primary.queries.Load() < 2 {
			t.Fatalf("SliceStore Get/Resolve counts: primary=%d replica=%d, want >=2/0", primary.queries.Load(), replica.queries.Load())
		}
	})

	t.Run("ChangesetStore", func(t *testing.T) {
		// Verify both explicit readPool and inherited readPool via SliceStore.
		slices := &SliceStore{db: primaryDB, readPool: readDB}
		store := &ChangesetStore{db: primaryDB, slices: slices}

		changesetRow := func(csID string) []driver.Value {
			return []driver.Value{
				csID, "acme", "payment", "alice", "", DefaultTargetRef,
				"sha256:base", "title", "desc", "draft", []byte(`[]`),
				int64(1), "ps_1", nil, nil, int64(1), "",
				nil, nil, nil, nil, "commit", nil, nil,
				"alice", "", "", "", "",
				"", "", "", "", "",
				now, now,
				[]byte(`[]`), false,
				"", []byte(`[]`),
				nil,
			}
		}

		// List(Summary=false): id list + changeset rows + patchsets + conversation summaries all on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			switch {
			case strings.Contains(query, "select id, updated_at from changesets"):
				return &replicaFakeRows{
					cols: []string{"id", "updated_at"},
					rows: [][]driver.Value{{"cs_1", now}},
				}, true
			case strings.Contains(query, "from changesets c"):
				return &replicaFakeRows{
					cols: make([]string, 41),
					rows: [][]driver.Value{changesetRow("cs_1")},
				}, true
			default:
				return &replicaFakeRows{}, true
			}
		})
		listed, _, err := store.List(ctx, storage.ChangesetListFilter{Limit: 10})
		if err != nil || len(listed) != 1 {
			t.Fatalf("ChangesetStore.List(full) = (%d, %v)", len(listed), err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 4 {
			t.Fatalf("ChangesetStore.List(full) counts: primary=%d replica=%d, want 0/4", primary.queries.Load(), replica.queries.Load())
		}

		// List(Summary=true): id list + summary rows all on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "select id, updated_at from changesets") {
				return &replicaFakeRows{
					cols: []string{"id", "updated_at"},
					rows: [][]driver.Value{{"cs_1", now}},
				}, true
			}
			if strings.Contains(query, "from changesets c") {
				return &replicaFakeRows{
					cols: make([]string, 41),
					rows: [][]driver.Value{changesetRow("cs_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		summaries, _, err := store.List(ctx, storage.ChangesetListFilter{Limit: 10, Summary: true})
		if err != nil || len(summaries) != 1 {
			t.Fatalf("ChangesetStore.List(summary) = (%d, %v)", len(summaries), err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("ChangesetStore.List(summary) counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		// GetForDiff: selector + changeset row + patchset scan all on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from changesets c") {
				return &replicaFakeRows{
					cols: make([]string, 41),
					rows: [][]driver.Value{changesetRow("cs_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		csDiff, err := store.GetForDiff(ctx, "cs_1", "", "")
		if err != nil || csDiff.GetId() != "cs_1" {
			t.Fatalf("ChangesetStore.GetForDiff = (%+v, %v)", csDiff, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("ChangesetStore.GetForDiff counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		assertReadOnly(t, "ChangesetStore.AuthoringSlicesForTree", 1, func() {
			if _, err := store.AuthoringSlicesForTree(ctx, "sha256:tree1"); err != nil {
				t.Fatalf("AuthoringSlicesForTree: %v", err)
			}
		})

		// ListReviewThreads: threads + comments hydration both on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from changeset_review_threads") {
				return &replicaFakeRows{
					cols: []string{"id", "changeset_id", "patchset_id", "path", "side", "start_line", "end_line", "status", "resolved_by", "resolved_at", "created_by", "created_at", "updated_at", "severity", "addressed_in_patchset_id", "reopen_count", "repro_patch"},
					rows: [][]driver.Value{{"thr_1", "cs_1", "ps_1", "/a.go", "new", int32(1), int32(1), "open", "", nil, "alice", now, now, "p1", "", int32(0), ""}},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		threads, err := store.ListReviewThreads(ctx, "cs_1", "open")
		if err != nil || len(threads) != 1 {
			t.Fatalf("ListReviewThreads = (%d, %v)", len(threads), err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("ListReviewThreads counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		assertReadOnly(t, "ChangesetStore.ListChangesetReviews", 1, func() {
			if _, err := store.ListChangesetReviews(ctx, "cs_1"); err != nil {
				t.Fatalf("ListChangesetReviews: %v", err)
			}
		})
		assertReadOnly(t, "ChangesetStore.ReviewSummaryCountsByChangesets", 2, func() {
			if _, err := store.ReviewSummaryCountsByChangesets(ctx, []storage.ChangesetPatchsetRef{{ChangesetID: "cs_1", PatchsetID: "ps_1"}}); err != nil {
				t.Fatalf("ReviewSummaryCountsByChangesets: %v", err)
			}
		})
		assertReadOnly(t, "ChangesetStore.GetPatchsetConversationRecord", 1, func() {
			_, _ = store.GetPatchsetConversationRecord(ctx, "cs_1", "ps_1")
		})
		assertReadOnly(t, "ChangesetStore.listCollaboratorsForChangesetsWith", 1, func() {
			if _, err := store.listCollaboratorsForChangesetsWith(ctx, store.readDB(), []string{"cs_1"}); err != nil {
				t.Fatalf("listCollaboratorsForChangesetsWith: %v", err)
			}
		})

		// Primary-pinned AuthoringSlicesByIDs executes one lightweight query on primary.
		primary.reset()
		replica.reset()
		primary.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "select id, authoring_account, authoring_slice") {
				return &replicaFakeRows{
					cols: []string{"id", "authoring_account", "authoring_slice"},
					rows: [][]driver.Value{{"cs_1", "acme", "payment"}},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		slicesByID, err := store.AuthoringSlicesByIDs(ctx, []string{"cs_1", "cs_1", "cs_missing"})
		if err != nil || len(slicesByID) != 1 || slicesByID["cs_1"].GetAccount() != "acme" || slicesByID["cs_1"].GetSlice() != "payment" {
			t.Fatalf("ChangesetStore.AuthoringSlicesByIDs = (%+v, %v)", slicesByID, err)
		}
		if primary.queries.Load() != 1 || replica.queries.Load() != 0 {
			t.Fatalf("ChangesetStore.AuthoringSlicesByIDs counts: primary=%d replica=%d, want 1/0", primary.queries.Load(), replica.queries.Load())
		}

		// Primary-pinned Get and write pre-check in AddPatchset stay on primary.
		primary.reset()
		replica.reset()
		_, _ = store.Get(ctx, "cs_1")
		_, _ = store.AddPatchset(ctx, "cs_1", "", &corev1.Patchset{})
		if replica.queries.Load() != 0 || replica.execs.Load() != 0 {
			t.Fatalf("ChangesetStore Get/AddPatchset touched replica: queries=%d execs=%d", replica.queries.Load(), replica.execs.Load())
		}
		if primary.queries.Load() < 2 {
			t.Fatalf("ChangesetStore Get/AddPatchset primaryQueries = %d, want >= 2", primary.queries.Load())
		}
	})

	t.Run("IssueStore", func(t *testing.T) {
		store := &IssueStore{db: primaryDB, readPool: readDB}

		issueRow := func(id string) []driver.Value {
			return []driver.Value{
				id, "acme", "payment", int64(1), "bug", "details", "open",
				"alice", []byte(`[]`), []byte(`[]`),
				"", "", nil,
				"", "", nil,
				"alice", "", "", "", "",
				now, now, int32(0),
			}
		}

		// GetIssue: issue row + linked changesets both on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from issues i") {
				return &replicaFakeRows{
					cols: make([]string, 24),
					rows: [][]driver.Value{issueRow("iss_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		iss, err := store.GetIssue(ctx, "iss_1")
		if err != nil || iss.GetId() != "iss_1" {
			t.Fatalf("GetIssue = (%+v, %v)", iss, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("GetIssue counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		// GetIssueByNumber: issue row + linked changesets both on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from issues i") {
				return &replicaFakeRows{
					cols: make([]string, 24),
					rows: [][]driver.Value{issueRow("iss_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		iss, err = store.GetIssueByNumber(ctx, "slice_1", 1)
		if err != nil || iss.GetId() != "iss_1" {
			t.Fatalf("GetIssueByNumber = (%+v, %v)", iss, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("GetIssueByNumber counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		// ListIssues: status counts + issue list + linked changesets all on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "group by status") {
				return &replicaFakeRows{
					cols: []string{"status", "count"},
					rows: [][]driver.Value{{"open", int32(1)}},
				}, true
			}
			if strings.Contains(query, "from issues i") {
				return &replicaFakeRows{
					cols: make([]string, 24),
					rows: [][]driver.Value{issueRow("iss_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		listRes, err := store.ListIssues(ctx, storage.ListIssuesFilter{SliceID: "slice_1"})
		if err != nil || len(listRes.Issues) != 1 || listRes.OpenCount != 1 {
			t.Fatalf("ListIssues = (%+v, %v)", listRes, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 3 {
			t.Fatalf("ListIssues counts: primary=%d replica=%d, want 0/3", primary.queries.Load(), replica.queries.Load())
		}

		assertReadOnly(t, "IssueStore.ListIssueComments", 1, func() {
			if _, err := store.ListIssueComments(ctx, "iss_1"); err != nil {
				t.Fatalf("ListIssueComments: %v", err)
			}
		})

		assertReadOnly(t, "IssueStore.ListLinkedIssuesForChangeset", 1, func() {
			if _, err := store.ListLinkedIssuesForChangeset(ctx, "cs_1"); err != nil {
				t.Fatalf("ListLinkedIssuesForChangeset: %v", err)
			}
		})

		// ClaimIssue write + read-back must stay strictly on primary.
		primary.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from issues i") {
				return &replicaFakeRows{
					cols: make([]string, 24),
					rows: [][]driver.Value{issueRow("iss_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		replica.reset()
		if _, err := store.ClaimIssue(ctx, storage.ClaimIssueInput{ID: "iss_1", ActorSubjectID: "alice"}); err != nil {
			t.Fatalf("ClaimIssue: %v", err)
		}
		if replica.queries.Load() != 0 || replica.execs.Load() != 0 {
			t.Fatalf("ClaimIssue touched replica: queries=%d execs=%d", replica.queries.Load(), replica.execs.Load())
		}
		if primary.execs.Load() != 1 || primary.queries.Load() != 2 {
			t.Fatalf("ClaimIssue primary counts: execs=%d queries=%d, want 1/2", primary.execs.Load(), primary.queries.Load())
		}
	})

	t.Run("ReleaseStore", func(t *testing.T) {
		store := &ReleaseStore{db: primaryDB, readPool: readDB}

		releaseRow := func(id string) []driver.Value {
			return []driver.Value{
				id, "acme", "payment", "v1.0.0", "sha256:c1", "v1.0.0", "notes",
				false, false, "alice",
				"alice", "", "", "", "",
				now, now, now,
			}
		}

		// GetRelease: release row + assets both on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from releases") {
				return &replicaFakeRows{
					cols: make([]string, 18),
					rows: [][]driver.Value{releaseRow("rel_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		rel, err := store.GetRelease(ctx, "rel_1")
		if err != nil || rel.GetId() != "rel_1" {
			t.Fatalf("GetRelease = (%+v, %v)", rel, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("GetRelease counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		// GetReleaseByTag: release row + assets both on readDB.
		primary.reset()
		replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
			if strings.Contains(query, "from releases") {
				return &replicaFakeRows{
					cols: make([]string, 18),
					rows: [][]driver.Value{releaseRow("rel_1")},
				}, true
			}
			return &replicaFakeRows{}, true
		})
		rel, err = store.GetReleaseByTag(ctx, "slice_1", "v1.0.0")
		if err != nil || rel.GetId() != "rel_1" {
			t.Fatalf("GetReleaseByTag = (%+v, %v)", rel, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
			t.Fatalf("GetReleaseByTag counts: primary=%d replica=%d, want 0/2", primary.queries.Load(), replica.queries.Load())
		}

		// ListReleases (drafts=false and drafts=true): releases + assets both on readDB.
		for _, includeDrafts := range []bool{false, true} {
			primary.reset()
			replica.setHandler(func(query string, _ []driver.Value) (driver.Rows, bool) {
				if strings.Contains(query, "from releases") {
					return &replicaFakeRows{
						cols: make([]string, 18),
						rows: [][]driver.Value{releaseRow("rel_1")},
					}, true
				}
				return &replicaFakeRows{}, true
			})
			rels, err := store.ListReleases(ctx, "slice_1", includeDrafts, 10)
			if err != nil || len(rels) != 1 {
				t.Fatalf("ListReleases(includeDrafts=%v) = (%d, %v)", includeDrafts, len(rels), err)
			}
			if primary.queries.Load() != 0 || replica.queries.Load() != 2 {
				t.Fatalf("ListReleases(includeDrafts=%v) counts: primary=%d replica=%d, want 0/2", includeDrafts, primary.queries.Load(), replica.queries.Load())
			}
		}

		assertReadOnly(t, "ReleaseStore.GetReleaseAssetByName", 1, func() {
			_, _ = store.GetReleaseAssetByName(ctx, "rel_1", "app.tar.gz")
		})

		// Writes stay strictly on primary.
		primary.reset()
		replica.reset()
		if err := store.IncrementReleaseAssetDownload(ctx, "ras_1"); err != nil {
			t.Fatalf("IncrementReleaseAssetDownload: %v", err)
		}
		if err := store.DeleteRelease(ctx, "rel_1"); err != nil {
			t.Fatalf("DeleteRelease: %v", err)
		}
		if replica.queries.Load() != 0 || replica.execs.Load() != 0 || primary.execs.Load() != 2 {
			t.Fatalf("ReleaseStore writes counts: primaryExecs=%d replicaQueries=%d replicaExecs=%d", primary.execs.Load(), replica.queries.Load(), replica.execs.Load())
		}
	})

	t.Run("CacheStore", func(t *testing.T) {
		store := &CacheStore{db: primaryDB, readPool: readDB}

		cacheRow := func() []driver.Value {
			return []driver.Value{
				"cache_1", "acme", "slice_1", "payment", "target", "k1", "main",
				"sha256:tree1", int64(1024), int64(5), int64(3600), now.Add(time.Hour),
				"", "alice", now, now,
			}
		}

		// ResolveCache miss (exact + fallback prefix): 0 primary ops, 2 replica queries.
		assertReadOnly(t, "CacheStore.ResolveCache(miss)", 2, func() {
			res, err := store.ResolveCache(ctx, storage.ResolveCacheInput{
				SliceID:      "slice_1",
				MountName:    "target",
				Key:          "k-miss",
				FallbackKeys: []string{"k-"},
				Scopes:       []string{"main"},
				Now:          now,
			})
			if err != nil || res.Hit {
				t.Fatalf("ResolveCache miss = (%+v, %v)", res, err)
			}
		})

		// ResolveCache hit: SELECT on readDB, touchLastAccessed UPDATE on primary.
		primary.reset()
		replica.setHandler(func(_ string, _ []driver.Value) (driver.Rows, bool) {
			return &replicaFakeRows{
				cols: make([]string, 16),
				rows: [][]driver.Value{cacheRow()},
			}, true
		})
		res, err := store.ResolveCache(ctx, storage.ResolveCacheInput{
			SliceID:   "slice_1",
			MountName: "target",
			Key:       "k1",
			Scopes:    []string{"main"},
			Now:       now,
		})
		if err != nil || !res.Hit || !res.ExactMatch {
			t.Fatalf("ResolveCache hit = (%+v, %v)", res, err)
		}
		if primary.queries.Load() != 0 || replica.queries.Load() != 1 || primary.execs.Load() != 1 || replica.execs.Load() != 0 {
			t.Fatalf("ResolveCache hit counts: primaryQ=%d replicaQ=%d primaryExec=%d replicaExec=%d, want 0/1/1/0",
				primary.queries.Load(), replica.queries.Load(), primary.execs.Load(), replica.execs.Load())
		}

		assertReadOnly(t, "CacheStore.GetCacheSnapshot", 1, func() {
			_, _ = store.GetCacheSnapshot(ctx, "slice_1", "cache_1")
		})
		assertReadOnly(t, "CacheStore.ListCacheSnapshots", 1, func() {
			if _, err := store.ListCacheSnapshots(ctx, storage.ListCacheSnapshotsFilter{SliceID: "slice_1", Now: now}); err != nil {
				t.Fatalf("ListCacheSnapshots: %v", err)
			}
		})
		assertReadOnly(t, "CacheStore.ListLiveCacheRootTrees", 1, func() {
			if _, err := store.ListLiveCacheRootTrees(ctx, now); err != nil {
				t.Fatalf("ListLiveCacheRootTrees: %v", err)
			}
		})

		// DeleteCacheSnapshot stays strictly on primary.
		primary.reset()
		replica.reset()
		if err := store.DeleteCacheSnapshot(ctx, "slice_1", "cache_1"); err != nil {
			t.Fatalf("DeleteCacheSnapshot: %v", err)
		}
		if replica.queries.Load() != 0 || replica.execs.Load() != 0 || primary.execs.Load() != 1 {
			t.Fatalf("DeleteCacheSnapshot counts: primaryExec=%d replicaQ=%d replicaExec=%d", primary.execs.Load(), replica.queries.Load(), replica.execs.Load())
		}
	})

	t.Run("NilReadPoolFallsBackToPrimary", func(t *testing.T) {
		primary.reset()
		replica.reset()
		blobs := &BlobStore{db: primaryDB}
		slices := &SliceStore{db: primaryDB}
		changesets := &ChangesetStore{db: primaryDB}
		issues := &IssueStore{db: primaryDB}
		releases := &ReleaseStore{db: primaryDB}
		caches := &CacheStore{db: primaryDB}

		_, _ = blobs.SliceAssociations(ctx, "slice_1", []string{"sha256:h1"})
		_, _ = slices.ListAllSlices(ctx, false)
		_, _, _ = changesets.List(ctx, storage.ChangesetListFilter{Limit: 5})
		_, _ = issues.GetIssue(ctx, "iss_1")
		_, _ = releases.GetRelease(ctx, "rel_1")
		_, _ = caches.GetCacheSnapshot(ctx, "slice_1", "cache_1")

		if replica.queries.Load() != 0 {
			t.Fatalf("nil readPool unexpectedly queried replica: %d", replica.queries.Load())
		}
		if primary.queries.Load() != 6 {
			t.Fatalf("nil readPool primaryQueries = %d, want 6", primary.queries.Load())
		}
	})
}
