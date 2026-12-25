package neighbor

import (
	"context"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
)

// ErrNotCanonical reports a reference to a verified neighbor block that the
// local view of that neighbor does not select. It is revocable: a later
// neighbor reorg can make the block canonical again (consensus.md §4), so it
// wraps chain.ErrDependency: the block waits instead of being invalid.
var ErrNotCanonical = fmt.Errorf("neighbor block is not canonical: %w", chaincap.ErrDependency)

// Reference returns the canonical block of shard at a global slot from the
// local view (cap/shard ReferenceSource). Above the local head it is
// ErrUnavailable; the caller waits or prefetches.
func (s *Sync) Reference(ctx context.Context, shard uint64, slot uint64) (core.ID, error) {
	if s.c.hub != nil {
		_, peer, e := s.chain(shard)
		if e != nil {
			return "", e
		}
		if slot < peer.Activation {
			return "", ErrUnavailable
		}
		c, e := (hubProvider{s.c.hub, shard}).Height(ctx, shard, slot-peer.Activation)
		if e != nil {
			return "", e
		}
		if len(c.IDs) != 1 {
			return "", ErrUnavailable
		}
		id := c.IDs[0]
		h, e := s.headerAtSlot(ctx, shard, slot, id)
		if e != nil {
			return "", e
		}
		return id, s.canonicalAt(shard, slot, h, "")
	}
	id, e := s.reference(shard, slot)
	if e != nil {
		return "", e
	}
	p := s.set().peers[shard]
	return id, s.confirm(ctx, shard, slot-p.Activation, id)
}

func (s *Sync) reference(shard uint64, slot uint64) (core.ID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, e := s.chain(shard)
	if e != nil {
		return "", e
	}
	if c.halted != nil {
		return "", c.halted
	}
	if slot < p.Activation {
		return "", fmt.Errorf("shard %d is not active at slot %d", shard, slot)
	}
	id, ok := c.canonical(slot - p.Activation)
	if !ok {
		return "", fmt.Errorf("%w: shard %d slot %d is above the verified head %d", ErrUnavailable, shard, slot, c.head().Height+p.Activation)
	}
	return id, nil
}

// BackReference returns the reference block id of shard holds toward shard
// to (protocol.md 双向校验), read from its verified header.
func (s *Sync) BackReference(ctx context.Context, shard, slot uint64, id core.ID, to uint64) (core.ID, error) {
	h, e := s.headerAtSlot(ctx, shard, slot, id)
	if e != nil {
		return "", e
	}
	ref, ok := h.Refs[to]
	if !ok {
		return "", fmt.Errorf("shard %d block %x references no block of shard %d", shard, []byte(id), to)
	}
	return ref, nil
}

// A recovered head can reference a block more than MaxAncestry ahead of
// a cold archive. Use local canonical waypoints while the publication gate
// holds the ledgers stable. Each fetch still verifies every parent and ID.
func (s *Sync) restoreParents(ctx context.Context, shard, slot uint64, id core.ID) error {
	_, peer, err := s.chain(shard)
	if err != nil {
		return err
	}
	if _, known := s.header(shard, id); known || slot < peer.Activation {
		return nil
	}
	height, step := slot-peer.Activation, uint64(s.c.MaxAncestry)
	p := hubProvider{s.c.hub, shard}
	for at := uint64(0); height-at > step; {
		at += step
		if err := ctx.Err(); err != nil {
			return err
		}
		c, err := p.Height(ctx, shard, at)
		if err != nil {
			return err
		}
		if len(c.IDs) != 1 {
			return ErrUnavailable
		}
		h, err := s.fetchHeader(ctx, p, shard, c.IDs[0], at)
		if err != nil {
			return err
		}
		if h.Height != at {
			return localFailure(fmt.Errorf("shard %d returned height %d for %d", shard, h.Height, at))
		}
	}
	return nil
}

// VerifyReference checks that id is the canonical block of shard at slot and,
// when prev is set, that its parent is prev (consensus.md 引用连续性, CV-18).
func (s *Sync) VerifyReference(ctx context.Context, shard uint64, slot uint64, id, prev core.ID) error {
	if s.c.hub != nil && ctx.Value(publishing{}) != nil {
		if err := s.restoreParents(ctx, shard, slot, id); err != nil {
			return err
		}
	}
	h, e := s.headerAtSlot(ctx, shard, slot, id)
	if e != nil {
		return e
	}
	if e := s.canonicalAt(shard, slot, h, prev); e != nil {
		return e
	}
	if s.c.hub != nil {
		// On restart the group checks all persisted heads together before
		// publishing any of them. Their archives can contain displaced forks.
		if ctx.Value(recovering{}) != nil {
			return nil
		}
		c, err := (hubProvider{s.c.hub, shard}).Height(ctx, shard, h.Height)
		if err != nil {
			return err
		}
		if len(c.IDs) != 1 {
			return ErrUnavailable
		}
		if c.IDs[0] != id {
			return ErrNotCanonical
		}
		return nil
	}
	return s.confirm(ctx, shard, h.Height, id)
}

func (s *Sync) canonicalAt(shard, slot uint64, h Header, prev core.ID) error {
	id := h.ID
	s.mu.Lock()
	defer s.mu.Unlock()
	c, p, _ := s.chain(shard)
	if c.halted != nil {
		return c.halted
	}
	if slot < p.Activation || h.Height != slot-p.Activation {
		return fmt.Errorf("shard %d block %x is not at slot %d", shard, id, slot)
	}
	if prev != "" && h.Parent != prev {
		return fmt.Errorf("shard %d block %x does not extend the previous reference %x: %w", shard, id, prev, chaincap.ErrDependency)
	}
	if s.c.hub != nil {
		return nil
	}
	if got, ok := c.canonical(h.Height); !ok || got != id {
		return fmt.Errorf("%w: shard %d slot %d", ErrNotCanonical, shard, slot)
	}
	return nil
}

// Finalized reports whether shard's block id has verified finality evidence.
func (s *Sync) Finalized(shard uint64, id core.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.set().chains[shard]
	if !ok || c.halted != nil || !c.finalized(id) {
		return false
	}
	return s.trustedFinal(shard, id, c.headers[id].Height)
}
