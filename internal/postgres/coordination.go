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
	if !isMySQLDB(s.db) {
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
	return inTx(ctx, s.db, func(tx *sql.Tx) (bool, error) {
		var existingOwner string
		var existingUntil time.Time
		err := tx.QueryRowContext(ctx, `
			select owner, lease_until
			from worker_leases
			where name = $1
			for update
		`, name).Scan(&existingOwner, &existingUntil)
		if errors.Is(err, sql.ErrNoRows) {
			if _, insErr := tx.ExecContext(ctx, `
				insert into worker_leases (name, owner, lease_until, updated_at)
				values ($1, $2, $3, $4)
			`, name, owner, leaseUntil, now); insErr != nil {
				if isUniqueViolation(insErr) {
					return false, nil
				}
				return false, insErr
			}
			return true, nil
		}
		if err != nil {
			return false, err
		}
		if !existingUntil.Before(now) && existingOwner != owner {
			return false, nil
		}
		if _, err := tx.ExecContext(ctx, `
			update worker_leases
			set owner = $2, lease_until = $3, updated_at = $4
			where name = $1
		`, name, owner, leaseUntil, now); err != nil {
			return false, err
		}
		return true, nil
	})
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
