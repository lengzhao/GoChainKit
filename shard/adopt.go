package shard

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

// Adopt adds the root management contract's registrations to mf (dynamic
// topology, docs/sharding/root-management.md). It is idempotent; existing shards
// and their identities are unchanged.
func Adopt(mf *Manifest, regs []shardcap.Registration) (*Manifest, error) {
	return AdoptThrough(mf, regs, ^uint64(0))
}

// AdoptThrough is Adopt for a registry read at a root finality that makes
// the topology certain through slot horizon. A configured shard the registry
// does not list yet is pending: its registering block may simply not be
// final on this node (a member configured from a grown manifest syncs the
// root from genesis). It is an error only once the horizon reaches its
// activation slot, because a registration activating there would be final.
func AdoptThrough(mf *Manifest, regs []shardcap.Registration, horizon uint64) (*Manifest, error) {
	rules, err := mf.manifestRules()
	if err != nil {
		return nil, err
	}
	if err = rules.Registrations.validate(regs); err != nil {
		return nil, err
	}
	return rules.adopt(mf, regs, horizon)
}

// adopt consumes a structurally checked registry. Evidence is local and
// must still be bounded by the visibility horizon at each entry point.
func (rules ManifestRules) adopt(mf *Manifest, regs []shardcap.Registration, horizon uint64) (*Manifest, error) {
	out := mf
	if rules.Registrations.Order == RootExecution {
		for _, r := range regs {
			if r.Activation > horizon && (len(r.ParentBlock) > 0 || len(r.AnchorRoster) > 0) {
				return nil, fmt.Errorf("premature authority for shard %d", r.ID)
			}
		}
		regs = slices.Clone(regs)
		slices.SortStableFunc(regs, func(a, b shardcap.Registration) int { return cmp.Compare(a.Activation, b.Activation) })
	}
	for _, r := range regs {
		s := Shard{ID: r.ID, Activation: r.Activation, ParentBlock: bytes.Clone(r.ParentBlock)}
		if len(s.ParentBlock) == 0 {
			if existing, err := out.Shard(r.ID); err == nil {
				s.ParentBlock = existing.ParentBlock
			} else if r.Activation > horizon {
				continue
			}
		}
		parent, err := out.Shard(r.ID >> 1)
		if err != nil {
			return nil, err
		}
		if err := rules.Registrations.derive(mf, parent, r, &s); err != nil {
			return nil, err
		}
		var e error
		if out, e = rules.register(out, s); e != nil {
			return nil, e
		}
	}
	// Every registered shard must come from the root: a scheduled shard the
	// registry does not list would be a local invention.
	listed := map[uint64]bool{}
	for _, r := range regs {
		listed[r.ID] = true
	}
	for _, s := range out.Shards {
		if !s.Initial() && !listed[s.ID] && s.Activation <= horizon {
			return nil, fmt.Errorf("shard %d is not registered on the root", s.ID)
		}
	}
	return out, nil
}
