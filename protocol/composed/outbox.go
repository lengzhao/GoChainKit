package composed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// ParentHeaderSource reads the verified roster and reverse link for bootstrap.
type ParentHeaderSource interface {
	Header(context.Context, uint64, core.ID) (shardcap.NeighborHeader, error)
}

// Outputs returns the complete per-direction lists block height emits given
// its receipts. Models without shardcap.Outbound emit nothing.
func (p *Protocol) Outputs(height uint64, receipts []core.Receipt) ([shardcap.Directions][]shardcap.Envelope, error) {
	if p.cfg.Shard == nil {
		return [shardcap.Directions][]shardcap.Envelope{}, fmt.Errorf("protocol has no shard layout")
	}
	l, slot, e := p.layoutAt(height)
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

// Layout returns a copy of the shard layout, nil without one. Under a
// dynamic topology its activation table is the configured one; layoutAt has
// the adopted table of a slot.
func (p *Protocol) Layout() *shardcap.Layout {
	if p.cfg.Shard == nil {
		return nil
	}
	return p.cfg.Shard.Clone()
}

// layoutAt returns the layout at the global slot of local height, with the
// node's adopted activation table under a dynamic topology. Beyond the
// adopted horizon it fails with shardcap.ErrUnavailable: the block must wait
// rather than be built or judged on a topology that may miss a shard.
//
// The genesis (height 0) is fixed by the configured layout, which lists the
// shard itself and every neighbor active at its activation slot.
func (p *Protocol) layoutAt(height uint64) (*shardcap.Layout, uint64, error) {
	slot, e := p.cfg.Shard.Slot(height)
	if e != nil || height == 0 {
		return p.cfg.Shard, slot, e
	}
	l, e := shardcap.At(p.cfg.Shard, p.cfg.Topology, slot)
	return l, slot, e
}

// draftLinks builds the links of the block at height on parent (nil for
// genesis): fixed parent, left and right hashes.
func (p *Protocol) draftLinks(ctx context.Context, parent *Header, height uint64) (NeighborRefs, error) {
	if p.cfg.Shard == nil {
		return NeighborRefs{}, nil
	}
	l, slot, e := p.layoutAt(height)
	if e != nil {
		return NeighborRefs{}, e
	}
	var links NeighborRefs
	if height > 2*l.Delay && l.Start(l.Shard) > 0 && p.decisions != nil {
		reader, ok := p.choice.(shardcap.FinalizedRosterReader)
		if !ok {
			return links, fmt.Errorf("missing startup authority")
		}
		id, _, err := reader.FinalizedRoster(ctx, l.Shard, 2*l.Delay)
		if err != nil {
			return links, err
		}
		if height == 2*l.Delay+1 && (parent == nil || (Envelope{Header: *parent}).ID() != id) {
			return links, core.ErrConflict
		}
	}
	if height == 0 && slot != 0 && l.Edge(slot, shardcap.Parent).State != shardcap.Referencing {
		return links, fmt.Errorf("genesis precedes parent history")
	}
	for d := range shardcap.Directions {
		edge := l.Edge(slot, d)
		if edge.State == shardcap.Absent {
			continue
		}

		if edge.State != shardcap.Referencing {
			continue
		}
		if height == 0 && d == shardcap.Parent {
			anchor := l.ParentBlock(l.Shard)
			if len(anchor) != shardcap.HashSize || anchor == core.ID(make([]byte, shardcap.HashSize)) {
				return NeighborRefs{}, fmt.Errorf("shard %d genesis missing parent at slot %d", l.Shard, edge.Target)
			}
			if edge.Target == l.Start(edge.Neighbor) && anchor != l.Genesis(edge.Neighbor) {
				return NeighborRefs{}, fmt.Errorf("genesis parent mismatch")
			}
			copy(links[d][:], anchor)
			continue
		}
		if a, _ := l.Activation(edge.Neighbor); edge.Target == a {
			copy(links[d][:], l.Genesis(edge.Neighbor))
			continue
		}
		if p.cfg.References == nil {
			return NeighborRefs{}, fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		id, e := p.cfg.References.Reference(ctx, edge.Neighbor, edge.Target)
		if e != nil {
			return NeighborRefs{}, fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
		}
		if len(id) != shardcap.HashSize {
			return NeighborRefs{}, fmt.Errorf("shard %d@%d: invalid reference", edge.Neighbor, edge.Target)
		}
		copy(links[d][:], id)
	}
	if height > 0 {
		if _, err := p.shardBlock(ctx, Header{Height: height, NeighborRefs: links}); err != nil {
			return NeighborRefs{}, err
		}
	}
	return links, nil
}

// Only the latest input is retained. A different parent, view or producer
// may share the same input, never execution state or header fields.
type inboundCache struct {
	sync.Mutex
	refs  NeighborRefs
	block *shardcap.Block
}

func copyInput(b *shardcap.Block, l *shardcap.Layout, h Header) *shardcap.Block {
	out := *b
	out.Layout = l
	out.Inputs = slices.Clone(b.Inputs)
	out.ParentSnapshot = bytes.Clone(b.ParentSnapshot)
	out.Producer = bytes.Clone(h.Producer)
	out.View = h.View
	out.Placeholder = IsPlaceholder(Envelope{Header: h})
	return &out
}

// shardBlock derives the neighbor input of the block with header h from its
// links alone (cross-shard.md D11), so building, validating, importing and
// replaying execute the same credits: the complete list every referenced
// block sends here, validated by Layout.Inbound. Nil without a layout.
// Errors wrapping shardcap.ErrUnavailable are retryable.
func (p *Protocol) shardBlock(ctx context.Context, h Header) (*shardcap.Block, error) {
	if p.cfg.Shard == nil {
		return nil, nil
	}
	l, slot, e := p.layoutAt(h.Height)
	if e != nil {
		return nil, e
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Draft, NextReady and execution share this path. Check before even a
	// cache hit: a cached list does not attest to an installed decision.
	if err := p.checkReferences(ctx, h); err != nil {
		return nil, err
	}
	refs := h.NeighborRefs
	cache := &p.inputs
	cache.Lock()
	prev := cache.block
	hit := prev != nil && prev.Slot == slot && refs == cache.refs &&
		prev.Layout.Platform == l.Platform && prev.Layout.Shard == l.Shard &&
		prev.Layout.Delay == l.Delay && prev.Layout.PairMessages == l.PairMessages && prev.Layout.SameTopology(l)
	cache.Unlock()
	if hit && !(p.decisions != nil && l.Start(l.Shard) > 0 && h.Height == 2*l.Delay) {
		return copyInput(prev, l, h), nil
	}
	var lists [shardcap.Directions][]shardcap.Envelope
	for d, link := range h.NeighborRefs {
		edge := l.Edge(slot, d)
		// Genesis blocks send nothing; validateLinks checked the structure.
		if edge.State != shardcap.Referencing || edge.Target == l.Start(edge.Neighbor) || edge.Target < edge.Start {
			continue
		}
		if p.cfg.References == nil {
			return nil, fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		ref := core.ID(string(link[:]))
		items, e := p.cfg.References.List(ctx, edge.Neighbor, ref)
		if e != nil {
			return nil, fmt.Errorf("shard %d block %x list: %w", edge.Neighbor, link[:], e)
		}
		for _, raw := range items {
			m, e := shardcap.DecodeEnvelope(raw, l.Platform, edge.Neighbor)
			if e != nil {
				return nil, fmt.Errorf("shard %d block %x: %w", edge.Neighbor, link[:], e)
			}
			lists[d] = append(lists[d], m)
		}
	}
	in, e := l.Inbound(slot, lists, nil)
	if e != nil {
		return nil, e
	}
	// Two-shard delivery (S4): every message's destination is a neighbor of
	// its origin, which the origin enforces; forwarding comes with S6.
	if len(in.Forwards) != 0 {
		return nil, fmt.Errorf("slot %d: %d messages need forwarding, which this protocol version does not perform", slot, len(in.Forwards))
	}
	inputs, err := shardcap.PrepareMessages(in.Credits)
	if err != nil {
		return nil, err
	}
	b := &shardcap.Block{Layout: l.Clone(), Slot: slot, Inputs: inputs, ParentRef: core.ID(refs[shardcap.Parent][:])}
	if l.Start(l.Shard) > 0 && h.Height == 2*l.Delay {
		source, ok := p.cfg.References.(ParentHeaderSource)
		if !ok {
			return nil, fmt.Errorf("startup requires verified parent header: %w", shardcap.ErrUnavailable)
		}
		parent := l.Shard >> 1
		ph, err := source.Header(ctx, parent, b.ParentRef)
		if err != nil {
			return nil, err
		}
		if ph.ID != b.ParentRef || ph.Shard != parent || ph.Height != slot-l.Delay-l.Start(parent) || ph.Refs[l.Shard] != l.Genesis(l.Shard) || len(ph.Members) == 0 {
			return nil, fmt.Errorf("invalid parent startup snapshot")
		}
		if p.decisions != nil {
			reader, ok := p.choice.(shardcap.FinalizedRosterReader)
			if !ok {
				return nil, fmt.Errorf("missing startup authority")
			}
			id, ms, err := reader.FinalizedRoster(ctx, parent, ph.Height)
			if err != nil {
				return nil, err
			}
			if id != ph.ID || !bytes.Equal(ms, ph.Members) {
				return nil, fmt.Errorf("startup roster differs from installed parent: %w", core.ErrConflict)
			}
		}
		b.ParentSnapshot = bytes.Clone(ph.Members)
	}
	cache.Lock()
	cache.refs, cache.block = refs, b
	cache.Unlock()
	return copyInput(b, l, h), nil
}

// NextReady reports whether the next block on parent has every neighbor
// input locally: an error wrapping shardcap.ErrUnavailable means waiting.
// Members gate timeout votes on it (consensus.md §3.2: no fill block can
// replace missing data).
func (p *Protocol) NextReady(ctx context.Context, parent core.Block) error {
	old, e := Unwrap(parent)
	if e != nil {
		return e
	}
	if p.cfg.Shard == nil {
		return nil
	}
	height := old.Header.Height + 1
	_, e = p.draftLinks(ctx, &old.Header, height)
	return e
}

// Cache derived lists only after the block has its execution roots.
func (p *Protocol) finalizeLinks(h *Header, receipts []core.Receipt) error {
	if p.cfg.Shard == nil {
		return nil
	}
	id := Envelope{Header: *h}.ID()
	if p.outputs.has(id) {
		return nil
	}
	outs, err := p.Outputs(h.Height, receipts)
	if err != nil {
		return err
	}
	p.outputs.put(id, outs)
	return nil
}

func (p *Protocol) validateLinks(ctx context.Context, history core.ChainStore, parent, h Header) error {
	if p.cfg.Shard == nil {
		if h.NeighborRefs != (NeighborRefs{}) {
			return fmt.Errorf("unexpected neighbor links")
		}
		return nil
	}

	l, slot, e := p.layoutAt(h.Height)
	if e != nil {
		return e
	}
	var zero [shardcap.HashSize]byte
	for d, link := range h.NeighborRefs {
		edge := l.Edge(slot, d)
		if edge.State != shardcap.Referencing {
			if link != zero {
				return fmt.Errorf("unexpected reference %d", d)
			}
			continue
		}
		if link == zero {
			return fmt.Errorf("link %d reference malformed", d)
		}
		if edge.Target == l.Start(edge.Neighbor) {
			if string(link[:]) != string(l.Genesis(edge.Neighbor)) {
				return fmt.Errorf("link %d must reference the genesis of shard %d", d, edge.Neighbor)
			}
			if d != shardcap.Parent && edge.Target > 0 {
				anchor := l.ParentBlock(edge.Neighbor)
				if anchor == "" {
					return fmt.Errorf("missing child genesis parent reference")
				}
				if edge.Target < l.Delay || edge.Target-l.Delay < l.Start(l.Shard) {
					return fmt.Errorf("genesis parent slot precedes history")
				}
				want, err := ancestorAt(ctx, history, core.ID(h.Parent), h.Height-1, edge.Target-l.Delay-l.Start(l.Shard))
				if err != nil {
					return err
				}
				if anchor != want {
					return fmt.Errorf("child genesis references a different parent branch: %w", chaincap.ErrDependency)
				}
			}
			continue
		}
		// The first reference of an edge has no predecessor; every later one
		// must continue the parent's reference on the same neighbor branch.
		var prev core.ID
		if prior := parent.NeighborRefs[d]; prior != zero {
			prev = core.ID(prior[:])
		}
		if (prev == "") != l.FirstReference(d, edge) {
			return fmt.Errorf("link %d reference continuity broken", d)
		}
		if p.cfg.References == nil {
			return fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		ref := core.ID(string(link[:]))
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
	if edge.Target < l.Delay || edge.Target-l.Delay < l.Start(l.Shard) {
		return nil // This shard did not exist at the reverse target.
	}
	back, e := p.cfg.References.BackReference(ctx, edge.Neighbor, edge.Target, ref, l.Shard)
	if e != nil {
		if errors.Is(e, shardcap.ErrUnavailable) {
			return fmt.Errorf("shard %d@%d back reference: %w", edge.Neighbor, edge.Target, e)
		}
		return fmt.Errorf("link %d back reference %d@%d invalid: %w", d, edge.Neighbor, edge.Target, e)
	}
	// Target−K ≥ own activation, so the local height is defined and,
	// as K ≥ 1, strictly below h.
	want, e := ancestorAt(ctx, history, core.ID(string(h.Parent)), h.Height-1, edge.Target-l.Delay-l.Start(l.Shard))
	if e != nil {
		return fmt.Errorf("link %d back reference: own ancestor: %w", d, e)
	}
	if back != want {
		return fmt.Errorf("link %d: shard %d@%d references another branch of this shard at slot %d: %w", d, edge.Neighbor, edge.Target, edge.Target-l.Delay, chaincap.ErrDependency)
	}
	return nil
}

// ancestorAt returns the ancestor at height of the block id at top, using the
// ledger's height index when it has one and parent links otherwise.
func ancestorAt(ctx context.Context, history core.ChainStore, id core.ID, top, height uint64) (core.ID, error) {
	if history == nil {
		return "", fmt.Errorf("chain history required")
	}
	if index, ok := history.(chaincap.AncestorIndex); ok {
		a, e := index.AncestorAt(ctx, id, height)
		// Do not hide a joined storage failure by falling back to a walk.
		if e != chaincap.ErrNoHeightIndex {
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

// IsBlockReceipt delegates recognition of non-transaction execution records to the model.
func (p *Protocol) IsBlockReceipt(r core.Receipt) bool {
	model, ok := p.engine.(interface{ IsBlockReceipt(core.Receipt) bool })
	return p.cfg.Shard != nil && ok && model.IsBlockReceipt(r)
}
