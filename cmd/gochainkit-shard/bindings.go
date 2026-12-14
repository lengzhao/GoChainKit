package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/contract"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

// noSources stands in for the claim verifier while deriving bindings: the
// genesis binding commits to the model's genesis, never to its verifier.
type noSources struct{}

func (noSources) VerifySource(context.Context, uint32, []byte) (shardcap.Source, error) {
	return shardcap.Source{}, errors.New("binding derivation only")
}

// shardConfig is the model/account shard setting; nil for a one-shard
// platform, which runs as a plain chain.
func shardConfig(mf *shard.Manifest, id uint32) *account.ShardConfig {
	if mf.ShardCount < 2 {
		return nil
	}
	pid := mf.PlatformID()
	return &account.ShardConfig{Platform: pid[:], ID: id, Count: mf.ShardCount}
}

// Bindings derives every shard's genesis binding (ShardChainID) from the
// manifest by composing the same model, rule and choice a node assembles.
// Claim verifiers need all of them; nodes cannot learn them from peers of
// other shards without trusting those peers.
func Bindings(mf *shard.Manifest) ([]poa.SourceShard, error) {
	out := make([]poa.SourceShard, mf.ShardCount)
	verifier := &gcked.Verifier{}
	// With contracts the model version commits to the runtime identity and
	// gas schedule, so derive it from the runtime a node opens (the graph's
	// default contract/vm and storage/journal settings). The cache is unused.
	var contracts *account.ContractConfig
	if mf.Contracts.Runtime == shard.ContractRuntime {
		cache, e := os.MkdirTemp("", "gck-bindings-")
		if e != nil {
			return nil, e
		}
		defer os.RemoveAll(cache)
		rt, e := contract.Open(context.Background(), contract.Config{CacheDir: cache})
		if e != nil {
			return nil, e
		}
		defer rt.Stop(context.Background())
		journals, e := journal.New(journal.Config{})
		if e != nil {
			return nil, e
		}
		contracts = &account.ContractConfig{Runtime: rt, Journals: journals}
	}
	for i := range mf.Shards {
		s := &mf.Shards[i]
		c := account.Config{Network: mf.Network(s.ID), Allocations: s.AssetAllocations(), Signatures: verifier, Shard: shardConfig(mf, s.ID), Contracts: contracts}
		if c.Shard != nil {
			c.Verifier = noSources{}
		}
		engine, e := account.New(c)
		if e != nil {
			return nil, e
		}
		members, e := poa.NewMembers(poa.MembersConfig{Members: s.Validators()})
		if e != nil {
			return nil, e
		}
		rule, e := poa.New(poa.Config{GenesisTime: mf.GenesisTime, SlotSeconds: mf.SlotSeconds, EpochSlots: mf.EpochSlots}, poa.Deps{Members: members, Verifier: verifier})
		if e != nil {
			return nil, e
		}
		choice, e := poa.NewChoice(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: members, Verifier: verifier})
		if e != nil {
			return nil, e
		}
		p, e := composed.New(composed.Config{Network: mf.Network(s.ID), GenesisTime: mf.GenesisTime, StateCommitment: mf.StateCommitment}, engine, rule, choice)
		if e != nil {
			return nil, fmt.Errorf("shard %d: %w", s.ID, e)
		}
		g, _, e := p.Genesis(context.Background())
		if e != nil {
			return nil, e
		}
		env, e := composed.Unwrap(g)
		if e != nil {
			return nil, e
		}
		out[i] = poa.SourceShard{Shard: s.ID, Binding: env.Header.Binding, Members: s.Validators()}
	}
	return out, nil
}
