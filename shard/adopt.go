package shard

import (
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

// Adopt adds the root management contract's registrations to mf (dynamic
// topology, 2026-12-16-architecture.md §4). It is idempotent; existing shards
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
	out := mf
	for _, r := range regs {
		s := Shard{ID: r.ID, Activation: r.Activation}
		for _, m := range r.Members {
			s.Members = append(s.Members, Member{ID: m.ID, Key: Key{Algorithm: KeyAlgorithm, Bytes: m.Key}})
		}
		var e error
		if out, e = out.Register(s); e != nil {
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
