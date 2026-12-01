package storage

import (
	"context"
	"log/slog"
	"time"
)

// LeaseCoordinator serializes periodic singleton background work (such as blame
// warming, check recovery, event pruning, and backfill sweeps) across multiple
// server replicas using short-lived storage leases. Unlike session-level
// advisory locks, lease rows work safely behind transaction-mode connection
// poolers and never hold an open DB transaction during object-store I/O.
type LeaseCoordinator interface {
	// TryAcquireLease claims name for owner for ttl if no active lease is held
	// by another owner. Returns true when acquired.
	TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error)
	// ReleaseLease frees name if it is still owned by owner.
	ReleaseLease(ctx context.Context, name, owner string) error
}

// WithLease runs fn only when coord is nil or grants a lease on name for owner.
// It returns true if fn ran.
func WithLease(ctx context.Context, coord LeaseCoordinator, name, owner string, ttl time.Duration, fn func(context.Context)) bool {
	if coord == nil {
		fn(ctx)
		return true
	}
	if owner == "" {
		owner = "default"
	}
	acquired, err := coord.TryAcquireLease(ctx, name, owner, ttl)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("worker lease acquire failed", "lease", name, "owner", owner, "error", err)
		}
		return false
	}
	if !acquired {
		return false
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if err := coord.ReleaseLease(relCtx, name, owner); err != nil {
			slog.Warn("worker lease release failed", "lease", name, "owner", owner, "error", err)
		}
	}()
	fn(ctx)
	return true
}
