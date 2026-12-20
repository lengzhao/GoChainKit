// Package height resolves a height against a fixed ancestry, never a moving head.
package height

import (
	"context"
	"errors"
	"fmt"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	querycap "github.com/lengzhao/GoChainKit/cap/query"
	"github.com/lengzhao/GoChainKit/core"
)

type Protocol interface {
	core.ProtocolBound
	Parent(core.Block) (core.ID, error)
	BlockHeight(core.Block) (uint64, error)
}
type Ledger interface {
	core.ProtocolBound
	core.BlockReader
	core.LedgerBound
}
type Config struct {
	MaxDepth int `json:"maxDepth"`
}
type Deps struct {
	Protocol Protocol `json:"protocol"`
	Ledger   Ledger   `json:"ledger"`
}
type Index struct {
	d   Deps
	max int
}

func New(c Config, d Deps) (*Index, error) {
	if d.Protocol == nil || d.Ledger == nil || d.Ledger.LedgerID() == nil {
		return nil, fmt.Errorf("height: protocol and ledger required")
	}
	if e := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger); e != nil {
		return nil, e
	}
	if c.MaxDepth == 0 {
		c.MaxDepth = 100000
	}
	if c.MaxDepth < 1 {
		return nil, fmt.Errorf("height: positive depth required")
	}
	return &Index{d, c.MaxDepth}, nil
}
func (i *Index) Protocol() core.ProtocolDescriptor { return i.d.Protocol.Protocol() }
func (i *Index) LedgerID() *core.LedgerIdentity    { return i.d.Ledger.LedgerID() }

// AtHeight returns the ancestor of anchor at a protocol height. The answer is
// fixed by anchor: it never depends on the current head. With a ledger that
// offers chain.AncestorIndex the ancestor is read from its persistent height
// index (O(1) for a canonical anchor, O(distance to the canonical chain) for a
// side anchor); otherwise parent links are walked from anchor. MaxDepth bounds
// the distance in both cases, so results and errors do not depend on the path.
func (i *Index) AtHeight(ctx context.Context, anchor core.ID, height uint64) (core.Block, error) {
	if anchor == "" {
		return nil, core.ErrNotFound
	}
	if index, ok := i.d.Ledger.(chaincap.AncestorIndex); ok {
		b, e := i.indexed(ctx, index, anchor, height)
		if !errors.Is(e, chaincap.ErrNoHeightIndex) {
			return b, e
		}
	}
	return i.walk(ctx, anchor, height)
}

func (i *Index) block(ctx context.Context, id core.ID) (core.Block, uint64, error) {
	b, e := i.d.Ledger.Block(ctx, id)
	if e != nil {
		return nil, 0, e
	}
	if b == nil || b.ID() != id {
		return nil, 0, fmt.Errorf("height: identity mismatch")
	}
	h, e := i.d.Protocol.BlockHeight(b)
	return b, h, e
}

// indexed maps the protocol height to a ledger height through the anchor
// (both count parent links) and reads the ancestor from the ledger index.
func (i *Index) indexed(ctx context.Context, index chaincap.AncestorIndex, anchor core.ID, height uint64) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	b, h, e := i.block(ctx, anchor)
	if e != nil {
		return nil, e
	}
	if h == height {
		return b, nil
	}
	if h < height {
		return nil, core.ErrNotFound
	}
	depth := h - height
	if depth >= uint64(i.max) {
		return nil, core.ErrFull
	}
	lh, e := index.LedgerHeight(ctx, anchor)
	if e != nil {
		return nil, e
	}
	if depth > lh {
		return nil, core.ErrNotFound
	}
	id, e := index.AncestorAt(ctx, anchor, lh-depth)
	if e != nil {
		return nil, e
	}
	out, got, e := i.block(ctx, id)
	if e != nil {
		return nil, e
	}
	if got != height {
		return nil, fmt.Errorf("height: discontinuous ancestry")
	}
	return out, nil
}

func (i *Index) walk(ctx context.Context, anchor core.ID, height uint64) (core.Block, error) {
	seen := map[core.ID]bool{}
	var previous uint64
	for depth := 0; depth < i.max; depth++ {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		if seen[anchor] {
			return nil, fmt.Errorf("height: ancestry cycle")
		}
		seen[anchor] = true
		b, e := i.d.Ledger.Block(ctx, anchor)
		if e != nil {
			return nil, e
		}
		if b == nil || b.ID() != anchor {
			return nil, fmt.Errorf("height: identity mismatch")
		}
		h, e := i.d.Protocol.BlockHeight(b)
		if e != nil {
			return nil, e
		}
		if depth > 0 && (h >= previous || previous-h != 1) {
			return nil, fmt.Errorf("height: discontinuous ancestry")
		}
		if h == height {
			return b, nil
		}
		if h < height {
			return nil, core.ErrNotFound
		}
		previous = h
		anchor, e = i.d.Protocol.Parent(b)
		if e != nil {
			return nil, e
		}
		if anchor == "" {
			return nil, core.ErrNotFound
		}
	}
	return nil, core.ErrFull
}

var _ querycap.HeightIndex = (*Index)(nil)
