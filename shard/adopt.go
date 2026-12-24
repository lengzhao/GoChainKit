package shard

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"fmt"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"slices"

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
	if slices.ContainsFunc(regs, func(r shardcap.Registration) bool { return r.Sequence != 0 }) {
		seen := map[uint64]bool{}
		for i, r := range regs {
			if r.Sequence != uint64(i+1) || seen[r.ID] || r.ID < 2 || r.Parent != r.ID>>1 || len(r.Members) > 0 || i > 0 && r.Slot < regs[i-1].Slot {
				return nil, fmt.Errorf("invalid C1 registration at %d", i)
			}
			seen[r.ID] = true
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
		if len(r.Members) != 0 {
			return nil, fmt.Errorf("shard %d cannot override inherited members", r.ID)
		}
		parent, err := out.Shard(r.ID >> 1)
		if err != nil {
			return nil, err
		}
		if r.Sequence != 0 && !parent.Initial() && (r.Activation < parent.Activation || r.Activation-parent.Activation < 180) {
			return nil, fmt.Errorf("parent startup incomplete for shard %d", r.ID)
		}
		if r.Sequence == 0 {
			s.Members = append([]Member(nil), parent.Members...)
		} else {
			ms, tail, err := shardcap.ReadCommittee(r.AnchorRoster)
			if err != nil || len(tail) != 0 || len(ms) != 21 || len(r.ParentBlock) != 32 || r.Parent != parent.ID {
				return nil, fmt.Errorf("invalid startup authority for shard %d", r.ID)
			}
			for _, v := range ms {
				s.Members = append(s.Members, Member{ID: string(v.ID), Key: Key{Algorithm: v.Key.Algorithm, Bytes: v.Key.Bytes}})
			}
			raw, err := wirecodec.Marshal(r)
			if err != nil {
				return nil, err
			}
			digest := sha256.Sum256(append([]byte("c1/r2/registration/"), raw...))
			s.Authorization = digest[:]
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
