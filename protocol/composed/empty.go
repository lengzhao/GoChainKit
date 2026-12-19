package composed

// Deterministic empty blocks (2026-12-16-architecture.md §2). When a slot's
// scheduled member does not produce, any node holding the parent and the
// neighbor inputs derives the slot's empty block: exact slot timestamp, the
// parent's view, no producer, signature, timeout certificate, user
// transaction or reward, the fixed-delay neighbor links and the parent's
// finality state carried over. Execution still consumes every forced input
// (neighbor credits), so balances may change. The same parent and neighbor
// view give the same bytes and ID on every node. An empty block is only a
// candidate: a normal block of the same slot is preferred by the choice.
// Rules must opt in to accept empty blocks.

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// IsEmpty reports whether e has the empty-block shape: a non-genesis header
// without producer and timeout certificate.
func IsEmpty(e Envelope) bool {
	return e.Header.Height > 0 && len(e.Header.Producer) == 0 && len(e.Header.Timeout) == 0
}

// EmptyChoice derives the finality field of an empty block on parent: a
// function of the parent alone (no pooled certificate, no local vote).
type EmptyChoice interface {
	EmptyFinality(ctx context.Context, parent Envelope) ([]byte, error)
}

// Producer is this node's producer identity (empty for a non-producer).
func (p *Protocol) Producer() []byte { return bytes.Clone(p.cfg.Producer) }

// Empty drafts the empty child of parent; the caller executes and finalizes
// it like any draft. It needs a ViewRule (exact timestamps) and an
// EmptyChoice. Missing neighbor data is core.ErrNoProposal: a missing list
// is never taken for an empty one.
func (p *Protocol) Empty(ctx context.Context, parent core.Block) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	old, e := Unwrap(parent)
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(old.Header.Binding, p.binding) {
		return nil, fmt.Errorf("invalid parent")
	}
	old.Proof = nil
	v, ok := p.rule.(ViewRule)
	if !ok {
		return nil, fmt.Errorf("empty block: rule has no slot positions")
	}
	ec, ok := p.choice.(EmptyChoice)
	if !ok {
		return nil, fmt.Errorf("empty block: choice has no empty-block finality")
	}
	b := Envelope{Header: Header{Version: p.genesis.Header.Version, Binding: bytes.Clone(p.binding), Parent: []byte(parent.ID()), Height: old.Header.Height + 1}}
	if e = v.Position(ctx, old, &b.Header); e != nil {
		return nil, e
	}
	b.Header.View, b.Header.Timeout = old.Header.View, nil // never a view change
	b.Header.TransactionsRoot = p.bodyRoot(b)
	if b.Header.NeighborRefs, e = p.draftLinks(ctx, &old.Header, b.Header.Height); e != nil {
		if errors.Is(e, shardcap.ErrUnavailable) {
			return nil, fmt.Errorf("%w: %v", core.ErrNoProposal, e)
		}
		return nil, e
	}
	if b.Header.Version != ShardHeaderVersion {
		if b.Header.Finality, e = ec.EmptyFinality(ctx, old); e != nil {
			return nil, e
		}
	}
	if b.Header.Consensus, e = p.rule.Draft(ctx, old, b.Header); e != nil {
		return nil, e
	}
	return Wrap(b)
}
