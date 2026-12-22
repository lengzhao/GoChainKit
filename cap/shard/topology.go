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

// PrepareNeighbors must be idempotent. A later participant or checkpoint
// may fail. Prepared entries must not authorize slots beyond Snapshot.
type PrepareNeighbors func(context.Context, *TopologySnapshot, []Spec) error

// Topology is a node's adopted activation table. Implementations only grow:
// entries are never changed or removed and the horizon never decreases.
type Topology interface {
	// Snapshot returns the activation table certain through slot. The map is
	// a shared snapshot and must not be modified. Slots beyond the horizon
	// fail with an error wrapping ErrUnavailable: a block there could see a
	// shard this node has not adopted yet.
	Snapshot(slot uint64) (*TopologySnapshot, error)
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
func At(l *Layout, t Topology, slot uint64) (*Layout, error) {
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
