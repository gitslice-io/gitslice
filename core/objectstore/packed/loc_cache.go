package packed

import (
	"container/list"
	"sync"
	"sync/atomic"
)

const (
	// DefaultLocCacheSize is the default entry capacity of the 64-way
	// lock-striped packed object location cache.
	DefaultLocCacheSize = 524288
	locCacheShards      = 64

	locFNVOffset64 uint64 = 14695981039346656037
	locFNVPrime64  uint64 = 1099511628211
)

type cachedLoc struct {
	packed      bool
	speculative bool
	loc         Location
}

// locCache is a 64-way lock-striped LRU cache mapping packable object keys to
// their pack byte ranges (or confirmed/speculative loose status).
type locCache struct {
	max         int
	shardTarget int
	totalCount  atomic.Int64
	evictCursor atomic.Uint64
	shards      [locCacheShards]locCacheShard
}

type locCacheShard struct {
	mu    sync.Mutex
	count int
	order *list.List
	items map[string]*list.Element
	_     [24]byte // pad to avoid false sharing between adjacent shard mutexes
}

type locCacheEntry struct {
	key string
	val cachedLoc
}

func newLocCache(capacity int) *locCache {
	if capacity <= 0 {
		return nil
	}
	target := capacity / locCacheShards
	if target < 1 {
		target = 1
	}
	c := &locCache{
		max:         capacity,
		shardTarget: target,
	}
	for i := range c.shards {
		c.shards[i].order = list.New()
		c.shards[i].items = make(map[string]*list.Element)
	}
	return c
}

func locCacheShardIndex(key string) int {
	h := locFNVOffset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= locFNVPrime64
	}
	return int(h & (locCacheShards - 1))
}

func internCodec(codec string) string {
	switch codec {
	case CodecZstd:
		return CodecZstd
	case CodecRaw:
		return CodecRaw
	default:
		return codec
	}
}

func (c *locCache) len() int {
	if c == nil {
		return 0
	}
	return int(c.totalCount.Load())
}

func (c *locCache) get(key string) (cachedLoc, bool) {
	if c == nil {
		return cachedLoc{}, false
	}
	sh := &c.shards[locCacheShardIndex(key)]
	sh.mu.Lock()
	elem, ok := sh.items[key]
	if !ok {
		sh.mu.Unlock()
		return cachedLoc{}, false
	}
	sh.order.MoveToFront(elem)
	val := elem.Value.(*locCacheEntry).val
	sh.mu.Unlock()
	return val, true
}

func (c *locCache) contains(key string) bool {
	if c == nil {
		return false
	}
	sh := &c.shards[locCacheShardIndex(key)]
	sh.mu.Lock()
	_, ok := sh.items[key]
	sh.mu.Unlock()
	return ok
}

func (c *locCache) add(key string, val cachedLoc) {
	if c == nil {
		return
	}
	if val.packed {
		val.loc.Codec = internCodec(val.loc.Codec)
	}
	sh := &c.shards[locCacheShardIndex(key)]
	sh.mu.Lock()
	if elem, ok := sh.items[key]; ok {
		elem.Value.(*locCacheEntry).val = val
		sh.order.MoveToFront(elem)
		sh.mu.Unlock()
		return
	}
	sh.items[key] = sh.order.PushFront(&locCacheEntry{key: key, val: val})
	sh.count++
	total := c.totalCount.Add(1)
	for total > int64(c.max) && sh.count > c.shardTarget {
		oldest := sh.order.Back()
		if oldest == nil {
			break
		}
		ent := oldest.Value.(*locCacheEntry)
		if ent.key == key {
			break
		}
		sh.order.Remove(oldest)
		delete(sh.items, ent.key)
		sh.count--
		total = c.totalCount.Add(-1)
	}
	sh.mu.Unlock()

	if total > int64(c.max) {
		c.evictAcrossShards(key)
	}
}

// addIfAbsent inserts key -> val only when key is not already cached. Used by
// speculative PrefetchLocations misses so a concurrent PutPack or Lookup that
// populated a confirmed packed location is never downgraded.
func (c *locCache) addIfAbsent(key string, val cachedLoc) {
	if c == nil {
		return
	}
	if val.packed {
		val.loc.Codec = internCodec(val.loc.Codec)
	}
	sh := &c.shards[locCacheShardIndex(key)]
	sh.mu.Lock()
	if _, ok := sh.items[key]; ok {
		sh.mu.Unlock()
		return
	}
	sh.items[key] = sh.order.PushFront(&locCacheEntry{key: key, val: val})
	sh.count++
	total := c.totalCount.Add(1)
	for total > int64(c.max) && sh.count > c.shardTarget {
		oldest := sh.order.Back()
		if oldest == nil {
			break
		}
		ent := oldest.Value.(*locCacheEntry)
		if ent.key == key {
			break
		}
		sh.order.Remove(oldest)
		delete(sh.items, ent.key)
		sh.count--
		total = c.totalCount.Add(-1)
	}
	sh.mu.Unlock()

	if total > int64(c.max) {
		c.evictAcrossShards(key)
	}
}

func (c *locCache) remove(key string) {
	if c == nil {
		return
	}
	sh := &c.shards[locCacheShardIndex(key)]
	sh.mu.Lock()
	if elem, ok := sh.items[key]; ok {
		sh.order.Remove(elem)
		delete(sh.items, key)
		sh.count--
		sh.mu.Unlock()
		c.totalCount.Add(-1)
		return
	}
	sh.mu.Unlock()
}

func (c *locCache) evictAcrossShards(keepKey string) {
	start := int(c.evictCursor.Add(1)) & (locCacheShards - 1)
	for pass := 0; pass < 2 && c.totalCount.Load() > int64(c.max); pass++ {
		evictedAny := false
		for offset := 0; offset < locCacheShards && c.totalCount.Load() > int64(c.max); offset++ {
			sh := &c.shards[(start+offset)&(locCacheShards-1)]
			sh.mu.Lock()
			for c.totalCount.Load() > int64(c.max) {
				oldest := sh.order.Back()
				if oldest == nil {
					break
				}
				ent := oldest.Value.(*locCacheEntry)
				if pass == 0 && ent.key == keepKey {
					break
				}
				sh.order.Remove(oldest)
				delete(sh.items, ent.key)
				sh.count--
				c.totalCount.Add(-1)
				evictedAny = true
			}
			sh.mu.Unlock()
		}
		if !evictedAny {
			return
		}
	}
}
