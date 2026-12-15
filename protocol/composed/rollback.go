package composed

import (
	"context"
	"fmt"
	"math"
	"slices"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// Linked rollback (consensus.md §5.1, §6.2; protocol.md 联动回滚示例).
//
// References of one chain follow a single branch of each neighbor (引用连续
// 性), so when the head still references a canonical block of neighbor X,
// every ancestor does too. Otherwise X replaced its branch from some local
// height a of X, i.e. global slot r, and blocks of this shard from slot r+K
// on are the first that can reference the replaced branch. Stale starts
// there and compares reference hashes upward; no reverse index is kept.

// Stale implements shardcap.Revalidator.
func (p *Protocol) Stale(ctx context.Context, chain core.ChainStore, head core.ID) (core.ID, error) {
	l := p.cfg.Shard
	if l == nil {
		return "", nil
	}
	v, e := p.storedEnvelope(ctx, chain, head)
	if e != nil {
		return "", e
	}
	lowest := uint64(math.MaxUint64)
	forked, e := p.forkedLinks(ctx, v.Header)
	if e != nil {
		return "", e
	}
	for _, f := range forked {
		// The edge's first reference is at Start+K; an earlier change can
		// only be reached through it.
		first := max(f.slot, f.edge.Start) + l.Delay
		lowest = min(lowest, first-l.Activation[l.Shard])
	}
	if lowest == math.MaxUint64 {
		return "", nil
	}
	for h := lowest; h <= v.Header.Height; h++ {
		id, e := ancestorAt(ctx, chain, head, v.Header.Height, h)
		if e != nil {
			return "", e
		}
		b, e := p.storedEnvelope(ctx, chain, id)
		if e != nil {
			return "", e
		}
		if forked, e := p.forkedLinks(ctx, b.Header); e != nil || len(forked) != 0 {
			return id, e
		}
	}
	return "", fmt.Errorf("head %x references a replaced neighbor branch that no ancestor from height %d references", []byte(head), lowest)
}

type forkedLink struct {
	edge shardcap.Edge
	slot uint64 // global slot of the neighbor's first replaced block
}

// forkedLinks lists the references of h that left their neighbor's
// canonical chain.
func (p *Protocol) forkedLinks(ctx context.Context, h Header) ([]forkedLink, error) {
	l := p.cfg.Shard
	slot, e := l.Slot(h.Height)
	if e != nil {
		return nil, e
	}
	var out []forkedLink
	for d, link := range h.Links {
		edge := l.Edge(slot, d)
		if edge.State != shardcap.Referencing || link == nil || edge.Target == l.Activation[edge.Neighbor] {
			continue // genesis references never change
		}
		if p.cfg.References == nil {
			return nil, fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		r, forked, e := p.cfg.References.Fork(ctx, edge.Neighbor, core.ID(string(link.Ref)))
		if e != nil {
			return nil, fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
		}
		if forked {
			out = append(out, forkedLink{edge, r})
		}
	}
	return out, nil
}

// Settled implements shardcap.Revalidator: every neighbor reference of b
// must be finalized in its shard before members vote for b (§5.1). By
// reference continuity this covers b's whole dependency closure.
func (p *Protocol) Settled(ctx context.Context, b core.Block) error {
	l := p.cfg.Shard
	if l == nil {
		return nil
	}
	v, e := Unwrap(b)
	if e != nil {
		return e
	}
	slot, e := l.Slot(v.Header.Height)
	if e != nil {
		return e
	}
	for d, link := range v.Header.Links {
		edge := l.Edge(slot, d)
		if edge.State != shardcap.Referencing || link == nil || edge.Target == l.Activation[edge.Neighbor] {
			continue
		}
		if p.cfg.References == nil {
			return fmt.Errorf("shard %d@%d: %w: no reference source", edge.Neighbor, edge.Target, shardcap.ErrUnavailable)
		}
		ok, e := p.cfg.References.Finalized(ctx, edge.Neighbor, core.ID(string(link.Ref)))
		if e != nil {
			return fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
		}
		if !ok {
			return fmt.Errorf("shard %d@%d: %w: reference %x not finalized", edge.Neighbor, edge.Target, shardcap.ErrUnavailable, link.Ref)
		}
	}
	return nil
}

// Supported is the S5x experiment's vote gating: every neighbor reference of
// b must carry at least need distinct signers in its own shard (the block
// and its canonical descendants), instead of being finalized.
func (p *Protocol) Supported(ctx context.Context, b core.Block, need int) error {
	return p.SupportedExcept(ctx, b, need)
}

// SupportedExcept is Supported over the references to every neighbor but
// skip (S5.5: a non-root producer checks only its children, never waits on
// its parent, so support flows strictly upward).
func (p *Protocol) SupportedExcept(ctx context.Context, b core.Block, need int, skip ...uint32) error {
	l := p.cfg.Shard
	if l == nil {
		return nil
	}
	src, ok := p.cfg.References.(interface {
		Supported(ctx context.Context, shard uint32, id core.ID, need int) (bool, error)
	})
	if !ok {
		return fmt.Errorf("%w: reference source reports no signer support", shardcap.ErrUnavailable)
	}
	v, e := Unwrap(b)
	if e != nil {
		return e
	}
	slot, e := l.Slot(v.Header.Height)
	if e != nil {
		return e
	}
	for d, link := range v.Header.Links {
		edge := l.Edge(slot, d)
		if edge.State != shardcap.Referencing || link == nil || edge.Target == l.Activation[edge.Neighbor] || slices.Contains(skip, edge.Neighbor) {
			continue
		}
		ok, e := src.Supported(ctx, edge.Neighbor, core.ID(string(link.Ref)), need)
		if e != nil {
			return fmt.Errorf("shard %d@%d: %w", edge.Neighbor, edge.Target, e)
		}
		if !ok {
			return fmt.Errorf("shard %d@%d: %w: reference %x lacks %d signers", edge.Neighbor, edge.Target, shardcap.ErrUnavailable, link.Ref, need)
		}
	}
	return nil
}

func (p *Protocol) storedEnvelope(ctx context.Context, chain core.ChainStore, id core.ID) (Envelope, error) {
	b, e := chain.Block(ctx, id)
	if e != nil {
		return Envelope{}, e
	}
	return Unwrap(b)
}

var _ shardcap.Revalidator = (*Protocol)(nil)
