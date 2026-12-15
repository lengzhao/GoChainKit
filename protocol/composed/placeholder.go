package composed

// S5x experiment (not part of the default protocol): deterministic
// placeholder blocks. When a slot's scheduled member does not produce, any
// node may derive the slot's placeholder from the parent alone: exact slot
// timestamp, the parent's view, no producer, no signature, no timeout
// certificate, no transactions, the fixed-delay neighbor links and the
// choice's placeholder finality state. The same parent and neighbor view
// give the same bytes and hash on every node; a placeholder carries no vote
// or signer weight. Rules must opt in to accept them.

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// IsPlaceholder reports whether e has the placeholder shape: a non-genesis
// header with no producer and no timeout certificate.
func IsPlaceholder(e Envelope) bool {
	return e.Header.Height > 0 && len(e.Header.Producer) == 0 && len(e.Header.Timeout) == 0
}

// PlaceholderChoice derives the finality field of a placeholder on parent:
// a function of the parent only (no pooled certificates, no local vote).
type PlaceholderChoice interface {
	PlaceholderFinality(ctx context.Context, parent Envelope) ([]byte, error)
}

// Producer is this node's producer identity (empty for a non-producer).
func (p *Protocol) Producer() []byte { return bytes.Clone(p.cfg.Producer) }

// Placeholder drafts the placeholder child of parent; the caller executes
// and finalizes it like any draft. It needs a ViewRule (exact timestamps)
// and a PlaceholderChoice.
func (p *Protocol) Placeholder(ctx context.Context, parent core.Block) (core.Block, error) {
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
		return nil, fmt.Errorf("placeholder: rule has no slot positions")
	}
	pc, ok := p.choice.(PlaceholderChoice)
	if !ok {
		return nil, fmt.Errorf("placeholder: choice has no placeholder finality")
	}
	b := Envelope{Header: Header{Version: 1, Binding: bytes.Clone(p.binding), Parent: []byte(parent.ID()), Height: old.Header.Height + 1}}
	if e = v.Position(ctx, old, &b.Header); e != nil {
		return nil, e
	}
	b.Header.View, b.Header.Timeout = old.Header.View, nil // never a view change
	b.Header.TransactionsRoot = p.bodyRoot(b)
	if b.Header.Links, e = p.draftLinks(ctx, &old.Header, b.Header.Height); e != nil {
		if errors.Is(e, shardcap.ErrUnavailable) {
			return nil, fmt.Errorf("%w: %v", core.ErrNoProposal, e)
		}
		return nil, e
	}
	if b.Header.Finality, e = pc.PlaceholderFinality(ctx, old); e != nil {
		return nil, e
	}
	if b.Header.Consensus, e = p.rule.Draft(ctx, old, b.Header); e != nil {
		return nil, e
	}
	return Wrap(b)
}
