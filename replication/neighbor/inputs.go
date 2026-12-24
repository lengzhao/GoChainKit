package neighbor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lengzhao/GoChainKit/core"
)

// Input is one neighbor's contribution to a slot: the referenced block and
// the verified complete list it sends to Self.
type Input struct {
	Shard uint64
	Slot  uint64 // global slot of Block
	Block core.ID
	Items [][]byte
}

// refSlot is the global slot the block of Self at slot references on p, false
// while the edge is not yet referencing.
func (s *Sync) refSlot(p Peer, slot uint64) (uint64, bool) {
	start := max(p.Activation, s.c.SelfActivation)
	if slot < start || slot-start < s.c.Delay {
		return 0, false
	}
	return slot - s.c.Delay, true
}

// Inputs returns, by ascending neighbor ID, the referenced blocks and their
// verified lists for a block of Self at global slot, from local data and the
// providers. ErrUnavailable means "wait for dependencies", never "empty".
func (s *Sync) Inputs(ctx context.Context, slot uint64) ([]Input, error) {
	var out []Input
	for _, p := range s.set().list {
		ref, ok := s.refSlot(p, slot)
		if !ok {
			continue
		}
		id, e := s.Reference(ctx, p.Shard, ref)
		if !localFault(e) && errors.Is(e, ErrUnavailable) {
			if de := s.Discover(ctx, p.Shard, ref-p.Activation); de != nil {
				return nil, fmt.Errorf("slot %d needs shard %d slot %d: %w", slot, p.Shard, ref, de)
			}
			id, e = s.Reference(ctx, p.Shard, ref)
		}
		if e != nil {
			return nil, fmt.Errorf("slot %d needs shard %d slot %d: %w", slot, p.Shard, ref, e)
		}
		items, e := s.List(ctx, p.Shard, id)
		if e != nil {
			return nil, fmt.Errorf("slot %d needs shard %d block %x: %w", slot, p.Shard, id, e)
		}
		out = append(out, Input{Shard: p.Shard, Slot: ref, Block: id, Items: items})
	}
	return out, nil
}

// Wait retries Inputs with backoff until the slot's dependencies are complete
// or ctx ends. It never substitutes an empty list for missing data.
func (s *Sync) Wait(ctx context.Context, slot uint64) ([]Input, error) {
	start, delay := time.Now(), s.c.Interval
	waited := false
	defer func() {
		if waited {
			s.count(func(st *Stats) { st.Waits++; st.WaitTime += time.Since(start) })
		}
	}()
	for {
		in, e := s.Inputs(ctx, slot)
		if e == nil || localFault(e) || !errors.Is(e, ErrUnavailable) {
			return in, e
		}
		waited = true
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w (%v)", e, ctx.Err())
		case <-time.After(delay):
		}
		delay = min(2*delay, 16*s.c.Interval)
	}
}
