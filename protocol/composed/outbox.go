package composed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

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

// Outputs returns the complete per-direction lists block height emits given
// its receipts. Models without shardcap.Outbound emit nothing.
func (p *Protocol) Outputs(height uint64, receipts []core.Receipt) ([shardcap.Directions][]shardcap.Envelope, error) {
	l := p.cfg.Shard
	if l == nil {
		return [shardcap.Directions][]shardcap.Envelope{}, fmt.Errorf("protocol has no shard layout")
	}
	slot, e := l.Slot(height)
	if e != nil {
		return [shardcap.Directions][]shardcap.Envelope{}, e
	}
	var msgs []shardcap.Envelope
	if o, ok := p.engine.(shardcap.Outbound); ok {
		if msgs, e = o.OutboundEnvelopes(receipts); e != nil {
			return [shardcap.Directions][]shardcap.Envelope{}, fmt.Errorf("outbound: %w", e)
		}
	}
	if height == 0 && len(msgs) != 0 {
		return [shardcap.Directions][]shardcap.Envelope{}, fmt.Errorf("genesis sends no messages")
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
		links[d].Ref = []byte(id)
	}
	return links, nil
}

// finalizeLinks sets the out root of every live direction of h.
func (p *Protocol) finalizeLinks(h *Header, receipts []core.Receipt) error {
	l := p.cfg.Shard
	if l == nil {
		return nil
	}
	if len(h.Links) != shardcap.Directions {
		return fmt.Errorf("shard header needs %d links", shardcap.Directions)
	}
	outs, e := p.Outputs(h.Height, receipts)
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
func (p *Protocol) validateLinks(ctx context.Context, parent, h Header) error {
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
		if e := p.cfg.References.VerifyReference(ctx, edge.Neighbor, edge.Target, core.ID(string(link.Ref)), prev); e != nil {
			if errors.Is(e, shardcap.ErrUnavailable) {
				return fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
			}
			return fmt.Errorf("link %d reference %d@%d invalid: %w", d, edge.Neighbor, edge.Target, e)
		}
	}
	return nil
}

// validateView requires View and Timeout empty unless the rule owns them.
func (p *Protocol) validateView(h Header) error {
	if v, ok := p.rule.(ViewRule); ok && v.UsesView() {
		return nil
	}
	if h.View != 0 || len(h.Timeout) != 0 {
		return fmt.Errorf("unexpected view fields")
	}
	return nil
}
