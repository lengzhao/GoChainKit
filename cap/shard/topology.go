package shard

import (
	"fmt"

	valcap "github.com/lengzhao/GoChainKit/cap/validator"
)

// Dynamic topology (docs/sharding/root-management.md §3): shards registered
// by the root management contract join the activation table at run time.
// A registration in the root block of slot r activates no earlier than
// r + publicity, so once the root is final through slot f every shard that
// exists at a slot up to f + publicity is known. That bound is the horizon:
// the table is certain through it and unknown beyond.

// Topology is a node's adopted activation table. Implementations only grow:
// entries are never changed or removed and the horizon never decreases.
type Topology interface {
	// Table returns the activation table certain through slot. The map is
	// a shared snapshot and must not be modified. Slots beyond the horizon
	// fail with an error wrapping ErrUnavailable: a block there could see a
	// shard this node has not adopted yet.
	Table(slot uint64) (map[uint64]Chain, error)
	// Watch calls fn with the full adopted table (horizon ignored) and every
	// registered shard already adopted, then once per adoption with the
	// grown table and the shards it added, before the horizon moves past
	// their activation. fn must not call back into the Topology.
	Watch(fn func(table map[uint64]Chain, added []Spec))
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
	table, e := t.Table(slot)
	if e != nil {
		return nil, e
	}
	if c, ok := table[l.Shard]; !ok || c.Activation != l.Chains[l.Shard].Activation {
		return nil, fmt.Errorf("adopted topology disagrees with shard %d's own activation", l.Shard)
	}
	out := *l
	out.Chains = table
	return &out, nil
}
