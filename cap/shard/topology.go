package shard

import (
	"context"
	"fmt"
	"maps"

	valcap "github.com/lengzhao/GoChainKit/cap/validator"
)

// Dynamic topology (docs/sharding/root-management.md §3): shards registered
// by the root management contract join the activation table at run time.
// A registration in the root block of slot r activates no earlier than
// r + publicity, so once the root is final through slot f every shard that
// exists at a slot up to f + publicity is known. That bound is the horizon:
// the table is certain through it and unknown beyond.

// TopologySnapshot owns an activation table. Pointer identity is the version:
// equal heights on different branches never alias by accident.
type TopologySnapshot struct {
	chains    map[uint64]Chain
	scheduled map[uint64]Chain
}

// WithScheduled keeps unresolved launches visible to relays without publishing
// incomplete chains to reference validation or neighbor discovery.
func (s *TopologySnapshot) WithScheduled(regs []Registration) *TopologySnapshot {
	out := *s
	for _, r := range regs {
		if _, ok := s.chains[r.ID]; ok {
			continue
		}
		if out.scheduled == nil {
			out.scheduled = maps.Clone(s.chains)
		}
		out.scheduled[r.ID] = Chain{Activation: r.Activation}
	}
	return &out
}

func NewTopologySnapshot(chains map[uint64]Chain) *TopologySnapshot {
	return &TopologySnapshot{chains: maps.Clone(chains)}
}
func (s *TopologySnapshot) Copy() map[uint64]Chain { return maps.Clone(s.chains) }

// NeighborUpdate is read-only and valid only during one preparation.
type NeighborUpdate struct {
	Table   *TopologySnapshot
	Horizon uint64
	Added   []Spec
}

func (u *NeighborUpdate) Snapshot(slot uint64) (*TopologySnapshot, error) {
	if slot > u.Horizon {
		return nil, ErrBeyondHorizon(slot, u.Horizon)
	}
	return u.Table, nil
}

// PrepareNeighbors stages changes privately. On success, a non-nil finish
// runs exactly once: true after persistence, false on abort. It must not
// fail or do I/O. A failing participant cleans up its own partial work.
type PrepareNeighbors func(context.Context, *NeighborUpdate) (finish func(bool), err error)

// TopologyReader is the slot-bounded view used by verification.
type TopologyReader interface {
	// Snapshot returns the activation table certain through slot. The map is
	// a shared snapshot and must not be modified. Slots beyond the horizon
	// fail with an error wrapping ErrUnavailable: a block there could see a
	// shard this node has not adopted yet.
	Snapshot(slot uint64) (*TopologySnapshot, error)
}

// Topology is a node's adopted activation table. Implementations only grow:
// entries are never changed or removed and the horizon never decreases.
type Topology interface {
	TopologyReader
	// Subscribe synchronously prepares existing neighbors, then additions in
	// subscription order before publication. Treat specs as read-only. Do
	// not reenter subscription or update methods. The idempotent stop
	// waits for an active callback.
	Subscribe(PrepareNeighbors) (stop func(), err error)
}

// Spec is the identity of an adopted shard that neighbors verify against:
// its genesis header (the protocol's neighbor encoding) and genesis members.
type Spec struct {
	ID         uint64
	Activation uint64
	Genesis    []byte
	Members    []valcap.Member
}

// ErrBeyondHorizon is the Table error past the horizon.
func ErrBeyondHorizon(slot, horizon uint64) error {
	return fmt.Errorf("slot %d is beyond the adopted topology horizon %d: %w", slot, horizon, ErrUnavailable)
}

// At returns l with the activation table of t at slot; a nil t keeps l.
// The static part (platform, shard, delay, quota) is l's own.
func At(l *Layout, t TopologyReader, slot uint64) (*Layout, error) {
	if t == nil || l == nil {
		return l, nil
	}
	snap, e := t.Snapshot(slot)
	if e != nil {
		return nil, e
	}
	if c, ok := snap.chains[l.Shard]; !ok || c.Activation != l.Start(l.Shard) {
		return nil, fmt.Errorf("adopted topology disagrees with shard %d's own activation", l.Shard)
	}
	return l.WithSnapshot(snap), nil
}

// WithSnapshot keeps this shard's parameters and shares only immutable data.
func (l *Layout) WithSnapshot(snap *TopologySnapshot) *Layout {
	out := *l
	out.Chains = nil
	out.snapshot = snap
	return &out
}

// At hides future chains from historical execution while keeping the launch
// schedule available for deterministic relays before activation.
func (s *TopologySnapshot) At(slot uint64) *TopologySnapshot {
	var out *TopologySnapshot
	for id, c := range s.chains {
		if c.Activation <= slot {
			continue
		}
		if out == nil {
			out = NewTopologySnapshot(s.chains)
			out.scheduled = s.scheduled
			if out.scheduled == nil {
				out.scheduled = s.chains
			}
		}
		delete(out.chains, id)
	}
	if out == nil {
		return s
	}
	return out
}
