package postgres

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"gitslice.io/gitslice/internal/ratelimit"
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

	var allowed bool
	err := l.db.QueryRowContext(ctx, `
		insert into rate_limit_buckets (bucket_key, tokens, last_refill, expires_at, last_allowed)
		values ($1, $2::double precision - 1, now(), now() + make_interval(secs => $4), true)
		on conflict (bucket_key) do update
		set tokens = case
				when (case when rate_limit_buckets.expires_at < now() then $2::double precision
				           else least($2::double precision, rate_limit_buckets.tokens + greatest(0, extract(epoch from (now() - rate_limit_buckets.last_refill))) * $3::double precision)
				      end) >= 1
				then (case when rate_limit_buckets.expires_at < now() then $2::double precision
				           else least($2::double precision, rate_limit_buckets.tokens + greatest(0, extract(epoch from (now() - rate_limit_buckets.last_refill))) * $3::double precision)
				      end) - 1
				else (case when rate_limit_buckets.expires_at < now() then $2::double precision
				           else least($2::double precision, rate_limit_buckets.tokens + greatest(0, extract(epoch from (now() - rate_limit_buckets.last_refill))) * $3::double precision)
				      end)
			end,
			last_allowed = (
				case when rate_limit_buckets.expires_at < now() then $2::double precision
				     else least($2::double precision, rate_limit_buckets.tokens + greatest(0, extract(epoch from (now() - rate_limit_buckets.last_refill))) * $3::double precision)
				end
			) >= 1,
			last_refill = now(),
			expires_at = now() + make_interval(secs => $4)
		returning last_allowed
	`, l.bucketKey(key), float64(l.burst), l.ratePerSec, l.ttl.Seconds()).Scan(&allowed)
	if err != nil {
		slog.Warn("postgres rate limiter failed; using local fallback", "prefix", l.prefix, "error", err)
		return l.fallback.Allow(key)
	}
	return allowed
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

	var avail float64
	err := l.db.QueryRowContext(ctx, `
		select case
			when expires_at < now() then $2::double precision
			else least($2::double precision, tokens + greatest(0, extract(epoch from (now() - last_refill))) * $3::double precision)
		end
		from rate_limit_buckets
		where bucket_key = $1
	`, l.bucketKey(key), float64(l.burst), l.ratePerSec).Scan(&avail)
	if errors.Is(err, sql.ErrNoRows) {
		return l.burst >= 1
	}
	if err != nil {
		slog.Warn("postgres rate limiter peek failed; using local fallback", "prefix", l.prefix, "error", err)
		return l.fallback.Peek(key)
	}
	return avail >= 1
}

// PruneExpiredRateLimits deletes expired bucket rows to keep the UNLOGGED table
// compact.
func (d *DB) PruneExpiredRateLimits(ctx context.Context) error {
	_, err := d.db.ExecContext(ctx, `delete from rate_limit_buckets where expires_at < now()`)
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
		_, _ = l.db.ExecContext(ctx, `delete from rate_limit_buckets where expires_at < now()`)
	}()
}
