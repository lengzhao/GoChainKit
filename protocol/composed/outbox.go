package composed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// outboxRoot commits the cross-shard messages a model emitted through
// receipts (protocol.md D9); models without an outbox commit nothing. Under a
// shard layout Links carry per-direction roots instead and Outbox stays empty.
func (p *Protocol) outboxRoot(receipts []core.Receipt) ([]byte, error) {
	if p.cfg.Shard != nil {
		return nil, nil
	}
	o, ok := p.engine.(shardcap.Outbox)
	if !ok {
		return nil, nil
	}
	msgs, e := o.OutboxMessages(receipts)
	if e != nil {
		return nil, fmt.Errorf("outbox: %w", e)
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	platform := o.PlatformID()
	ids := make([][]byte, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID(platform)
	}
	return shardcap.MerkleRoot(ids), nil
}

// Outbox returns the messages and their IDs committed by block b given its
// receipts, after checking them against Header.Outbox.
func (p *Protocol) Outbox(b core.Block, receipts []core.Receipt) ([]shardcap.Message, [][]byte, error) {
	v, e := Unwrap(b)
	if e != nil {
		return nil, nil, e
	}
	if p.cfg.Shard != nil {
		return nil, nil, fmt.Errorf("shard layout commits buckets, not claim messages")
	}
	o, ok := p.engine.(shardcap.Outbox)
	if !ok {
		return nil, nil, fmt.Errorf("model has no cross-shard outbox")
	}
	msgs, e := o.OutboxMessages(receipts)
	if e != nil {
		return nil, nil, e
	}
	ids := make([][]byte, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID(o.PlatformID())
	}
	if root := shardcap.MerkleRoot(ids); string(root) != string(v.Header.Outbox) {
		return nil, nil, fmt.Errorf("receipts do not match the block outbox")
	}
	return msgs, ids, nil
}

// Outputs returns the complete per-direction lists the block with header h
// emits given its receipts: first the messages it forwards, derived from its
// links like its credits, then those of its own transactions. Models without
// shardcap.Outbound send nothing of their own.
func (p *Protocol) Outputs(ctx context.Context, h Header, receipts []core.Receipt) ([shardcap.Directions][]shardcap.Envelope, error) {
	var none [shardcap.Directions][]shardcap.Envelope
	l := p.cfg.Shard
	if l == nil {
		return none, fmt.Errorf("protocol has no shard layout")
	}
	slot, e := l.Slot(h.Height)
	if e != nil {
		return none, e
	}
	var msgs []shardcap.Envelope
	if h.Height > 0 {
		in, e := p.shardBlock(ctx, h)
		if e != nil {
			return none, e
		}
		msgs = in.Forwards
	}
	if o, ok := p.engine.(shardcap.Outbound); ok {
		own, e := o.OutboundEnvelopes(receipts)
		if e != nil {
			return none, fmt.Errorf("outbound: %w", e)
		}
		if h.Height == 0 && len(own) != 0 {
			return none, fmt.Errorf("genesis sends no messages")
		}
		msgs = append(msgs, own...)
	}
	return l.Outputs(slot, msgs)
}

// Layout returns a copy of the shard layout, nil without one.
func (p *Protocol) Layout() *shardcap.Layout {
	if p.cfg.Shard == nil {
		return nil
	}
	l := *p.cfg.Shard
	l.Activation = slices.Clone(l.Activation)
	l.Genesis = slices.Clone(l.Genesis)
	return &l
}

// draftLinks builds the links of the block at height on parent (nil for
// genesis): Ref resolved per direction, Out left for finalizeLinks.
func (p *Protocol) draftLinks(ctx context.Context, parent *Header, height uint64) ([]*Link, error) {
	l := p.cfg.Shard
	if l == nil {
		return nil, nil
	}
	slot, e := l.Slot(height)
	if e != nil {
		return nil, e
	}
	links := make([]*Link, shardcap.Directions)
	for d := range shardcap.Directions {
		edge := l.Edge(slot, d)
		if edge.State == shardcap.Absent {
			continue
		}
		links[d] = &Link{}
		if edge.State != shardcap.Referencing {
			continue
		}
		if edge.Target == l.Activation[edge.Neighbor] {
			links[d].Ref = []byte(l.Genesis[edge.Neighbor])
			continue
		}
		if p.cfg.References == nil {
			return nil, fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		id, e := p.cfg.References.Reference(ctx, edge.Neighbor, edge.Target)
		if e != nil {
			return nil, fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
		}
		if len(id) != shardcap.HashSize {
			return nil, fmt.Errorf("shard %d@%d: invalid reference", edge.Neighbor, edge.Target)
		}
		// The parent may still reference a branch the neighbor replaced;
		// then this chain rolls back first (consensus.md §6.2) and nothing
		// is built on it meanwhile.
		if parent != nil && edge.Target != edge.Start && len(parent.Links) == shardcap.Directions && parent.Links[d] != nil {
			prev := core.ID(string(parent.Links[d].Ref))
			if e := p.cfg.References.VerifyReference(ctx, edge.Neighbor, edge.Target, id, prev); e != nil {
				if errors.Is(e, shardcap.ErrUnavailable) {
					return nil, fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
				}
				return nil, fmt.Errorf("shard %d@%d: %w: %v", edge.Neighbor, edge.Target, shardcap.ErrDiverged, e)
			}
		}
		// The list must be at hand too: execution consumes it.
		if _, e := p.cfg.References.List(ctx, edge.Neighbor, id); e != nil {
			return nil, fmt.Errorf("shard %d block %x list: %w", edge.Neighbor, id, e)
		}
		links[d].Ref = []byte(id)
	}
	return links, nil
}

// shardBlock derives the neighbor input of the block with header h from its
// links alone (cross-shard.md D11), so building, validating, importing and
// replaying execute the same credits: the complete list every referenced
// block sends here, validated by Layout.Inbound. Nil without a layout.
// Errors wrapping shardcap.ErrUnavailable are retryable.
func (p *Protocol) shardBlock(ctx context.Context, h Header) (*shardcap.Block, error) {
	l := p.cfg.Shard
	if l == nil {
		return nil, nil
	}
	slot, e := l.Slot(h.Height)
	if e != nil {
		return nil, e
	}
	if len(h.Links) != shardcap.Directions {
		return nil, fmt.Errorf("shard header needs %d links", shardcap.Directions)
	}
	var lists [shardcap.Directions][]shardcap.Envelope
	for d, link := range h.Links {
		edge := l.Edge(slot, d)
		// Genesis blocks send nothing; validateLinks checked the structure.
		if edge.State != shardcap.Referencing || link == nil || edge.Target == l.Activation[edge.Neighbor] {
			continue
		}
		if p.cfg.References == nil {
			return nil, fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		ref := core.ID(string(link.Ref))
		items, e := p.cfg.References.List(ctx, edge.Neighbor, ref)
		if e != nil {
			return nil, fmt.Errorf("shard %d block %x list: %w", edge.Neighbor, link.Ref, e)
		}
		for _, raw := range items {
			m, e := shardcap.DecodeEnvelope(raw)
			if e != nil {
				return nil, fmt.Errorf("shard %d block %x: %w", edge.Neighbor, link.Ref, e)
			}
			lists[d] = append(lists[d], m)
		}
	}
	// Duplicates across blocks are the model's to reject: it keeps the
	// per-message records in state, which rolls back with the chain.
	in, e := l.Inbound(slot, lists, nil)
	if e != nil {
		return nil, e
	}
	return &shardcap.Block{Layout: l, Height: h.Height, Slot: slot, Credits: in.Credits, Forwards: in.Forwards}, nil
}

// NextReady reports whether the next block on parent, read with chain, has
// every neighbor input locally and agrees with each neighbor's reference
// back to this chain: an error wrapping shardcap.ErrUnavailable means
// waiting. Members gate timeout votes on it (consensus.md §3.2: no fill
// block can replace missing data or a neighbor that has not rolled back).
func (p *Protocol) NextReady(ctx context.Context, chain core.ChainStore, parent core.Block) error {
	old, e := Unwrap(parent)
	if e != nil {
		return e
	}
	h := Header{Parent: []byte(parent.ID()), Height: old.Header.Height + 1}
	if h.Links, e = p.draftLinks(ctx, &old.Header, h.Height); e != nil || p.cfg.Shard == nil {
		return e
	}
	slot, e := p.cfg.Shard.Slot(h.Height)
	if e != nil {
		return e
	}
	for d, link := range h.Links {
		edge := p.cfg.Shard.Edge(slot, d)
		if edge.State != shardcap.Referencing || link == nil || edge.Target == p.cfg.Shard.Activation[edge.Neighbor] {
			continue
		}
		if e := p.validateBackReference(ctx, chain, h, d, edge, core.ID(string(link.Ref))); e != nil {
			return e
		}
	}
	return nil
}

// finalizeLinks sets the out root of every live direction of h.
func (p *Protocol) finalizeLinks(ctx context.Context, h *Header, receipts []core.Receipt) error {
	l := p.cfg.Shard
	if l == nil {
		return nil
	}
	if len(h.Links) != shardcap.Directions {
		return fmt.Errorf("shard header needs %d links", shardcap.Directions)
	}
	outs, e := p.Outputs(ctx, *h, receipts)
	if e != nil {
		return e
	}
	slot, _ := l.Slot(h.Height)
	for d, link := range h.Links {
		if link == nil {
			if len(outs[d]) != 0 {
				return fmt.Errorf("messages for absent direction %d", d)
			}
			continue
		}
		link.Out = shardcap.OutRoot(l.Platform, l.Shard, slot, l.Edge(slot, d).Neighbor, outs[d])
	}
	return nil
}

// validateLinks checks the link structure of h against the layout: one entry
// per direction, present exactly on live edges, Ref empty before the
// reference period and otherwise the neighbor genesis (first reference to a
// shard's activation slot) or a ReferenceSource-verified block continuing the
// parent's reference. Out roots are checked against execution in validate.
// Errors wrapping shardcap.ErrUnavailable are retryable.
func (p *Protocol) validateLinks(ctx context.Context, history core.ChainStore, parent, h Header) error {
	l := p.cfg.Shard
	if l == nil {
		if h.Links != nil {
			return fmt.Errorf("unexpected neighbor links")
		}
		return nil
	}
	if len(h.Links) != shardcap.Directions {
		return fmt.Errorf("shard header needs %d links, got %d", shardcap.Directions, len(h.Links))
	}
	slot, e := l.Slot(h.Height)
	if e != nil {
		return e
	}
	var zero [shardcap.HashSize]byte
	for d, link := range h.Links {
		edge := l.Edge(slot, d)
		if edge.State == shardcap.Absent {
			if link != nil {
				return fmt.Errorf("link %d present without a neighbor", d)
			}
			continue
		}
		if link == nil || len(link.Out) != shardcap.HashSize {
			return fmt.Errorf("link %d to shard %d missing", d, edge.Neighbor)
		}
		if edge.State == shardcap.Early {
			if len(link.Ref) != 0 {
				return fmt.Errorf("link %d references before the reference period", d)
			}
			continue
		}
		if len(link.Ref) != shardcap.HashSize || bytes.Equal(link.Ref, zero[:]) {
			return fmt.Errorf("link %d reference malformed", d)
		}
		if edge.Target == l.Activation[edge.Neighbor] {
			if string(link.Ref) != string(l.Genesis[edge.Neighbor]) {
				return fmt.Errorf("link %d must reference the genesis of shard %d", d, edge.Neighbor)
			}
			continue
		}
		// The first reference of an edge has no predecessor; every later one
		// must continue the parent's reference on the same neighbor branch.
		var prev core.ID
		if len(parent.Links) == shardcap.Directions && parent.Links[d] != nil {
			prev = core.ID(string(parent.Links[d].Ref))
		}
		if (prev == "") != (edge.Target == edge.Start) {
			return fmt.Errorf("link %d reference continuity broken", d)
		}
		if p.cfg.References == nil {
			return fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		ref := core.ID(string(link.Ref))
		if e := p.cfg.References.VerifyReference(ctx, edge.Neighbor, edge.Target, ref, prev); e != nil {
			if errors.Is(e, shardcap.ErrUnavailable) {
				return fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
			}
			return fmt.Errorf("link %d reference %d@%d invalid: %w", d, edge.Neighbor, edge.Target, e)
		}
		if e := p.validateBackReference(ctx, history, h, d, edge, ref); e != nil {
			return e
		}
	}
	return nil
}

// validateBackReference is the bidirectional check (protocol.md 双向校验):
// once the neighbor also references this shard at edge.Target, i.e. both
// slots lie in the reference period, its reference back must be the ancestor
// of h at slot edge.Target−K on h's own branch. A neighbor block built on a
// replaced branch of this shard is thereby never consumed by its descendants.
// It is a consistency check only, never evidence of finality.
func (p *Protocol) validateBackReference(ctx context.Context, history core.ChainStore, h Header, d int, edge shardcap.Edge, ref core.ID) error {
	l := p.cfg.Shard
	if edge.Target-edge.Start < l.Delay {
		return nil // the neighbor references this shard only from Start+K on
	}
	back, e := p.cfg.References.BackReference(ctx, edge.Neighbor, edge.Target, ref, l.Shard)
	if e != nil {
		if errors.Is(e, shardcap.ErrUnavailable) {
			return fmt.Errorf("shard %d@%d back reference: %w", edge.Neighbor, edge.Target, e)
		}
		return fmt.Errorf("link %d back reference %d@%d invalid: %w", d, edge.Neighbor, edge.Target, e)
	}
	// Target−K ≥ Start ≥ own activation, so the local height is defined and,
	// as K ≥ 1, strictly below h.
	want, e := ancestorAt(ctx, history, core.ID(string(h.Parent)), h.Height-1, edge.Target-l.Delay-l.Activation[l.Shard])
	if e != nil {
		return fmt.Errorf("link %d back reference: own ancestor: %w", d, e)
	}
	if back != want {
		// Either side may still roll back (consensus.md §6.2): wait.
		return fmt.Errorf("link %d: shard %d@%d references another branch of this shard at slot %d: %w", d, edge.Neighbor, edge.Target, edge.Target-l.Delay, shardcap.ErrDiverged)
	}
	return nil
}

// AncestorAt returns the ancestor at height of the block id at protocol
// height top, using the ledger's height index when it has one and parent
// links otherwise.
func AncestorAt(ctx context.Context, history core.ChainStore, id core.ID, top, height uint64) (core.ID, error) {
	return ancestorAt(ctx, history, id, top, height)
}

// ancestorAt implements AncestorAt.
func ancestorAt(ctx context.Context, history core.ChainStore, id core.ID, top, height uint64) (core.ID, error) {
	if history == nil {
		return "", fmt.Errorf("chain history required")
	}
	if index, ok := history.(chaincap.AncestorIndex); ok {
		a, e := index.AncestorAt(ctx, id, height)
		if !errors.Is(e, chaincap.ErrNoHeightIndex) {
			return a, e
		}
	}
	for ; top > height; top-- {
		b, e := history.Block(ctx, id)
		if e != nil {
			return "", e
		}
		v, e := Unwrap(b)
		if e != nil {
			return "", e
		}
		id = core.ID(string(v.Header.Parent))
	}
	return id, nil
}

// validateView requires View and Timeout empty unless the rule owns them.
func (p *Protocol) validateView(h Header) error {
	if _, ok := p.rule.(ViewRule); ok {
		return nil
	}
	if h.View != 0 || len(h.Timeout) != 0 {
		return fmt.Errorf("unexpected view fields")
	}
	return nil
}
