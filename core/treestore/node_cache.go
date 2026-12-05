package treestore

import (
	"container/list"
	"sync"
	"sync/atomic"
)

// nodeCacheEntries bounds the decoded nodes kept, by their total entries
// (a few hundred bytes each).
const (
	nodeCacheEntries = 200_000
	nodeCacheShards  = 64

	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

// nodeCache is a 64-way lock-striped least-recently-used cache of decoded tree
// nodes. A node is named by its content, so a cached node never goes stale; it
// is shared by readers and never changed (readNode copies it for writers).
type nodeCache struct {
	max         int
	shardTarget int
	totalUsed   atomic.Int64
	evictCursor atomic.Uint64
	shards      [nodeCacheShards]nodeCacheShard
}

type nodeCacheShard struct {
	mu    sync.Mutex
	used  int
	order *list.List
	items map[string]*list.Element
	_     [24]byte // pad to avoid false sharing between adjacent shard mutexes
}

type cachedNode struct {
	id   string
	node Node
	cost int
}

func newNodeCache(maxEntries int) *nodeCache {
	if maxEntries < 0 {
		maxEntries = 0
	}
	target := maxEntries / nodeCacheShards
	if target < 1 && maxEntries > 0 {
		target = 1
	}
	c := &nodeCache{
		max:         maxEntries,
		shardTarget: target,
	}
	for i := range c.shards {
		c.shards[i].order = list.New()
		c.shards[i].items = make(map[string]*list.Element)
	}
	return c
}

func nodeCacheShardIndex(key string) int {
	h := fnvOffset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= fnvPrime64
	}
	return int(h & (nodeCacheShards - 1))
}

func (c *nodeCache) usedEntries() int {
	return int(c.totalUsed.Load())
}

func (c *nodeCache) contains(id string) bool {
	if c == nil {
		return false
	}
	sh := &c.shards[nodeCacheShardIndex(id)]
	sh.mu.Lock()
	_, ok := sh.items[id]
	sh.mu.Unlock()
	return ok
}

func (c *nodeCache) get(id string) (Node, bool) {
	sh := &c.shards[nodeCacheShardIndex(id)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	element, ok := sh.items[id]
	if !ok {
		return Node{}, false
	}
	sh.order.MoveToFront(element)
	return element.Value.(*cachedNode).node, true
}

func (c *nodeCache) add(id string, node Node) {
	cost := node.cacheCost()
	if cost > c.max {
		return
	}
	sh := &c.shards[nodeCacheShardIndex(id)]
	sh.mu.Lock()
	if _, ok := sh.items[id]; ok {
		sh.mu.Unlock()
		return
	}
	sh.items[id] = sh.order.PushFront(&cachedNode{id: id, node: node, cost: cost})
	sh.used += cost
	total := c.totalUsed.Add(int64(cost))
	for total > int64(c.max) && sh.used > c.shardTarget {
		oldest := sh.order.Back()
		if oldest == nil {
			break
		}
		evicted := oldest.Value.(*cachedNode)
		if evicted.id == id {
			break
		}
		sh.order.Remove(oldest)
		delete(sh.items, evicted.id)
		sh.used -= evicted.cost
		total = c.totalUsed.Add(-int64(evicted.cost))
	}
	sh.mu.Unlock()

	if total > int64(c.max) {
		c.evictAcrossShards(id)
	}
}

func (c *nodeCache) evictAcrossShards(keepID string) {
	start := int(c.evictCursor.Add(1)) & (nodeCacheShards - 1)
	for pass := 0; pass < 2 && c.totalUsed.Load() > int64(c.max); pass++ {
		evictedAny := false
		for offset := 0; offset < nodeCacheShards && c.totalUsed.Load() > int64(c.max); offset++ {
			sh := &c.shards[(start+offset)&(nodeCacheShards-1)]
			sh.mu.Lock()
			for c.totalUsed.Load() > int64(c.max) {
				oldest := sh.order.Back()
				if oldest == nil {
					break
				}
				evicted := oldest.Value.(*cachedNode)
				if pass == 0 && evicted.id == keepID {
					break
				}
				sh.order.Remove(oldest)
				delete(sh.items, evicted.id)
				sh.used -= evicted.cost
				c.totalUsed.Add(-int64(evicted.cost))
				evictedAny = true
			}
			sh.mu.Unlock()
		}
		if !evictedAny {
			return
		}
	}
}
