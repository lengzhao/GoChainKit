package composed

import (
	"bytes"
	"sync"

	shard "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// BlockOutput is derived from one block's ordered receipts. Direction buckets
// are immutable once published. Only callers that already have the block from
// the ledger can request a cached result.
type BlockOutput [shard.Directions][][]byte
type outputCache struct {
	mu      sync.RWMutex
	entries map[core.ID]BlockOutput
	order   []core.ID
	size    int
}

func (o BlockOutput) size() int {
	n := 0
	for _, list := range o {
		for _, raw := range list {
			n += len(raw)
		}
	}
	return n
}
func (c *outputCache) put(id core.ID, msgs [shard.Directions][]shard.Envelope) BlockOutput {
	var out BlockOutput
	for d, list := range msgs {
		for _, m := range list {
			out[d] = append(out[d], m.Encode())
		}
	}
	c.publish(id, out)
	return out
}
func (c *outputCache) has(id core.ID) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.entries[id]
	return ok
}
func (c *outputCache) publish(id core.ID, out BlockOutput) {
	const limit = 16 << 20
	n := out.size()
	if n > limit || id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[core.ID]BlockOutput)
	}
	if _, ok := c.entries[id]; ok {
		return
	}
	for len(c.order) >= 256 || c.size+n > limit {
		first := c.order[0]
		c.size -= c.entries[first].size()
		delete(c.entries, first)
		c.order = c.order[1:]
	}
	c.order = append(c.order, id)
	c.entries[id] = out
	c.size += n
}

func (c *outputCache) get(id core.ID, d int) ([][]byte, bool) {
	c.mu.RLock()
	v, ok := c.entries[id]
	c.mu.RUnlock()
	if !ok {
		return nil, false
	}
	return v.copyList(d), true
}
func (v BlockOutput) copyList(d int) [][]byte {
	items := make([][]byte, len(v[d]))
	for i, b := range v[d] {
		items[i] = bytes.Clone(b)
	}
	return items
}

// CachedOutput serves a direction of a locally executed block by hash.
// The caller checks ledger membership and that the edge is live.
func (p *Protocol) CachedOutput(id core.ID, hop uint64) ([][]byte, bool) {
	if p.cfg.Shard != nil {
		for d := range shard.Directions {
			if n, ok := shard.Neighbor(p.cfg.Shard.Shard, d); ok && n == hop {
				return p.outputs.get(id, d)
			}
		}
	}
	return nil, false
}
