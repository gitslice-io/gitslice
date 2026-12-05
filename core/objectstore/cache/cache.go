// Package cache wraps an object store with a bounded in-memory cache. All
// objects in this store are content-addressed and immutable (blobs keyed by
// content hash, tree nodes keyed by tree id), so serving a cached value for a
// key is always correct.
//
// Put populates the cache (write-through), and Get serves cached keys without
// touching the inner store. A full-object Get that misses also fills the cache
// once the caller has read the object to EOF, as long as it fits within
// maxObjectBytes. Larger objects and partial (ranged) reads stream through
// without being cached, and nothing beyond maxObjectBytes is ever buffered.
//
// Read-fill matters for serving: an instance that did not write an object
// (every instance after a restart or scale-from-zero) would otherwise fetch the
// same tree nodes from remote object storage on every request.
package cache

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"

	"gitslice.io/gitslice/core/objectstore"
)

const (
	defaultMaxObjectBytes int64 = 4 << 20
	cacheShardCount             = 64

	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

type ObjectStore = objectstore.Store

type objectCopier interface {
	Copy(ctx context.Context, dstKey, srcKey string) error
}

type packWriter interface {
	PutPack(ctx context.Context, packKey string, objects map[string][]byte) error
}

type locationPrefetcher interface {
	PrefetchLocations(ctx context.Context, keys []string) error
}

type Store struct {
	inner          ObjectStore
	maxBytes       int64
	maxObjectBytes int64
	shardTarget    int64

	totalBytes  atomic.Int64
	evictCursor atomic.Uint64
	shards      [cacheShardCount]cacheShard
}

type cacheShard struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	lru     *list.List
	bytes   int64
	_       [24]byte // pad to avoid false sharing between adjacent shard mutexes
}

type entry struct {
	key  string
	data []byte
}

// New wraps inner with a write-through cache bounded to maxBytes total. Objects
// larger than maxObjectBytes are never cached. When maxBytes <= 0 the inner store
// is returned unwrapped (caching disabled).
func New(inner ObjectStore, maxBytes, maxObjectBytes int64) ObjectStore {
	if maxBytes <= 0 {
		return inner
	}
	if maxObjectBytes <= 0 {
		maxObjectBytes = defaultMaxObjectBytes
	}
	target := maxBytes / cacheShardCount
	if target < 1 {
		target = 1
	}
	s := &Store{
		inner:          inner,
		maxBytes:       maxBytes,
		maxObjectBytes: maxObjectBytes,
		shardTarget:    target,
	}
	for i := range s.shards {
		s.shards[i].entries = make(map[string]*list.Element)
		s.shards[i].lru = list.New()
	}
	return s
}

func cacheShardIndex(key string) int {
	h := fnvOffset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	return int(h & (cacheShardCount - 1))
}

func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if r == nil {
		return fmt.Errorf("object reader is required")
	}

	// If the caller supplied a seekable reader (e.g. a staged *os.File) whose
	// size exceeds maxObjectBytes, pass it straight through to the inner store
	// so neither cache.Store nor r2.Store buffers it in heap memory.
	if rs, ok := r.(io.ReadSeeker); ok {
		if size, ok := seekableRemainingSize(rs); ok && size > s.maxObjectBytes {
			if err := s.inner.Put(ctx, key, rs); err != nil {
				return err
			}
			s.remove(key)
			return nil
		}
	}

	head, err := io.ReadAll(io.LimitReader(r, s.maxObjectBytes+1))
	if err != nil {
		return err
	}
	if int64(len(head)) > s.maxObjectBytes {
		if err := s.inner.Put(ctx, key, io.MultiReader(bytes.NewReader(head), r)); err != nil {
			return err
		}
		s.remove(key)
		return nil
	}
	if err := s.inner.Put(ctx, key, bytes.NewReader(head)); err != nil {
		return err
	}
	s.insert(key, head)
	return nil
}

// PutPack forwards a batched pack write to inner when supported (or falls back
// to individual Puts). Bulk pack writes bypass write-through insertion into the
// byte cache so large blob/history imports do not evict hot read-cached objects
// or spike heap memory; subsequent full-object Gets still read-fill on miss.
func (s *Store) PutPack(ctx context.Context, packKey string, objects map[string][]byte) error {
	if len(objects) == 0 {
		return nil
	}
	if pw, ok := s.inner.(packWriter); ok {
		return pw.PutPack(ctx, packKey, objects)
	}
	for key, data := range objects {
		if err := s.Put(ctx, key, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	return nil
}

// PrefetchLocations filters out keys already present in the byte cache and
// forwards remaining keys to inner when it supports batch location prefetching.
func (s *Store) PrefetchLocations(ctx context.Context, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	pf, ok := s.inner.(locationPrefetcher)
	if !ok {
		return nil
	}
	missing := make([]string, 0, len(keys))
	for _, k := range keys {
		if !s.hasEntry(k) {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return pf.PrefetchLocations(ctx, missing)
}

// Copy copies srcKey to dstKey, delegating to inner.Copy when supported so
// remote object stores can promote objects server-side without re-uploading.
func (s *Store) Copy(ctx context.Context, dstKey, srcKey string) error {
	if copier, ok := s.inner.(objectCopier); ok {
		if err := copier.Copy(ctx, dstKey, srcKey); err != nil {
			return err
		}
		if data, ok, err := s.cachedRange(srcKey, 0, 0); err == nil && ok {
			s.insert(dstKey, append([]byte(nil), data...))
		} else {
			s.remove(dstKey)
		}
		return nil
	}
	rc, err := s.Get(ctx, srcKey, 0, 0)
	if err != nil {
		return err
	}
	defer rc.Close()
	return s.Put(ctx, dstKey, rc)
}

func seekableRemainingSize(rs io.ReadSeeker) (int64, bool) {
	cur, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, false
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, false
	}
	if _, err := rs.Seek(cur, io.SeekStart); err != nil {
		return 0, false
	}
	if end < cur {
		return 0, false
	}
	return end - cur, true
}

func (s *Store) Get(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if data, ok, err := s.cachedRange(key, offset, length); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	rc, err := s.inner.Get(ctx, key, offset, length)
	if err != nil || offset > 0 || length > 0 {
		return rc, err
	}
	return &fillingReader{store: s, key: key, inner: rc}, nil
}

// fillingReader passes a full-object read through and, if the object reaches
// EOF within maxObjectBytes, inserts it into the cache. Once the object grows
// past the limit it stops buffering and the read continues as a plain stream.
type fillingReader struct {
	store    *Store
	key      string
	inner    io.ReadCloser
	buf      []byte
	overflow bool
	done     bool
}

func (r *fillingReader) Read(p []byte) (int, error) {
	n, err := r.inner.Read(p)
	if n > 0 && !r.overflow {
		if int64(len(r.buf)+n) > r.store.maxObjectBytes {
			r.overflow = true
			r.buf = nil
		} else {
			r.buf = append(r.buf, p[:n]...)
		}
	}
	if err == io.EOF && !r.overflow && !r.done {
		r.done = true
		data := r.buf
		if data == nil {
			data = []byte{}
		}
		r.store.insert(r.key, data)
		r.buf = nil
	}
	return n, err
}

func (r *fillingReader) Close() error {
	r.buf = nil
	return r.inner.Close()
}

func (s *Store) Delete(ctx context.Context, key string) error {
	err := s.inner.Delete(ctx, key)
	s.remove(key)
	return err
}

func (s *Store) cachedBytes() int64 {
	return s.totalBytes.Load()
}

func (s *Store) hasEntry(key string) bool {
	sh := &s.shards[cacheShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	_, ok := sh.entries[key]
	return ok
}

func (s *Store) cachedRange(key string, offset, length int64) ([]byte, bool, error) {
	sh := &s.shards[cacheShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	elem, ok := sh.entries[key]
	if !ok {
		return nil, false, nil
	}
	sh.lru.MoveToFront(elem)
	data := elem.Value.(*entry).data
	ranged, err := objectRange(data, offset, length)
	if err != nil {
		return nil, true, err
	}
	return ranged, true, nil
}

func (s *Store) insert(key string, data []byte) {
	size := int64(len(data))
	if size > s.maxBytes {
		s.remove(key)
		return
	}
	sh := &s.shards[cacheShardIndex(key)]
	sh.mu.Lock()
	var delta int64
	if elem, ok := sh.entries[key]; ok {
		ent := elem.Value.(*entry)
		delta = size - int64(len(ent.data))
		ent.data = data
		sh.bytes += delta
		sh.lru.MoveToFront(elem)
	} else {
		elem := sh.lru.PushFront(&entry{key: key, data: data})
		sh.entries[key] = elem
		delta = size
		sh.bytes += delta
	}
	total := s.totalBytes.Add(delta)
	for total > s.maxBytes && sh.bytes > s.shardTarget {
		elem := sh.lru.Back()
		if elem == nil {
			break
		}
		evicted := elem.Value.(*entry)
		if evicted.key == key {
			break
		}
		evictedBytes := s.removeShardLocked(sh, elem)
		total = s.totalBytes.Add(-evictedBytes)
	}
	sh.mu.Unlock()

	if total > s.maxBytes {
		s.evictAcrossShards(key)
	}
}

func (s *Store) remove(key string) {
	sh := &s.shards[cacheShardIndex(key)]
	sh.mu.Lock()
	var freed int64
	if elem, ok := sh.entries[key]; ok {
		freed = s.removeShardLocked(sh, elem)
	}
	sh.mu.Unlock()
	if freed != 0 {
		s.totalBytes.Add(-freed)
	}
}

func (s *Store) removeShardLocked(sh *cacheShard, elem *list.Element) int64 {
	ent := elem.Value.(*entry)
	freed := int64(len(ent.data))
	sh.bytes -= freed
	delete(sh.entries, ent.key)
	sh.lru.Remove(elem)
	return freed
}

func (s *Store) evictAcrossShards(keepKey string) {
	start := int(s.evictCursor.Add(1)) & (cacheShardCount - 1)
	for pass := 0; pass < 2 && s.totalBytes.Load() > s.maxBytes; pass++ {
		evictedAny := false
		for offset := 0; offset < cacheShardCount && s.totalBytes.Load() > s.maxBytes; offset++ {
			sh := &s.shards[(start+offset)&(cacheShardCount-1)]
			sh.mu.Lock()
			for s.totalBytes.Load() > s.maxBytes {
				elem := sh.lru.Back()
				if elem == nil {
					break
				}
				ent := elem.Value.(*entry)
				if pass == 0 && ent.key == keepKey {
					break
				}
				freed := s.removeShardLocked(sh, elem)
				s.totalBytes.Add(-freed)
				evictedAny = true
			}
			sh.mu.Unlock()
		}
		if !evictedAny {
			return
		}
	}
}

func objectRange(data []byte, offset, length int64) ([]byte, error) {
	if offset < 0 {
		offset = 0
	}
	if length > 0 && offset > math.MaxInt64-length {
		return nil, fmt.Errorf("invalid object range offset %d length %d", offset, length)
	}

	dataLen := int64(len(data))
	if offset > dataLen {
		return data[len(data):], nil
	}
	end := dataLen
	if length > 0 {
		end = offset + length
		if end > dataLen {
			end = dataLen
		}
	}
	return data[int(offset):int(end)], nil
}
