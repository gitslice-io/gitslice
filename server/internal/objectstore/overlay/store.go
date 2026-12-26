// Package overlay provides a copy-on-write objectstore.Store that directs all
// mutations (Put, PutIfAbsent, Delete, Copy) into a writable local overlay
// while falling back read-only to an immutable backing store (such as
// production R2 + packed store) on reads.
//
// This enables staging migration rehearsals against a restored PostgreSQL
// snapshot without ever writing or deleting a single object in production
// object storage.
package overlay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"

	"gitslice.io/gitslice/core/objectstore"
	"gitslice.io/gitslice/server/storage"
)

type locationPrefetcher interface {
	PrefetchLocations(ctx context.Context, keys []string) error
}

// Store routes all writes and deletes exclusively to writable while serving
// reads from writable first and readOnlyFallback second.
type Store struct {
	writable objectstore.Store
	fallback objectstore.Store

	mu      sync.RWMutex
	deleted map[string]struct{}
}

// Wrap returns a copy-on-write Store layered over readOnlyFallback.
// Neither Put nor Delete is ever invoked on readOnlyFallback.
func Wrap(writable, readOnlyFallback objectstore.Store) *Store {
	return &Store{
		writable: writable,
		fallback: readOnlyFallback,
		deleted:  make(map[string]struct{}),
	}
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, storage.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

func (s *Store) isDeleted(key string) bool {
	s.mu.RLock()
	_, ok := s.deleted[key]
	s.mu.RUnlock()
	return ok
}

func (s *Store) clearDeleted(key string) {
	s.mu.Lock()
	delete(s.deleted, key)
	s.mu.Unlock()
}

func (s *Store) markDeleted(key string) {
	s.mu.Lock()
	s.deleted[key] = struct{}{}
	s.mu.Unlock()
}

// Put writes key exclusively to the writable overlay store.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if s.writable == nil {
		return fmt.Errorf("overlay writable store is not configured")
	}
	if err := s.writable.Put(ctx, key, r); err != nil {
		return err
	}
	s.clearDeleted(key)
	return nil
}

// PutIfAbsent writes key to the writable overlay only if it does not already
// exist in the overlay or the read-only fallback.
func (s *Store) PutIfAbsent(ctx context.Context, key string, r io.Reader) error {
	if s.writable == nil {
		return fmt.Errorf("overlay writable store is not configured")
	}
	rc, err := s.Get(ctx, key, 0, 1)
	if err == nil {
		_ = rc.Close()
		return nil
	}
	if !isNotFound(err) {
		return err
	}
	if cp, ok := s.writable.(storage.ConditionalPutter); ok {
		if err := cp.PutIfAbsent(ctx, key, r); err != nil {
			return err
		}
		s.clearDeleted(key)
		return nil
	}
	return s.Put(ctx, key, r)
}

// Get reads key from the writable overlay first, falling back read-only to the
// backing store if absent in the overlay and not locally deleted.
func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if s.isDeleted(key) {
		return nil, storage.ErrNotFound
	}
	if s.writable != nil {
		rc, err := s.writable.Get(ctx, key, offset, length)
		if err == nil || !isNotFound(err) {
			return rc, err
		}
	}
	if s.fallback == nil {
		return nil, storage.ErrNotFound
	}
	return s.fallback.Get(ctx, key, offset, length)
}

// Delete removes key only from the writable overlay and records a local
// tombstone so subsequent reads treat key as deleted without mutating fallback.
func (s *Store) Delete(ctx context.Context, key string) error {
	if s.writable != nil {
		if err := s.writable.Delete(ctx, key); err != nil && !isNotFound(err) {
			return err
		}
	}
	s.markDeleted(key)
	return nil
}

// Copy copies srcKey (from overlay or fallback) into dstKey in writable only.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	rc, err := s.Get(ctx, srcKey, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.Put(ctx, dstKey, rc)
}

// PrefetchLocations forwards read-only location prefetching to fallback.
func (s *Store) PrefetchLocations(ctx context.Context, keys []string) error {
	if pf, ok := s.fallback.(locationPrefetcher); ok {
		return pf.PrefetchLocations(ctx, keys)
	}
	return nil
}
