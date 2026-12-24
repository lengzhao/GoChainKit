package composed

// Deterministic placeholder blocks (2026-12-16-architecture.md §2). When a slot's
// scheduled member does not produce, any node holding the parent and the
// neighbor inputs derives the slot's placeholder block: exact slot timestamp, the
// parent's view, no producer, signature, timeout certificate, user
// transaction or reward, the fixed-delay neighbor links and the parent's
// finality state carried over. Execution still consumes every forced input
// (neighbor credits), so balances may change. The same parent and neighbor
// view give the same bytes and ID on every node. A placeholder block is only a
// candidate: a normal block of the same slot is preferred by the choice.
// Rules must opt in to accept placeholder blocks.

import (
	"bytes"
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
)

// IsPlaceholder reports whether e has the placeholder block shape: a non-genesis header
// without producer and timeout certificate.
func IsPlaceholder(e Envelope) bool {
	return e.Header.Height > 0 && len(e.Header.Producer) == 0 && len(e.Header.Timeout) == 0
}

// PlaceholderChoice derives the finality field of a placeholder block on parent: a
// function of the parent alone (no pooled certificate, no local vote).
type PlaceholderChoice interface {
	PlaceholderFinality(ctx context.Context, parent Envelope) ([]byte, error)
}

// Producer is this node's producer identity (empty for a non-producer).
func (p *Protocol) Producer() []byte { return bytes.Clone(p.cfg.Producer) }

// Placeholder drafts the placeholder child of parent; the caller executes and finalizes
// it like any draft. It needs a ViewRule (exact timestamps) and an
// PlaceholderChoice. Missing neighbor data is core.ErrNoProposal: a missing list
// is never taken for an empty one.
func (p *Protocol) Placeholder(ctx context.Context, parent core.Block) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	old, b, e := p.nextBlock(parent)
	if e != nil {
		return nil, e
	}
	v, ok := p.rule.(ViewRule)
	if !ok {
		return nil, fmt.Errorf("placeholder block: rule has no slot positions")
	}
	ec, ok := p.choice.(PlaceholderChoice)
	if !ok {
		return nil, fmt.Errorf("placeholder block: choice has no placeholder block finality")
	}
	if e = v.Position(ctx, old, &b.Header); e != nil {
		return nil, e
	}
	b.Header.View, b.Header.Timeout = old.Header.View, nil // never a view change
	if e = p.draftBody(ctx, &old.Header, &b); e != nil {
		return nil, e
	}
	if b.Header.Type != ShardBlockType {
		if b.Header.Finality, e = ec.PlaceholderFinality(ctx, old); e != nil {
			return nil, e
		}
	}
	if b.Header.Consensus, e = p.draftConsensus(ctx, old, b.Header); e != nil {
		return nil, e
	}
	return Wrap(b)
}
