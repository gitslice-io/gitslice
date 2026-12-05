package memory

import (
	"context"
	"fmt"
	"strings"
	"time"

	"gitslice.io/gitslice/internal/storage"
)

type workerLeaseRecord struct {
	owner      string
	leaseUntil time.Time
}

// LeaseStore is the in-memory implementation of storage.LeaseCoordinator used
// by unit tests and multi-replica coordination tests.
type LeaseStore struct {
	b *backend
}

var _ storage.LeaseCoordinator = (*LeaseStore)(nil)

func (s *LeaseStore) TryAcquireLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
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

	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if s.b.workerLeases == nil {
		s.b.workerLeases = map[string]workerLeaseRecord{}
	}
	if existing, ok := s.b.workerLeases[name]; ok {
		if !existing.leaseUntil.Before(now) && existing.owner != owner {
			return false, nil
		}
	}
	s.b.workerLeases[name] = workerLeaseRecord{
		owner:      owner,
		leaseUntil: leaseUntil,
	}
	return true, nil
}

func (s *LeaseStore) ReleaseLease(ctx context.Context, name, owner string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	name = strings.TrimSpace(name)
	owner = strings.TrimSpace(owner)
	if name == "" || owner == "" {
		return nil
	}
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	if existing, ok := s.b.workerLeases[name]; ok && existing.owner == owner {
		delete(s.b.workerLeases, name)
	}
	return nil
}
