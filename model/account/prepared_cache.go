package account

import "sync"

// A single engine has an immutable chain binding and configuration. The
// exact canonical bytes include the signature. Never store admission state.
const (
	preparedEntries = 16384
	preparedBytes   = 16 << 20
)

type preparedCache struct {
	mu     sync.Mutex
	byWire map[string]*transaction
	fifo   []string
	bytes  int
}

func newPreparedCache() *preparedCache { return &preparedCache{byWire: make(map[string]*transaction)} }
func (c *preparedCache) get(data []byte) *transaction {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byWire[string(data)]
}
func (c *preparedCache) add(p *transaction) {
	if len(p.encoded) > preparedBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byWire[string(p.encoded)] != nil {
		return
	}
	for len(c.fifo) >= preparedEntries || c.bytes+len(p.encoded) > preparedBytes {
		key := c.fifo[0]
		delete(c.byWire, key)
		c.bytes -= len(key)
		c.fifo[0] = ""
		c.fifo = c.fifo[1:]
	}
	key := string(p.encoded)
	c.byWire[key] = p
	c.fifo = append(c.fifo, key)
	c.bytes += len(key)
}
