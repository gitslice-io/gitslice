// Package lru provides a small, generic, thread-safe bounded LRU cache with
// optional per-entry TTL, value cloning, and singleflight load coalescing.
package lru

import (
	"container/list"
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

type options[V any] struct {
	now      func() time.Time
	clone    func(V) V
	maxBytes int64
	sizeOf   func(V) int64
}

// Option configures a Cache created by New.
type Option[V any] func(*options[V])

// WithNow overrides the clock used for TTL checks (defaults to time.Now).
func WithNow[V any](now func() time.Time) Option[V] {
	return func(o *options[V]) {
		o.now = now
	}
}

// WithClone configures a function called when storing values and when returning
// values from Get or GetOrLoad so callers never alias mutable cached state.
func WithClone[V any](clone func(V) V) Option[V] {
	return func(o *options[V]) {
		o.clone = clone
	}
}

// WithMaxBytes enforces a byte budget alongside maxEntries using sizeOf to
// estimate each stored value's memory footprint. Entries whose estimated size
// exceeds maxBytes are not stored.
func WithMaxBytes[V any](maxBytes int64, sizeOf func(V) int64) Option[V] {
	return func(o *options[V]) {
		if maxBytes > 0 && sizeOf != nil {
			o.maxBytes = maxBytes
			o.sizeOf = sizeOf
		}
	}
}

type entry[K comparable, V any] struct {
	key       K
	val       V
	size      int64
	expiresAt time.Time
}

// Cache is a bounded, thread-safe LRU cache with optional per-entry expiry,
// byte-budgeted eviction, and singleflight load coalescing.
type Cache[K comparable, V any] struct {
	maxEntries int
	maxBytes   int64
	now        func() time.Time
	clone      func(V) V
	sizeOf     func(V) int64

	mu        sync.Mutex
	entries   map[K]*list.Element
	lru       *list.List
	usedBytes int64
	sf        singleflight.Group

	closeMu    sync.Mutex
	closed     bool
	lifeCtx    context.Context
	lifeCancel context.CancelFunc
	inFlight   sync.WaitGroup
}

// New creates a Cache holding at most maxEntries items. A non-positive
// maxEntries creates a zero-capacity cache that stores nothing (GetOrLoad still
// coalesces concurrent loads).
func New[K comparable, V any](maxEntries int, opts ...Option[V]) *Cache[K, V] {
	var cfg options[V]
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.now == nil {
		cfg.now = time.Now
	}
	if maxEntries < 0 {
		maxEntries = 0
	}
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	return &Cache[K, V]{
		maxEntries: maxEntries,
		maxBytes:   cfg.maxBytes,
		now:        cfg.now,
		clone:      cfg.clone,
		sizeOf:     cfg.sizeOf,
		entries:    make(map[K]*list.Element),
		lru:        list.New(),
		lifeCtx:    lifeCtx,
		lifeCancel: lifeCancel,
	}
}

func (c *Cache[K, V]) entryBytes(val V) int64 {
	if c.maxBytes <= 0 || c.sizeOf == nil {
		return 0
	}
	sz := c.sizeOf(val)
	if sz < 0 {
		return 0
	}
	return sz
}

func (c *Cache[K, V]) removeLocked(elem *list.Element) {
	e := elem.Value.(*entry[K, V])
	c.lru.Remove(elem)
	delete(c.entries, e.key)
	c.usedBytes -= e.size
}

// Get returns the cached value for key if present and not expired, promoting
// the entry to most-recently-used.
func (c *Cache[K, V]) Get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.entries[key]
	if !ok {
		var zero V
		return zero, false
	}
	e := elem.Value.(*entry[K, V])
	if isExpired(e.expiresAt, c.now()) {
		c.removeLocked(elem)
		var zero V
		return zero, false
	}
	c.lru.MoveToFront(elem)
	return c.cloneVal(e.val), true
}

// Put inserts or updates key with val and optional expiresAt (zero means no
// expiry). If expiresAt is non-zero and already elapsed, any existing entry
// for key is removed and nothing is stored.
func (c *Cache[K, V]) Put(key K, val V, expiresAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.maxEntries == 0 {
		return
	}
	at := c.now()
	if isExpired(expiresAt, at) {
		if elem, ok := c.entries[key]; ok {
			c.removeLocked(elem)
		}
		return
	}

	stored := c.cloneVal(val)
	sz := c.entryBytes(stored)
	if c.maxBytes > 0 && sz > c.maxBytes {
		if elem, ok := c.entries[key]; ok {
			c.removeLocked(elem)
		}
		return
	}

	if elem, ok := c.entries[key]; ok {
		e := elem.Value.(*entry[K, V])
		c.usedBytes += sz - e.size
		e.val = stored
		e.size = sz
		e.expiresAt = expiresAt
		c.lru.MoveToFront(elem)
		if c.maxBytes > 0 && c.usedBytes > c.maxBytes {
			c.evictExpiredLocked(at)
			for c.usedBytes > c.maxBytes {
				oldest := c.lru.Back()
				if oldest == nil || oldest == elem {
					break
				}
				c.removeLocked(oldest)
			}
		}
		return
	}

	if len(c.entries) >= c.maxEntries || (c.maxBytes > 0 && c.usedBytes+sz > c.maxBytes) {
		c.evictExpiredLocked(at)
		for len(c.entries) >= c.maxEntries || (c.maxBytes > 0 && c.usedBytes+sz > c.maxBytes) {
			oldest := c.lru.Back()
			if oldest == nil {
				break
			}
			c.removeLocked(oldest)
		}
	}

	c.entries[key] = c.lru.PushFront(&entry[K, V]{
		key:       key,
		val:       stored,
		size:      sz,
		expiresAt: expiresAt,
	})
	c.usedBytes += sz
}

func (c *Cache[K, V]) evictExpiredLocked(at time.Time) {
	for _, elem := range c.entries {
		if isExpired(elem.Value.(*entry[K, V]).expiresAt, at) {
			c.removeLocked(elem)
		}
	}
}

// Delete removes key from the cache if present.
func (c *Cache[K, V]) Delete(key K) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.removeLocked(elem)
	}
}

// Len returns the number of entries currently held in the cache (including any
// lazily expired entries not yet evicted).
func (c *Cache[K, V]) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Bytes returns the estimated total bytes currently held in the cache (0 when
// WithMaxBytes is not configured).
func (c *Cache[K, V]) Bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usedBytes
}

// Close cancels any in-flight GetOrLoad callbacks and waits for them to exit.
// Subsequent GetOrLoad misses return context.Canceled without invoking load.
// Close is safe to call multiple times and on a nil Cache.
func (c *Cache[K, V]) Close() {
	if c == nil {
		return
	}
	c.closeMu.Lock()
	if !c.closed {
		c.closed = true
		if c.lifeCancel != nil {
			c.lifeCancel()
		}
	}
	c.closeMu.Unlock()
	c.inFlight.Wait()
}

// GetOrLoad returns the cached value for key or invokes load, coalescing
// concurrent misses sharing sfKey via singleflight.
//
// load returns (value, expiresAt, cacheable, err). Errors are never cached.
// When cacheable is true and err is nil, the value is stored with expiresAt
// (zero means no expiry). When cacheable is false, the value is returned to
// waiting callers without being stored.
//
// Waiters observe ctx.Done() while a coalesced load is in flight; load itself
// receives a context detached from individual caller cancellation so one
// cancelled caller does not abort the shared load for coalesced peers, while
// Close cancels all in-flight loads and waits for them to finish.
func (c *Cache[K, V]) GetOrLoad(
	ctx context.Context,
	key K,
	sfKey string,
	load func(ctx context.Context) (V, time.Time, bool, error),
) (V, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		var zero V
		return zero, err
	}
	if val, ok := c.Get(key); ok {
		return val, nil
	}

	c.closeMu.Lock()
	if c.closed {
		c.closeMu.Unlock()
		var zero V
		return zero, context.Canceled
	}
	lifeCtx := c.lifeCtx
	c.inFlight.Add(1)
	c.closeMu.Unlock()

	type loadResult struct {
		val any
		err error
	}
	ch := make(chan loadResult, 1)
	go func() {
		defer c.inFlight.Done()
		val, err, _ := c.sf.Do(sfKey, func() (any, error) {
			if val, ok := c.Get(key); ok {
				return val, nil
			}
			if lifeCtx != nil {
				if err := lifeCtx.Err(); err != nil {
					return nil, err
				}
			}
			loadCtx, cancelLoad := context.WithCancel(context.WithoutCancel(ctx))
			defer cancelLoad()
			if lifeCtx != nil {
				stop := context.AfterFunc(lifeCtx, cancelLoad)
				defer stop()
			}
			val, expiresAt, cacheable, err := load(loadCtx)
			if err != nil {
				return nil, err
			}
			if cacheable {
				c.Put(key, val, expiresAt)
			}
			return c.cloneVal(val), nil
		})
		ch <- loadResult{val: val, err: err}
	}()

	select {
	case <-ctx.Done():
		var zero V
		return zero, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			var zero V
			return zero, res.err
		}
		val, _ := res.val.(V)
		return c.cloneVal(val), nil
	}
}

func (c *Cache[K, V]) cloneVal(v V) V {
	if c.clone != nil {
		return c.clone(v)
	}
	return v
}

func isExpired(expiresAt, at time.Time) bool {
	return !expiresAt.IsZero() && !at.Before(expiresAt)
}
