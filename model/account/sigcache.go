package account

import (
	"crypto/sha256"
	"sync"
)

// sigCacheSize bounds the verified-signature cache: a few full pools (4 × 4000
// transactions per block at 1,000 TPS) plus imported blocks.
const sigCacheSize = 1 << 16

// sigCache remembers signatures that verified. A transaction is checked when
// it enters the pool, when the builder validates, encodes and executes it,
// and when every peer decodes and executes the block; without the cache each
// pass repeats the ed25519 verification, the dominant CPU cost at 1,000 TPS
// (shard 04). Only successes are stored, keyed by a hash of everything the
// verification reads, so a hit is exactly a repeated successful verification.
type sigCache struct {
	mu   sync.Mutex
	set  map[[32]byte]struct{}
	ring [][32]byte // FIFO eviction
	next int
}

func newSigCache() *sigCache {
	return &sigCache{set: make(map[[32]byte]struct{}, sigCacheSize), ring: make([][32]byte, sigCacheSize)}
}

func sigKey(chain, domain string, key, payload, signature []byte) [32]byte {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(chain), []byte(domain), key, signature} {
		var n [4]byte
		n[0], n[1], n[2], n[3] = byte(len(part)>>24), byte(len(part)>>16), byte(len(part)>>8), byte(len(part))
		h.Write(n[:])
		h.Write(part)
	}
	h.Write(payload)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func (c *sigCache) has(k [32]byte) bool {
	c.mu.Lock()
	_, ok := c.set[k]
	c.mu.Unlock()
	return ok
}

func (c *sigCache) add(k [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.set[k]; ok {
		return
	}
	if old := c.ring[c.next]; len(c.set) >= sigCacheSize {
		delete(c.set, old)
	}
	c.ring[c.next] = k
	c.next = (c.next + 1) % sigCacheSize
	c.set[k] = struct{}{}
}
