package shard

import (
	"bytes"
	"fmt"
	"slices"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// PlatformPlan owns a manifest snapshot and its derived identities. It can
// render multiple nodes concurrently without sharing mutable layout maps.
type PlatformPlan struct {
	mf      *Manifest
	base    *shardcap.Layout
	genesis map[uint64]composed.Envelope
}

func (m *Manifest) clone() *Manifest {
	out := *m
	if m.Governance != nil {
		g := *m.Governance
		out.Governance = &g
	}
	if m.Election != nil {
		e := *m.Election
		out.Election = &e
	}
	out.Shards = slices.Clone(m.Shards)
	for i := range out.Shards {
		s := &out.Shards[i]
		s.Allocations = slices.Clone(s.Allocations)
		s.Members = slices.Clone(s.Members)
		for j := range s.Members {
			k := &s.Members[j].Key
			k.Bytes = bytes.Clone(k.Bytes)
		}
	}
	return &out
}

// BuildPlatformPlan computes each genesis once for a validated manifest.
func BuildPlatformPlan(mf *Manifest) (*PlatformPlan, error) {
	if mf == nil || len(mf.Shards) == 0 {
		return nil, fmt.Errorf("platform manifest: no shards")
	}
	mf = mf.clone()
	base, err := mf.Layout(mf.Shards[0].ID)
	if err != nil {
		return nil, err
	}
	contracts, done, err := contractConfig(mf)
	if err != nil {
		return nil, err
	}
	defer done()
	// Genesis binds its own activation, independent of the other genesis IDs.
	// Freeze one placeholder table before filling in the real IDs.
	zero := core.ID(make([]byte, shardcap.HashSize))
	for id, c := range base.Chains {
		c.Genesis = zero
		base.Chains[id] = c
	}
	template := base.Freeze()
	p := &PlatformPlan{mf: mf, base: base, genesis: make(map[uint64]composed.Envelope, len(mf.Shards))}
	for i := range mf.Shards {
		s := &mf.Shards[i]
		l := *template
		l.Shard = s.ID
		g, err := GenesisEnvelope(mf, s, &l, contracts)
		if err != nil {
			return nil, err
		}
		c := base.Chains[s.ID]
		c.Genesis = g.ID()
		if len(c.Genesis) != shardcap.HashSize {
			return nil, fmt.Errorf("shard %d: invalid genesis ID", s.ID)
		}
		base.Chains[s.ID] = c
		p.genesis[s.ID] = g
	}
	return p, nil
}

func (p *PlatformPlan) layout(id uint64) *shardcap.Layout {
	l := p.base.Clone()
	l.Shard = id
	return l
}
