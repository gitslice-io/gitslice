package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// LeaseStore implements storage.LeaseCoordinator over the worker_leases table.
type LeaseStore struct {
	db *sql.DB
}

func (s *LeaseStore) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	name = strings.TrimSpace(name)
	owner = strings.TrimSpace(owner)
	if name == "" || owner == "" {
		return false, fmt.Errorf("lease name and owner are required")
	}
	if ttl <= 0 {
		ttl = time.Minute
	}
	now := time.Now().UTC()
	leaseUntil := now.Add(ttl)
	var grantedOwner string
	err := s.db.QueryRowContext(ctx, `
		insert into worker_leases (name, owner, lease_until, updated_at)
		values ($1, $2, $3, $4)
		on conflict (name) do update
		set owner = excluded.owner,
		    lease_until = excluded.lease_until,
		    updated_at = $4
		where worker_leases.lease_until < $4
		   or worker_leases.owner = excluded.owner
		returning owner
	`, name, owner, leaseUntil, now).Scan(&grantedOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return grantedOwner == owner, nil
}

func (s *LeaseStore) ReleaseLease(ctx context.Context, name, owner string) error {
	name = strings.TrimSpace(name)
	owner = strings.TrimSpace(owner)
	if name == "" || owner == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		delete from worker_leases
		where name = $1 and owner = $2
	`, name, owner)
	return err
}
