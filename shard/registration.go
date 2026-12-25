package shard

import (
	"bytes"
	"fmt"
	"slices"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

// RegistrationOrder determines prefix validation and when the root must
// be rechecked. Authority derivation is a separate profile decision.
type RegistrationOrder uint8

const (
	ByShardID RegistrationOrder = iota
	RootExecution
)

type RegistrationPolicy struct {
	Order     RegistrationOrder
	Authority ChildAuthority // nil inherits the parent roster
}

type ChildAuthority interface {
	Derive(*Manifest, *Shard, shardcap.Registration, *Shard) error
	ValidateChild(parent, child *Shard) error
}

func (order RegistrationOrder) checkVersion(r shardcap.Registration) error {
	if order > RootExecution || (order == RootExecution) != (r.Sequence != 0) {
		return fmt.Errorf("registration version mismatch for shard %d", r.ID)
	}
	return nil
}

func (p RegistrationPolicy) validate(regs []shardcap.Registration) error {
	seen := map[uint64]bool{}
	for i, r := range regs {
		if err := p.Order.checkVersion(r); err != nil {
			return err
		}
		if len(r.Members) != 0 {
			return fmt.Errorf("shard %d cannot override inherited members", r.ID)
		}
		if p.Order == RootExecution {
			if r.Sequence != uint64(i+1) || seen[r.ID] || r.ID < 2 || r.Parent != r.ID>>1 || i > 0 && r.Slot < regs[i-1].Slot {
				return fmt.Errorf("invalid ordered registration at %d", i)
			}
			seen[r.ID] = true
		}
	}
	return nil
}

func (p RegistrationPolicy) checkFinal(regs []shardcap.Registration, final, publicity uint64) error {
	if p.Order == RootExecution {
		for i, r := range regs {
			if r.Slot > final || r.Activation < horizon(r.Slot, publicity) {
				return fmt.Errorf("invalid ordered registration prefix at %d", i)
			}
		}
	}
	return nil
}

func (p RegistrationPolicy) derive(m *Manifest, parent *Shard, r shardcap.Registration, s *Shard) error {
	if p.Authority != nil {
		return p.Authority.Derive(m, parent, r, s)
	}
	s.Members = slices.Clone(parent.Members)
	return nil
}

func (p RegistrationPolicy) checkChild(parent, s *Shard) error {
	if p.Authority != nil {
		return p.Authority.ValidateChild(parent, s)
	}
	if len(s.Authorization) != 0 || !slices.EqualFunc(parent.Members, s.Members, func(a, b Member) bool {
		return a.ID == b.ID && a.Key.Algorithm == b.Key.Algorithm && bytes.Equal(a.Key.Bytes, b.Key.Bytes)
	}) {
		return fmt.Errorf("shard %d must inherit parent members", s.ID)
	}
	return nil
}
