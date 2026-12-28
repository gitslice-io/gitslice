package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	corev1 "gitslice.io/gitslice/proto/core/v1"
	"gitslice.io/gitslice/server/storage"
)

func TestIsIssueNumberConflict(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "postgres issues_slice_id_number_key",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: "issues_slice_id_number_key"},
			want: true,
		},
		{
			name: "postgres wrapped unique violation without constraint name",
			err:  fmt.Errorf("wrap: %w", &pgconn.PgError{Code: "23505"}),
			want: true,
		},
		{
			name: "postgres primary key collision ignored",
			err:  &pgconn.PgError{Code: "23505", ConstraintName: "issues_pkey"},
			want: false,
		},
		{
			name: "mysql uq_issues_slice_number",
			err:  &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'slc_1-4' for key 'issues.uq_issues_slice_number'"},
			want: true,
		},
		{
			name: "mysql primary key collision ignored",
			err:  &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'iss_1' for key 'issues.PRIMARY'"},
			want: false,
		},
		{
			name: "non-unique error ignored",
			err:  errors.New("connection reset"),
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIssueNumberConflict(tc.err); got != tc.want {
				t.Fatalf("isIssueNumberConflict(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// issueRaceFakeDB is a minimal database/sql/driver simulating concurrent
// transactions reading the same MAX(number) and enforcing UNIQUE(slice_id, number)
// with either Postgres (23505) or MySQL/TiDB (1062) errors.
type issueRaceFakeDB struct {
	mu            sync.Mutex
	maxBySlice    map[string]int64
	takenNumbers  map[string]map[int64]bool
	uniqueErrKind string // "pg" or "mysql"
	alwaysFail    bool
	lockSliceRow  bool
	sliceRowLocks map[string]*sync.Mutex
	lockQueries   []string
	insertCalls   atomic.Int64
	conflicts     atomic.Int64
	barrier       chan struct{}
	barrierCount  atomic.Int32
	barrierTarget int32
}

type issueRaceDriver struct {
	state *issueRaceFakeDB
}

func (d *issueRaceDriver) Open(_ string) (driver.Conn, error) {
	return &issueRaceConn{state: d.state}, nil
}

type issueRaceConn struct {
	state       *issueRaceFakeDB
	heldRowLock *sync.Mutex
}

func (c *issueRaceConn) Prepare(query string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *issueRaceConn) Close() error                              { return nil }
func (c *issueRaceConn) Begin() (driver.Tx, error)                 { return &issueRaceTx{conn: c}, nil }
func (c *issueRaceConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	return &issueRaceTx{conn: c}, nil
}

func (c *issueRaceConn) releaseRowLock() {
	if c.heldRowLock != nil {
		c.heldRowLock.Unlock()
		c.heldRowLock = nil
	}
}

func (c *issueRaceConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	q := strings.ToLower(query)
	if strings.Contains(q, "from slices") {
		sliceID := args[0].Value.(string)
		c.state.mu.Lock()
		c.state.lockQueries = append(c.state.lockQueries, strings.Join(strings.Fields(q), " "))
		var rowMu *sync.Mutex
		if c.state.lockSliceRow {
			if c.state.sliceRowLocks == nil {
				c.state.sliceRowLocks = map[string]*sync.Mutex{}
			}
			rowMu = c.state.sliceRowLocks[sliceID]
			if rowMu == nil {
				rowMu = &sync.Mutex{}
				c.state.sliceRowLocks[sliceID] = rowMu
			}
		}
		c.state.mu.Unlock()
		if rowMu != nil {
			rowMu.Lock()
			c.heldRowLock = rowMu
			return &issueSingleValRows{cols: []string{"id"}, val: sliceID}, nil
		}
		return &issueEmptyRows{}, nil
	}
	if strings.Contains(q, "max(number)") {
		sliceID := args[0].Value.(string)
		c.state.mu.Lock()
		maxNum := c.state.maxBySlice[sliceID]
		c.state.mu.Unlock()
		// Optional barrier to force multiple concurrent callers to observe the
		// exact same MAX(number) before attempting INSERT.
		if c.state.barrier != nil && c.state.barrierTarget > 0 {
			if c.state.barrierCount.Add(1) == c.state.barrierTarget {
				close(c.state.barrier)
			}
			<-c.state.barrier
		}
		return &issueSingleValRows{cols: []string{"max"}, val: maxNum}, nil
	}
	// resolveAttributionQuery lookup: return no rows so it falls back to actor.
	return &issueEmptyRows{}, nil
}

func (c *issueRaceConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	q := strings.ToLower(query)
	if !strings.Contains(q, "insert into issues") {
		return driver.RowsAffected(0), nil
	}
	c.state.insertCalls.Add(1)
	sliceID := args[1].Value.(string)
	num := args[4].Value.(int64)

	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.alwaysFail {
		c.state.conflicts.Add(1)
		return nil, c.state.uniqueErr(sliceID, num)
	}
	if c.state.takenNumbers[sliceID] == nil {
		c.state.takenNumbers[sliceID] = map[int64]bool{}
	}
	if c.state.takenNumbers[sliceID][num] {
		c.state.conflicts.Add(1)
		return nil, c.state.uniqueErr(sliceID, num)
	}
	c.state.takenNumbers[sliceID][num] = true
	if num > c.state.maxBySlice[sliceID] {
		c.state.maxBySlice[sliceID] = num
	}
	return driver.RowsAffected(1), nil
}

func (s *issueRaceFakeDB) uniqueErr(sliceID string, num int64) error {
	if s.uniqueErrKind == "mysql" {
		return &mysql.MySQLError{
			Number:  1062,
			Message: fmt.Sprintf("Duplicate entry '%s-%d' for key 'issues.uq_issues_slice_number'", sliceID, num),
		}
	}
	return &pgconn.PgError{
		Code:           "23505",
		ConstraintName: "issues_slice_id_number_key",
		Message:        `duplicate key value violates unique constraint "issues_slice_id_number_key"`,
	}
}

type issueRaceTx struct {
	conn *issueRaceConn
}

func (t *issueRaceTx) Commit() error {
	if t.conn != nil {
		t.conn.releaseRowLock()
	}
	return nil
}

func (t *issueRaceTx) Rollback() error {
	if t.conn != nil {
		t.conn.releaseRowLock()
	}
	return nil
}

type issueSingleValRows struct {
	cols []string
	val  any
	done bool
}

func (r *issueSingleValRows) Columns() []string { return r.cols }
func (r *issueSingleValRows) Close() error      { return nil }
func (r *issueSingleValRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

type issueEmptyRows struct{}

func (r *issueEmptyRows) Columns() []string           { return []string{"id"} }
func (r *issueEmptyRows) Close() error                { return nil }
func (r *issueEmptyRows) Next(_ []driver.Value) error { return io.EOF }

var issueRaceDriverSeq atomic.Int64

func openFakeIssueRaceDB(t *testing.T, state *issueRaceFakeDB) *sql.DB {
	t.Helper()
	name := fmt.Sprintf("gitslice-issue-race-test-%d", issueRaceDriverSeq.Add(1))
	sql.Register(name, &issueRaceDriver{state: state})
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(32)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestIssueStoreCreateIssueConcurrentRetry(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"pg", "mysql"} {
		t.Run("cross-replica concurrent race retries "+kind, func(t *testing.T) {
			t.Parallel()
			const replicas = 12
			state := &issueRaceFakeDB{
				maxBySlice:    map[string]int64{},
				takenNumbers:  map[string]map[int64]bool{},
				uniqueErrKind: kind,
				barrier:       make(chan struct{}),
				barrierTarget: replicas,
			}
			db := openFakeIssueRaceDB(t, state)
			if kind == "mysql" {
				registerDBDialect(db, mysqlDialect)
				t.Cleanup(func() { unregisterDBDialect(db) })
			}
			ctx := context.Background()

			// Use a separate IssueStore per goroutine to bypass the in-process
			// keylock and exercise real cross-replica UNIQUE(slice_id, number)
			// collisions with the barrier forcing all 12 replicas to read MAX=0
			// when no slices row lock is held.
			var wg sync.WaitGroup
			errs := make([]error, replicas)
			nums := make([]int64, replicas)
			for i := 0; i < replicas; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					store := &IssueStore{db: db}
					iss, err := store.CreateIssue(ctx, storage.CreateIssueInput{
						SliceID:         "slc_concurrent",
						Slice:           &corev1.SliceRef{Account: "acme", Slice: "app"},
						Title:           fmt.Sprintf("feedback-%d", idx),
						AuthorSubjectID: "user_alice",
					})
					if err != nil {
						errs[idx] = err
						return
					}
					nums[idx] = iss.GetNumber()
				}(i)
			}
			wg.Wait()

			seen := map[int64]bool{}
			for i, err := range errs {
				if err != nil {
					t.Fatalf("replica %d failed: %v", i, err)
				}
				if nums[i] < 1 || nums[i] > replicas {
					t.Fatalf("replica %d got out-of-range issue number %d", i, nums[i])
				}
				if seen[nums[i]] {
					t.Fatalf("duplicate issue number %d", nums[i])
				}
				seen[nums[i]] = true
			}
			if state.conflicts.Load() == 0 {
				t.Fatalf("expected barrier to trigger at least one %s unique conflict retry", kind)
			}
			wantLock := "for no key update"
			if kind == "mysql" {
				wantLock = "for update"
			}
			state.mu.Lock()
			lockQueries := append([]string(nil), state.lockQueries...)
			state.mu.Unlock()
			if len(lockQueries) == 0 || !strings.Contains(lockQueries[0], wantLock) {
				t.Fatalf("expected slice row lock query containing %q, got %v", wantLock, lockQueries)
			}
		})
	}

	t.Run("cross-replica slice row lock serializes without conflicts", func(t *testing.T) {
		t.Parallel()
		const replicas = 16
		state := &issueRaceFakeDB{
			maxBySlice:    map[string]int64{},
			takenNumbers:  map[string]map[int64]bool{},
			uniqueErrKind: "pg",
			lockSliceRow:  true,
		}
		db := openFakeIssueRaceDB(t, state)
		ctx := context.Background()

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, replicas)
		nums := make([]int64, replicas)
		for i := 0; i < replicas; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				store := &IssueStore{db: db}
				iss, err := store.CreateIssue(ctx, storage.CreateIssueInput{
					SliceID:         "slc_locked",
					Slice:           &corev1.SliceRef{Account: "acme", Slice: "app"},
					Title:           fmt.Sprintf("locked-%d", idx),
					AuthorSubjectID: "user_alice",
				})
				if err != nil {
					errs[idx] = err
					return
				}
				nums[idx] = iss.GetNumber()
			}(i)
		}
		close(start)
		wg.Wait()

		seen := map[int64]bool{}
		for i, err := range errs {
			if err != nil {
				t.Fatalf("replica %d failed: %v", i, err)
			}
			if nums[i] < 1 || nums[i] > replicas {
				t.Fatalf("replica %d got out-of-range issue number %d", i, nums[i])
			}
			if seen[nums[i]] {
				t.Fatalf("duplicate issue number %d", nums[i])
			}
			seen[nums[i]] = true
		}
		if state.conflicts.Load() != 0 {
			t.Fatalf("expected 0 DB unique conflicts when slice row lock serializes replicas, got %d", state.conflicts.Load())
		}
		if got := len(state.lockQueries); got != replicas {
			t.Fatalf("expected %d slice row lock queries, got %d", replicas, got)
		}
	})

	t.Run("same-replica concurrent burst serializes cleanly without conflicts", func(t *testing.T) {
		t.Parallel()
		const workers = 24
		state := &issueRaceFakeDB{
			maxBySlice:    map[string]int64{},
			takenNumbers:  map[string]map[int64]bool{},
			uniqueErrKind: "pg",
		}
		db := openFakeIssueRaceDB(t, state)
		store := &IssueStore{db: db}
		ctx := context.Background()

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, workers)
		nums := make([]int64, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				iss, err := store.CreateIssue(ctx, storage.CreateIssueInput{
					SliceID:         "slc_burst",
					Slice:           &corev1.SliceRef{Account: "acme", Slice: "app"},
					Title:           fmt.Sprintf("burst-%d", idx),
					AuthorSubjectID: "user_alice",
				})
				if err != nil {
					errs[idx] = err
					return
				}
				nums[idx] = iss.GetNumber()
			}(i)
		}
		close(start)
		wg.Wait()

		seen := map[int64]bool{}
		for i, err := range errs {
			if err != nil {
				t.Fatalf("worker %d failed: %v", i, err)
			}
			if nums[i] < 1 || nums[i] > workers {
				t.Fatalf("worker %d got out-of-range issue number %d", i, nums[i])
			}
			if seen[nums[i]] {
				t.Fatalf("duplicate issue number %d", nums[i])
			}
			seen[nums[i]] = true
		}
		if state.conflicts.Load() != 0 {
			t.Fatalf("expected 0 DB unique conflicts within a single replica, got %d", state.conflicts.Load())
		}
	})

	t.Run("bounded retry stops after maxCreateIssueNumberAttempts on persistent conflict", func(t *testing.T) {
		t.Parallel()
		attempts := 0
		conflictErr := &pgconn.PgError{Code: "23505", ConstraintName: "issues_slice_id_number_key"}
		_, err := retryCreateIssueNumber(context.Background(), maxCreateIssueNumberAttempts, time.Millisecond, func() (*corev1.Issue, error) {
			attempts++
			return nil, conflictErr
		})
		if !errors.Is(err, conflictErr) {
			t.Fatalf("expected conflict error after exhaustion, got %v", err)
		}
		if attempts != maxCreateIssueNumberAttempts {
			t.Fatalf("attempts = %d, want %d", attempts, maxCreateIssueNumberAttempts)
		}

		// Non-number unique violation must not retry.
		attempts = 0
		pkeyErr := &pgconn.PgError{Code: "23505", ConstraintName: "issues_pkey"}
		_, err = retryCreateIssueNumber(context.Background(), maxCreateIssueNumberAttempts, time.Millisecond, func() (*corev1.Issue, error) {
			attempts++
			return nil, pkeyErr
		})
		if !errors.Is(err, pkeyErr) || attempts != 1 {
			t.Fatalf("pkey error: err=%v attempts=%d, want 1 attempt", err, attempts)
		}
	})
}

func TestIssueStoreConcurrentCreateIssuePostgres(t *testing.T) {
	t.Parallel()
	ctx, store := newPostgresTestStore(t)

	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	nums := make([]int64, workers)

	// Half share the store's IssueStore (in-process lock), half use separate
	// IssueStore instances on the same *sql.DB (simulating HA replicas racing on
	// issues_slice_id_number_key).
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			issueStore := store.Issues()
			if idx%2 == 1 {
				issueStore = &IssueStore{db: store.db, readPool: store.readPool}
			}
			iss, err := issueStore.CreateIssue(ctx, storage.CreateIssueInput{
				SliceID:         "slice_acme_payment",
				Slice:           &corev1.SliceRef{Account: "acme", Slice: "payment"},
				Title:           fmt.Sprintf("concurrent-pg-issue-%d", idx),
				AuthorSubjectID: "user_alice",
			})
			if err != nil {
				errs[idx] = err
				return
			}
			nums[idx] = iss.GetNumber()
		}(i)
	}
	close(start)
	wg.Wait()

	seen := make(map[int64]bool, workers)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if nums[i] < 1 || nums[i] > workers {
			t.Fatalf("worker %d got out-of-range issue number %d", i, nums[i])
		}
		if seen[nums[i]] {
			t.Fatalf("duplicate issue number %d", nums[i])
		}
		seen[nums[i]] = true
	}
}
