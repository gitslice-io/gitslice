package postgres

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

const (
	maxSliceNumberAllocBatch = 256
	sliceNumberBatchTimeout  = 30 * time.Second
)

type sliceNumberResult struct {
	number int64
	err    error
}

type sliceNumberWaiter struct {
	ctx context.Context
	ch  chan sliceNumberResult
}

type sliceNumberQueue struct {
	mu       sync.Mutex
	inFlight bool
	waiters  []*sliceNumberWaiter
}

// sliceNumberAllocator coalesces concurrent per-slice changeset number
// allocations into a single atomic `UPDATE slices SET next_changeset_number =
// next_changeset_number + N` statement. A single caller pays zero batching
// delay (N = 1), while a burst of 1,000 concurrent CreateChangeset RPCs on the
// same slice resolves in a handful of DB round-trips instead of 1,000 serial
// row-locked transactions, and remains safe across multiple HA replicas.
type sliceNumberAllocator struct {
	mu       sync.Mutex
	perSlice map[string]*sliceNumberQueue
}

func (a *sliceNumberAllocator) queueFor(sliceID string) *sliceNumberQueue {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.perSlice == nil {
		a.perSlice = make(map[string]*sliceNumberQueue)
	}
	q := a.perSlice[sliceID]
	if q == nil {
		q = &sliceNumberQueue{}
		a.perSlice[sliceID] = q
	}
	return q
}

func (a *sliceNumberAllocator) Allocate(ctx context.Context, db *sql.DB, sliceID string) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	q := a.queueFor(sliceID)
	w := &sliceNumberWaiter{
		ctx: ctx,
		ch:  make(chan sliceNumberResult, 1),
	}

	q.mu.Lock()
	q.waiters = append(q.waiters, w)
	becomeLeader := !q.inFlight
	if becomeLeader {
		q.inFlight = true
	}
	q.mu.Unlock()

	if becomeLeader {
		a.drain(ctx, db, sliceID, q)
	}

	select {
	case res := <-w.ch:
		return res.number, res.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (a *sliceNumberAllocator) drain(leaderCtx context.Context, db *sql.DB, sliceID string, q *sliceNumberQueue) {
	for {
		q.mu.Lock()
		if len(q.waiters) == 0 {
			q.inFlight = false
			q.mu.Unlock()
			return
		}
		batch := make([]*sliceNumberWaiter, 0, min(len(q.waiters), maxSliceNumberAllocBatch))
		consumed := 0
		for consumed < len(q.waiters) && len(batch) < maxSliceNumberAllocBatch {
			w := q.waiters[consumed]
			consumed++
			if err := w.ctx.Err(); err != nil {
				w.ch <- sliceNumberResult{err: err}
				continue
			}
			batch = append(batch, w)
		}
		remaining := len(q.waiters) - consumed
		if remaining == 0 {
			q.waiters = q.waiters[:0]
		} else {
			copy(q.waiters, q.waiters[consumed:])
			for i := remaining; i < len(q.waiters); i++ {
				q.waiters[i] = nil
			}
			q.waiters = q.waiters[:remaining]
		}
		q.mu.Unlock()

		if len(batch) == 0 {
			continue
		}

		var queryCtx context.Context
		var cancel context.CancelFunc
		if len(batch) == 1 {
			queryCtx = batch[0].ctx
		} else {
			queryCtx, cancel = context.WithTimeout(context.WithoutCancel(leaderCtx), sliceNumberBatchTimeout)
		}
		base, err := reserveSliceChangesetNumbers(queryCtx, db, sliceID, int64(len(batch)))
		if cancel != nil {
			cancel()
		}
		for i, w := range batch {
			if err != nil {
				w.ch <- sliceNumberResult{err: err}
			} else {
				w.ch <- sliceNumberResult{number: base + int64(i)}
			}
		}
	}
}

func reserveSliceChangesetNumbers(ctx context.Context, db *sql.DB, sliceID string, count int64) (int64, error) {
	if isMySQLDB(db) {
		return inTx(ctx, db, func(tx *sql.Tx) (int64, error) {
			var base int64
			err := tx.QueryRowContext(ctx, `
				select next_changeset_number
				from slices
				where id = $1 and deleted_at is null
				for update
			`, sliceID).Scan(&base)
			if errors.Is(err, sql.ErrNoRows) {
				return 0, ErrNotFound
			}
			if err != nil {
				return 0, err
			}
			if _, err := tx.ExecContext(ctx, `
				update slices
				set next_changeset_number = next_changeset_number + $2
				where id = $1
			`, sliceID, count); err != nil {
				return 0, err
			}
			return base, nil
		})
	}
	var base int64
	err := db.QueryRowContext(ctx, `
		update slices
		set next_changeset_number = next_changeset_number + $2
		where id = $1 and deleted_at is null
		returning next_changeset_number - $2
	`, sliceID, count).Scan(&base)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return base, err
}
