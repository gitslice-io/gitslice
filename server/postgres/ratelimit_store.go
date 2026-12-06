package postgres

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/server/internal/ratelimit"
)

const (
	pgRateLimitTimeout       = 500 * time.Millisecond
	pgRateLimitPruneInterval = 5 * time.Minute
)

// RateLimiter implements ratelimit.QuotaLimiter over the UNLOGGED
// rate_limit_buckets table so multiple server replicas enforce a shared token
// bucket per key. On transient database errors it falls back to an in-process
// limiter rather than blocking or failing open.
type RateLimiter struct {
	db         *sql.DB
	prefix     string
	ratePerSec float64
	burst      int
	ttl        time.Duration
	fallback   *ratelimit.Limiter
	lastPrune  atomic.Int64
}

// NewRateLimiter constructs a PostgreSQL-backed distributed token-bucket
// limiter namespaced by prefix.
func (d *DB) NewRateLimiter(prefix string, ratePerSec float64, burst int, ttl time.Duration) *RateLimiter {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &RateLimiter{
		db:         d.db,
		prefix:     prefix,
		ratePerSec: ratePerSec,
		burst:      burst,
		ttl:        ttl,
		fallback:   ratelimit.New(ratePerSec, burst, ttl),
	}
}

func (l *RateLimiter) bucketKey(key string) string {
	if l.prefix == "" {
		return key
	}
	return l.prefix + ":" + key
}

// Allow consumes one token from the shared bucket for key if available.
func (l *RateLimiter) Allow(key string) bool {
	if l == nil || l.ratePerSec <= 0 {
		return true
	}
	if l.burst < 1 {
		return false
	}
	l.maybePruneExpired()

	ctx, cancel := context.WithTimeout(context.Background(), pgRateLimitTimeout)
	defer cancel()

	keyName := l.bucketKey(key)
	now := time.Now().UTC()
	expiresAt := now.Add(l.ttl)
	burst := float64(l.burst)

	allowed, err := inTx(ctx, l.db, func(tx *sql.Tx) (bool, error) {
		var (
			tokens     float64
			lastRefill time.Time
			prevExpiry time.Time
		)
		err := tx.QueryRowContext(ctx, `
			select tokens, last_refill, expires_at
			from rate_limit_buckets
			where bucket_key = $1
			for update
		`, keyName).Scan(&tokens, &lastRefill, &prevExpiry)
		if errors.Is(err, sql.ErrNoRows) {
			if _, insErr := tx.ExecContext(ctx, `
				insert into rate_limit_buckets (bucket_key, tokens, last_refill, expires_at, last_allowed)
				values ($1, $2, $3, $4, true)
			`, keyName, burst-1, now, expiresAt); insErr != nil {
				if isUniqueViolation(insErr) {
					// Another replica inserted concurrently; re-read under lock.
					if err := tx.QueryRowContext(ctx, `
						select tokens, last_refill, expires_at
						from rate_limit_buckets
						where bucket_key = $1
						for update
					`, keyName).Scan(&tokens, &lastRefill, &prevExpiry); err != nil {
						return false, err
					}
				} else {
					return false, insErr
				}
			} else {
				return true, nil
			}
		} else if err != nil {
			return false, err
		}

		avail := l.refillTokens(tokens, lastRefill, prevExpiry, now)
		grant := avail >= 1
		nextTokens := avail
		if grant {
			nextTokens = avail - 1
		}
		if _, err := tx.ExecContext(ctx, `
			update rate_limit_buckets
			set tokens = $2, last_refill = $3, expires_at = $4, last_allowed = $5
			where bucket_key = $1
		`, keyName, nextTokens, now, expiresAt, grant); err != nil {
			return false, err
		}
		return grant, nil
	})
	if err != nil {
		slog.Warn("postgres rate limiter failed; using local fallback", "prefix", l.prefix, "error", err)
		return l.fallback.Allow(key)
	}
	return allowed
}

func (l *RateLimiter) refillTokens(tokens float64, lastRefill, expiresAt, now time.Time) float64 {
	burst := float64(l.burst)
	if expiresAt.Before(now) {
		return burst
	}
	elapsed := now.Sub(lastRefill).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	avail := tokens + elapsed*l.ratePerSec
	if avail > burst {
		avail = burst
	}
	return avail
}

// Peek reports whether key currently has at least one token available without
// consuming it.
func (l *RateLimiter) Peek(key string) bool {
	if l == nil || l.ratePerSec <= 0 {
		return true
	}
	if l.burst < 1 {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), pgRateLimitTimeout)
	defer cancel()

	var (
		tokens     float64
		lastRefill time.Time
		expiresAt  time.Time
	)
	err := l.db.QueryRowContext(ctx, `
		select tokens, last_refill, expires_at
		from rate_limit_buckets
		where bucket_key = $1
	`, l.bucketKey(key)).Scan(&tokens, &lastRefill, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return l.burst >= 1
	}
	if err != nil {
		slog.Warn("postgres rate limiter peek failed; using local fallback", "prefix", l.prefix, "error", err)
		return l.fallback.Peek(key)
	}
	return l.refillTokens(tokens, lastRefill, expiresAt, time.Now().UTC()) >= 1
}

// PruneExpiredRateLimits deletes expired bucket rows to keep the table compact.
func (d *DB) PruneExpiredRateLimits(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `delete from rate_limit_buckets where expires_at < $1`, time.Now().UTC())
	return err
}

func (l *RateLimiter) maybePruneExpired() {
	now := time.Now().UnixNano()
	prev := l.lastPrune.Load()
	if prev != 0 && time.Duration(now-prev) < pgRateLimitPruneInterval {
		return
	}
	if !l.lastPrune.CompareAndSwap(prev, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = l.db.ExecContext(ctx, `delete from rate_limit_buckets where expires_at < $1`, time.Now().UTC())
	}()
}
