package sqldb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"reflect"
	"testing"
)

type recordedCall struct {
	kind  string
	query string
	args  []any
}

type stubDriver struct {
	skipDirect bool
	calls      []recordedCall
}

func (d *stubDriver) Open(_ string) (driver.Conn, error) {
	return &stubConn{drv: d}, nil
}

type stubConn struct {
	drv *stubDriver
}

func (c *stubConn) Prepare(query string) (driver.Stmt, error) {
	return &stubStmt{drv: c.drv, query: query}, nil
}

func (c *stubConn) PrepareContext(_ context.Context, query string) (driver.Stmt, error) {
	return &stubStmt{drv: c.drv, query: query}, nil
}

func (c *stubConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.drv.skipDirect && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	c.drv.calls = append(c.drv.calls, recordedCall{kind: "exec", query: query, args: extractArgs(args)})
	return driver.RowsAffected(1), nil
}

func (c *stubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.drv.skipDirect && len(args) > 0 {
		return nil, driver.ErrSkip
	}
	c.drv.calls = append(c.drv.calls, recordedCall{kind: "query", query: query, args: extractArgs(args)})
	return &stubRows{}, nil
}

func (c *stubConn) Close() error              { return nil }
func (c *stubConn) Begin() (driver.Tx, error) { return &stubTx{}, nil }

type stubTx struct{}

func (t *stubTx) Commit() error   { return nil }
func (t *stubTx) Rollback() error { return nil }

type stubStmt struct {
	drv   *stubDriver
	query string
}

func (s *stubStmt) Close() error  { return nil }
func (s *stubStmt) NumInput() int { return -1 }
func (s *stubStmt) Exec(args []driver.Value) (driver.Result, error) {
	out := make([]any, len(args))
	for i, v := range args {
		out[i] = v
	}
	s.drv.calls = append(s.drv.calls, recordedCall{kind: "stmt-exec", query: s.query, args: out})
	return driver.RowsAffected(1), nil
}
func (s *stubStmt) Query(args []driver.Value) (driver.Rows, error) {
	out := make([]any, len(args))
	for i, v := range args {
		out[i] = v
	}
	s.drv.calls = append(s.drv.calls, recordedCall{kind: "stmt-query", query: s.query, args: out})
	return &stubRows{}, nil
}
func (s *stubStmt) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.drv.calls = append(s.drv.calls, recordedCall{kind: "stmt-exec", query: s.query, args: extractArgs(args)})
	return driver.RowsAffected(1), nil
}
func (s *stubStmt) QueryContext(_ context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.drv.calls = append(s.drv.calls, recordedCall{kind: "stmt-query", query: s.query, args: extractArgs(args)})
	return &stubRows{}, nil
}

type stubRows struct{}

func (r *stubRows) Columns() []string           { return []string{"ok"} }
func (r *stubRows) Close() error                { return nil }
func (r *stubRows) Next(_ []driver.Value) error { return driver.ErrSkip }

func extractArgs(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, nv := range args {
		out[i] = nv.Value
	}
	return out
}

func TestRebindQuestionWithSlotsRewritesNowAndBackticks(t *testing.T) {
	q := "update `tbl$1` set updated_at = now(), label = 'now() $2', other = unknown() where id = $2 and (a = $1 or b = $2) and t < NOW( )"
	got, slots := RebindQuestionWithSlots(q, true)
	want := "update `tbl$1` set updated_at = now(6), label = 'now() $2', other = unknown() where id = ? and (a = ? or b = ?) and t < now(6)"
	if got != want {
		t.Fatalf("RebindQuestionWithSlots:\ngot:  %q\nwant: %q", got, want)
	}
	if !reflect.DeepEqual(slots, []int{2, 1, 2}) {
		t.Fatalf("slots = %v, want [2 1 2]", slots)
	}
}

func TestWrapQuestionRebindDriverDirectAndPrepareFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		driverName string
		skipDirect bool
		wantKind   string
	}{
		{name: "direct", driverName: "sqldb-stub-direct", skipDirect: false, wantKind: "exec"},
		{name: "prepare_fallback", driverName: "sqldb-stub-prepare", skipDirect: true, wantKind: "stmt-exec"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubDriver{skipDirect: tc.skipDirect}
			sql.Register(tc.driverName, WrapQuestionRebindDriver(stub, true))
			db, err := sql.Open(tc.driverName, "")
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			defer db.Close()

			if _, err := db.ExecContext(context.Background(),
				"update items set updated_at = now(), b = $2 where a = $1 or c = $1",
				"alpha", int64(7),
			); err != nil {
				t.Fatalf("ExecContext: %v", err)
			}
			if len(stub.calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(stub.calls))
			}
			got := stub.calls[0]
			if got.kind != tc.wantKind {
				t.Fatalf("call kind = %q, want %q", got.kind, tc.wantKind)
			}
			wantQ := "update items set updated_at = now(6), b = ? where a = ? or c = ?"
			if got.query != wantQ {
				t.Fatalf("query = %q, want %q", got.query, wantQ)
			}
			wantArgs := []any{int64(7), "alpha", "alpha"}
			if !reflect.DeepEqual(got.args, wantArgs) {
				t.Fatalf("args = %#v, want %#v", got.args, wantArgs)
			}
		})
	}
}
