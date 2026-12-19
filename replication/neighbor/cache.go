package neighbor

import (
	"bytes"
	"sync"
)

// Verified lists are immutable once inserted. Readers take their own copy
// outside the lock; eviction only drops the cache's reference.
type listCache struct {
	mu    sync.Mutex
	items map[listKey][][]byte
	order []listKey
	size  int
}

func (c *listCache) has(k listKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.items[k]
	return ok
}
func (c *listCache) get(k listKey) ([][]byte, bool) {
	c.mu.Lock()
	items, ok := c.items[k]
	c.mu.Unlock()
	if !ok {
		return nil, false
	}
	return copyItems(items), true
}

func copyItems(items [][]byte) [][]byte {
	out := make([][]byte, len(items))
	for i, b := range items {
		out[i] = bytes.Clone(b)
	}
	return out
}
func itemSize(items [][]byte) int {
	n := 0
	for _, b := range items {
		n += len(b)
	}
	return n
}
func (s *listCache) put(k listKey, items [][]byte) {
	const limit = 16 << 20
	n := itemSize(items)
	if n > limit {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items == nil {
		s.items = make(map[listKey][][]byte)
	}
	if _, ok := s.items[k]; ok {
		return
	}
	for len(s.order) >= maxCachedLists || s.size+n > limit {
		old := s.order[0]
		s.order = s.order[1:]
		s.size -= itemSize(s.items[old])
		delete(s.items, old)
	}
	s.order = append(s.order, k)
	s.items[k] = copyItems(items)
	s.size += n
}
