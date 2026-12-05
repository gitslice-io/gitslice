// Package latency provides an artificial object-store delay for local
// benchmarks. It is a measurement aid, not a wrapper for production request
// paths.
package latency

import (
	"bytes"
	"context"
	"io"
	"time"

	"gitslice.io/gitslice/core/objectstore"
)

// ObjectStore is the storage contract wrapped by Store.
type ObjectStore = objectstore.Store

// Store delays each operation before forwarding it to the base object store.
type Store struct {
	base  ObjectStore
	delay time.Duration
}

// New returns an object store that delays operations by d. Non-positive delays
// pass operations through without waiting.
func New(base ObjectStore, d time.Duration) *Store {
	return &Store{base: base, delay: d}
}

// Put waits for the configured delay, then stores an object.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.base.Put(ctx, key, r)
}

// Get waits for the configured delay, then retrieves an object.
func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.base.Get(ctx, key, offset, length)
}

// Delete waits for the configured delay, then deletes an object.
func (s *Store) Delete(ctx context.Context, key string) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	return s.base.Delete(ctx, key)
}

// Copy waits for the configured delay, then copies srcKey to dstKey.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	if copier, ok := s.base.(interface {
		Copy(context.Context, string, string) error
	}); ok {
		return copier.Copy(ctx, dstKey, srcKey)
	}
	rc, err := s.base.Get(ctx, srcKey, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.base.Put(ctx, dstKey, rc)
}

// PutPack waits once for the configured delay, then forwards the pack write.
func (s *Store) PutPack(ctx context.Context, packKey string, objects map[string][]byte) error {
	if err := s.wait(ctx); err != nil {
		return err
	}
	if pw, ok := s.base.(interface {
		PutPack(context.Context, string, map[string][]byte) error
	}); ok {
		return pw.PutPack(ctx, packKey, objects)
	}
	for key, data := range objects {
		if err := s.Put(ctx, key, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	return nil
}

// PrefetchLocations forwards batch location prefetching to base when supported.
func (s *Store) PrefetchLocations(ctx context.Context, keys []string) error {
	if pf, ok := s.base.(interface {
		PrefetchLocations(context.Context, []string) error
	}); ok {
		return pf.PrefetchLocations(ctx, keys)
	}
	return nil
}

func (s *Store) wait(ctx context.Context) error {
	if s.delay <= 0 {
		return nil
	}
	timer := time.NewTimer(s.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
