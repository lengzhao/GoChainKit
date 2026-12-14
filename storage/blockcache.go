package storage

import (
	"sync"

	"github.com/lengzhao/GoChainKit/core"
)

// blockCacheSize keeps the recent canonical heads and their competitors.
const blockCacheSize = 16

// blockCache keeps recently decoded blocks. Block(head) is read by every
// mempool admission and every sync round; decoding a 2,000-transaction block
// each time made those paths O(block size) per call (shard 04). Blocks are
// immutable per ID, and Block still reads the stored bytes first, so a deleted
// block is never served; the stored length guards against a body that has
// since been pruned or restored. Nil-safe: a zero KVStore does not cache.
type blockCache struct {
	mu   sync.Mutex
	m    map[core.ID]cachedBlock
	ring []core.ID
	next int
}
type cachedBlock struct {
	size  int
	block core.Block
}

func newBlockCache() *blockCache {
	return &blockCache{m: make(map[core.ID]cachedBlock, blockCacheSize), ring: make([]core.ID, blockCacheSize)}
}

func (c *blockCache) get(id core.ID, size int) core.Block {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.m[id]; ok && v.size == size {
		return v.block
	}
	return nil
}

func (c *blockCache) put(id core.ID, size int, b core.Block) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.m[id]; ok {
		c.m[id] = cachedBlock{size, b}
		return
	}
	if old := c.ring[c.next]; old != "" {
		delete(c.m, old)
	}
	c.ring[c.next] = id
	c.next = (c.next + 1) % blockCacheSize
	c.m[id] = cachedBlock{size, b}
}
