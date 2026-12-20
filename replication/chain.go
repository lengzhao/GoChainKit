package replication

import (
	"context"
	"errors"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
)

// chainCache is protected by chainSync.mu. The fallback index changes with
// the head, but published locators are immutable for encoding outside the lock.
type chainCache struct {
	locatorHead core.ID
	locator     [][]byte // immutable once published under mu, anchored at locatorHead
	head        core.ID
	ids         []core.ID
	positions   map[core.ID]int
}

// canonicalChain is the canonical chain of one head, by ledger height
// (genesis is 0, the head is height()).
type canonicalChain interface {
	height() uint64
	tip() core.ID
	at(ctx context.Context, h uint64) (core.ID, error)
	// position returns the height of id if it is on this chain.
	position(ctx context.Context, id core.ID) (uint64, bool, error)
}

// cachedChain is the in-memory canonical index (canonicalIndex).
type cachedChain struct {
	ids []core.ID
	pos map[core.ID]int
}

func (c cachedChain) tip() core.ID                                    { return c.ids[len(c.ids)-1] }
func (c cachedChain) height() uint64                                  { return uint64(len(c.ids) - 1) }
func (c cachedChain) at(_ context.Context, h uint64) (core.ID, error) { return c.ids[h], nil }
func (c cachedChain) position(_ context.Context, id core.ID) (uint64, bool, error) {
	i, ok := c.pos[id]
	return uint64(i), ok, nil
}

// indexedChain reads the ledger's persistent height index (chain.AncestorIndex)
// anchored at one head, so a cold start reads O(page) records instead of
// walking the whole chain, and a concurrent reorg never mixes two chains.
type indexedChain struct {
	index chaincap.AncestorIndex
	head  core.ID
	top   uint64
}

func (c indexedChain) tip() core.ID   { return c.head }
func (c indexedChain) height() uint64 { return c.top }
func (c indexedChain) at(ctx context.Context, h uint64) (core.ID, error) {
	return c.index.AncestorAt(ctx, c.head, h)
}
func (c indexedChain) position(ctx context.Context, id core.ID) (uint64, bool, error) {
	h, e := c.index.LedgerHeight(ctx, id)
	if onlyExpected(e, func(err error) bool { return err == core.ErrNotFound }) || e == nil && h > c.top {
		return 0, false, nil
	}
	if e != nil {
		return 0, false, e
	}
	at, e := c.at(ctx, h)
	return h, e == nil && at == id, e
}

// Independent ledger reads can straddle a reorg and eviction. Discard the
// whole page/locator only if the old tip is gone and a new head exists.
// The next sync round will build a fresh view. Other failures remain fatal.
func (p *chainSync) anchorError(ctx context.Context, tip core.ID, cause error) error {
	missing := func(err error) bool { return err == core.ErrNotFound }
	if tip == "" || !onlyExpected(cause, missing) {
		return localService(cause)
	}
	head, err := p.Ledger.Head(ctx)
	if err == nil && head != "" && head != tip {
		_, err = p.Ledger.Block(ctx, tip)
		if onlyExpected(err, missing) {
			return core.ErrConflict
		}
	}
	if pureCancellation(err) {
		return err
	}
	return localService(errors.Join(cause, err))
}

// canonical returns the canonical chain at the current head: the ledger's
// height index when it offers one, else the cached in-memory index. Callers
// hold p.mu.
func (p *chainSync) canonical(ctx context.Context) (canonicalChain, error) {
	head, e := p.Ledger.Head(ctx)
	if e != nil {
		return nil, localService(e)
	}
	if index, ok := p.Ledger.(chaincap.AncestorIndex); ok {
		top, e := index.LedgerHeight(ctx, head)
		if e == nil {
			return indexedChain{index, head, top}, nil
		}
		if !onlyExpected(e, func(err error) bool { return err == chaincap.ErrNoHeightIndex }) {
			return nil, p.anchorError(ctx, head, e)
		}
	}
	ids, e := p.chain.canonicalIndex(ctx, p.Ledger, p.Rules, head)
	if e != nil {
		return nil, p.anchorError(ctx, head, e)
	}
	if len(ids) == 0 {
		return nil, localService(fmt.Errorf("empty canonical chain"))
	}
	return cachedChain{ids, p.chain.positions}, nil
}

// canonicalIndex returns the canonical chain IDs in ascending order (genesis
// first) and keeps a cached index updated from the previous head: only blocks
// above the last common ancestor are read, so serving a peer request no longer
// walks and decodes the whole chain. Callers hold chainSync.mu and must not retain or
// modify the returned slice after releasing it. On error the cache is unchanged.
func (p *chainCache) canonicalIndex(ctx context.Context, ledger SyncLedger, rules SyncProtocol, head core.ID) ([]core.ID, error) {
	if p.ids != nil && head == p.head {
		return p.ids, nil
	}
	var path []core.ID // new canonical suffix, head first
	seen := map[core.ID]bool{}
	keep := 0
	for id := head; id != ""; {
		if i, ok := p.positions[id]; ok {
			keep = i + 1
			break
		}
		if seen[id] {
			return nil, fmt.Errorf("ancestry cycle")
		}
		seen[id] = true
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		b, e := ledger.Block(ctx, id)
		if e != nil {
			return nil, e
		}
		path = append(path, id)
		if id, e = rules.Parent(b); e != nil {
			return nil, e
		}
	}
	if p.positions == nil {
		p.positions = map[core.ID]int{}
	}
	for _, old := range p.ids[keep:] {
		delete(p.positions, old)
	}
	ids := p.ids[:keep:keep] // never overwrite a slice handed out earlier
	for j := len(path) - 1; j >= 0; j-- {
		p.positions[path[j]] = len(ids)
		ids = append(ids, path[j])
	}
	p.ids, p.head = ids, head
	return ids, nil
}

// locatorFor publishes a complete locator only after all ancestor reads succeed.
func (c *chainCache) locatorFor(ctx context.Context, chain canonicalChain) ([][]byte, error) {
	if c.locator != nil && c.locatorHead == chain.tip() {
		return c.locator, nil
	}
	locator := [][]byte{[]byte(chain.tip())}
	top := chain.height()
	for j := uint64(1); j < top; j = j*2 + 1 {
		id, err := chain.at(ctx, top-j)
		if err != nil {
			return nil, err
		}
		locator = append(locator, []byte(id))
	}
	if top > 0 {
		genesis, err := chain.at(ctx, 0)
		if err != nil {
			return nil, err
		}
		locator = append(locator, []byte(genesis))
	}
	c.locatorHead, c.locator = chain.tip(), locator
	return locator, nil
}
