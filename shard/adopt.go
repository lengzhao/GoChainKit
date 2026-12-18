package shard

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/model/account"
)

// Adopt adds the root management contract's registrations to mf (dynamic
// topology, 2026-12-16-architecture.md §4). It is idempotent; existing shards
// and their identities are unchanged.
func Adopt(mf *Manifest, regs []account.Registration) (*Manifest, error) {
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
		if !s.Initial() && !listed[s.ID] {
			return nil, fmt.Errorf("shard %d is not registered on the root", s.ID)
		}
	}
	return out, nil
}
