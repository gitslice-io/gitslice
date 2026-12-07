package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"time"
)

var errPublishRowsInterrupted = errors.New("publish rows interrupted")

// The iteration error is intentionally separate from Close's nil result.
// A network interruption can end Next without making Close report an error.
type publishErrorConnector struct {
	columns   []string
	values    []driver.Value
	committed bool
	queries   int
}

func (c *publishErrorConnector) Connect(context.Context) (driver.Conn, error) {
	return &publishErrorConn{owner: c}, nil
}
func (c *publishErrorConnector) Driver() driver.Driver { return publishErrorDriver{} }

type publishErrorDriver struct{}

func (publishErrorDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use connector")
}

type publishErrorConn struct{ owner *publishErrorConnector }

func (c *publishErrorConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}
func (c *publishErrorConn) Close() error              { return nil }
func (c *publishErrorConn) Begin() (driver.Tx, error) { return c, nil }
func (c *publishErrorConn) Commit() error             { c.owner.committed = true; return nil }
func (c *publishErrorConn) Rollback() error           { return nil }
func (c *publishErrorConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	c.owner.queries++
	return &publishErrorRows{columns: c.owner.columns, values: c.owner.values}, nil
}

type publishErrorRows struct {
	columns []string
	values  []driver.Value
}

func (r *publishErrorRows) Columns() []string { return r.columns }
func (r *publishErrorRows) Close() error      { return nil }
func (r *publishErrorRows) Next(dest []driver.Value) error {
	if r.values != nil {
		copy(dest, r.values)
		r.values = nil
		return nil
	}
	return errPublishRowsInterrupted
}

func TestPublisherPropagatesIterationErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		columns []string
		values  []driver.Value
		run     func(*ChangesetStore) error
	}{
		{
			name:    "claim queue",
			columns: []string{"id", "changeset_id", "patchset_id", "target_ref", "created_at"},
			values:  []driver.Value{"pending", "cs", "ps", DefaultTargetRef, time.Now()},
			run: func(s *ChangesetStore) error {
				_, err := s.claimPendingPublishBatchForRef(context.Background(), DefaultTargetRef, 10)
				return err
			},
		},
		{
			name:    "build changesets",
			columns: []string{"id", "authoring_slice_id", "author_subject_id", "title", "description", "status", "stack_id", "updated_at"},
			values:  []driver.Value{"cs", "slice", "author", "title", "", "pending_publish", "", time.Now()},
			run: func(s *ChangesetStore) error {
				_, err := s.buildPendingPublishBatch(context.Background(), &pendingPublishClaim{Rows: []pendingPublishRow{{ChangesetID: "cs", PatchsetID: "ps"}}})
				return err
			},
		},
		{
			name:    "reconcile path heads",
			columns: []string{"path"},
			values:  []driver.Value{"/file"},
			run: func(s *ChangesetStore) error {
				_, err := s.buildFailedPathHeadReconciles(context.Background(), DefaultTargetRef, "tree", []failedPendingUpdate{{ChangesetID: "cs"}})
				return err
			},
		},
	} {
		for _, partial := range []bool{false, true} {
			name := "before first row"
			if partial {
				name = "after first row"
			}
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				connector := &publishErrorConnector{columns: tc.columns}
				if partial {
					connector.values = tc.values
				}
				db := sql.OpenDB(connector)
				defer db.Close()
				if err := tc.run(&ChangesetStore{db: db}); !errors.Is(err, errPublishRowsInterrupted) {
					t.Fatalf("got %v, want iteration error", err)
				}
				if connector.committed || connector.queries != 1 {
					t.Fatalf("continued after interrupted stream: committed=%v queries=%d", connector.committed, connector.queries)
				}
			})
		}
	}
}
