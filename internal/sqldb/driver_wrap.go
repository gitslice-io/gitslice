package sqldb

import (
	"context"
	"database/sql/driver"
	"fmt"
)

// WrapQuestionRebindDriver wraps a database/sql driver (such as go-sql-driver/mysql)
// so queries authored with PostgreSQL-style $1..$N positional placeholders are
// transparently rewritten to '?' with reordered/duplicated arguments across
// ExecContext, QueryContext, and PrepareContext. When rewriteNow is true, bare
// now() expressions are also rewritten to now(6) for microsecond precision.
func WrapQuestionRebindDriver(base driver.Driver, rewriteNow bool) driver.Driver {
	return &rebindDriver{base: base, rewriteNow: rewriteNow}
}

type rebindDriver struct {
	base       driver.Driver
	rewriteNow bool
}

func (d *rebindDriver) Open(name string) (driver.Conn, error) {
	conn, err := d.base.Open(name)
	if err != nil {
		return nil, err
	}
	return &rebindConn{inner: conn, rewriteNow: d.rewriteNow}, nil
}

func (d *rebindDriver) OpenConnector(name string) (driver.Connector, error) {
	if dc, ok := d.base.(driver.DriverContext); ok {
		inner, err := dc.OpenConnector(name)
		if err != nil {
			return nil, err
		}
		return &rebindConnector{inner: inner, driver: d, rewriteNow: d.rewriteNow}, nil
	}
	return &dsnConnector{dsn: name, driver: d}, nil
}

type rebindConnector struct {
	inner      driver.Connector
	driver     driver.Driver
	rewriteNow bool
}

func (c *rebindConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &rebindConn{inner: conn, rewriteNow: c.rewriteNow}, nil
}

func (c *rebindConnector) Driver() driver.Driver {
	return c.driver
}

type dsnConnector struct {
	dsn    string
	driver driver.Driver
}

func (c *dsnConnector) Connect(_ context.Context) (driver.Conn, error) {
	return c.driver.Open(c.dsn)
}

func (c *dsnConnector) Driver() driver.Driver {
	return c.driver
}

type rebindConn struct {
	inner      driver.Conn
	rewriteNow bool
}

func (c *rebindConn) Prepare(query string) (driver.Stmt, error) {
	rewritten, slots := RebindQuestionWithSlots(query, c.rewriteNow)
	stmt, err := c.inner.Prepare(rewritten)
	if err != nil {
		return nil, err
	}
	return newRebindStmt(stmt, slots), nil
}

func (c *rebindConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	rewritten, slots := RebindQuestionWithSlots(query, c.rewriteNow)
	var (
		stmt driver.Stmt
		err  error
	)
	if pc, ok := c.inner.(driver.ConnPrepareContext); ok {
		stmt, err = pc.PrepareContext(ctx, rewritten)
	} else {
		stmt, err = c.inner.Prepare(rewritten)
	}
	if err != nil {
		return nil, err
	}
	return newRebindStmt(stmt, slots), nil
}

func (c *rebindConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	ec, ok := c.inner.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rewritten, reboundArgs, err := rebindNamedValues(query, args, c.rewriteNow)
	if err != nil {
		return nil, err
	}
	return ec.ExecContext(ctx, rewritten, reboundArgs)
}

func (c *rebindConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	qc, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	rewritten, reboundArgs, err := rebindNamedValues(query, args, c.rewriteNow)
	if err != nil {
		return nil, err
	}
	return qc.QueryContext(ctx, rewritten, reboundArgs)
}

func (c *rebindConn) Begin() (driver.Tx, error) {
	return c.inner.Begin() //nolint:staticcheck // required by driver.Conn interface
}

func (c *rebindConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if bt, ok := c.inner.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.inner.Begin() //nolint:staticcheck // fallback when driver omits ConnBeginTx
}

func (c *rebindConn) Ping(ctx context.Context) error {
	if p, ok := c.inner.(driver.Pinger); ok {
		return p.Ping(ctx)
	}
	return nil
}

func (c *rebindConn) ResetSession(ctx context.Context) error {
	if r, ok := c.inner.(driver.SessionResetter); ok {
		return r.ResetSession(ctx)
	}
	return nil
}

func (c *rebindConn) IsValid() bool {
	if v, ok := c.inner.(driver.Validator); ok {
		return v.IsValid()
	}
	return true
}

func (c *rebindConn) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := c.inner.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func (c *rebindConn) Close() error {
	return c.inner.Close()
}

type rebindStmt struct {
	inner   driver.Stmt
	slots   []int
	maxSlot int
}

func newRebindStmt(inner driver.Stmt, slots []int) *rebindStmt {
	maxSlot := 0
	for _, s := range slots {
		if s > maxSlot {
			maxSlot = s
		}
	}
	return &rebindStmt{inner: inner, slots: slots, maxSlot: maxSlot}
}

func (s *rebindStmt) Close() error {
	return s.inner.Close()
}

func (s *rebindStmt) NumInput() int {
	if len(s.slots) > 0 {
		return s.maxSlot
	}
	return s.inner.NumInput()
}

func (s *rebindStmt) Exec(args []driver.Value) (driver.Result, error) {
	remapped, err := remapValues(s.slots, args)
	if err != nil {
		return nil, err
	}
	return s.inner.Exec(remapped) //nolint:staticcheck // required by driver.Stmt interface
}

func (s *rebindStmt) Query(args []driver.Value) (driver.Rows, error) {
	remapped, err := remapValues(s.slots, args)
	if err != nil {
		return nil, err
	}
	return s.inner.Query(remapped) //nolint:staticcheck // required by driver.Stmt interface
}

func (s *rebindStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	remapped, err := remapNamedValues(s.slots, args)
	if err != nil {
		return nil, err
	}
	if ec, ok := s.inner.(driver.StmtExecContext); ok {
		return ec.ExecContext(ctx, remapped)
	}
	return s.inner.Exec(namedToValues(remapped)) //nolint:staticcheck // fallback
}

func (s *rebindStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	remapped, err := remapNamedValues(s.slots, args)
	if err != nil {
		return nil, err
	}
	if qc, ok := s.inner.(driver.StmtQueryContext); ok {
		return qc.QueryContext(ctx, remapped)
	}
	return s.inner.Query(namedToValues(remapped)) //nolint:staticcheck // fallback
}

func (s *rebindStmt) CheckNamedValue(nv *driver.NamedValue) error {
	if checker, ok := s.inner.(driver.NamedValueChecker); ok {
		return checker.CheckNamedValue(nv)
	}
	return driver.ErrSkip
}

func rebindNamedValues(query string, args []driver.NamedValue, rewriteNow bool) (string, []driver.NamedValue, error) {
	rewritten, slots := RebindQuestionWithSlots(query, rewriteNow)
	if len(slots) == 0 {
		return rewritten, args, nil
	}
	remapped, err := remapNamedValues(slots, args)
	if err != nil {
		return "", nil, err
	}
	return rewritten, remapped, nil
}

func remapNamedValues(slots []int, args []driver.NamedValue) ([]driver.NamedValue, error) {
	if len(slots) == 0 {
		return args, nil
	}
	out := make([]driver.NamedValue, len(slots))
	for i, slot := range slots {
		if slot < 1 || slot > len(args) {
			return nil, fmt.Errorf("sqldb: placeholder $%d out of range for %d arguments", slot, len(args))
		}
		nv := args[slot-1]
		nv.Ordinal = i + 1
		nv.Name = ""
		out[i] = nv
	}
	return out, nil
}

func remapValues(slots []int, args []driver.Value) ([]driver.Value, error) {
	if len(slots) == 0 {
		return args, nil
	}
	out := make([]driver.Value, len(slots))
	for i, slot := range slots {
		if slot < 1 || slot > len(args) {
			return nil, fmt.Errorf("sqldb: placeholder $%d out of range for %d arguments", slot, len(args))
		}
		out[i] = args[slot-1]
	}
	return out, nil
}

func namedToValues(args []driver.NamedValue) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, nv := range args {
		out[i] = nv.Value
	}
	return out
}
