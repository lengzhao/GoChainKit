package main

import (
	"bytes"
	"context"
	"fmt"
	"os"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/contract"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/storage/journal"
)

// feeTable is shard s's model fee table: the manifest entry from height 0,
// none when the manifest sets no fees. Fees are consensus rules and enter
// the genesis binding.
func feeTable(s *shard.Shard) account.FeeTable {
	if s.Fees == (shard.Fees{}) {
		return nil
	}
	var out account.FeeTable
	for _, r := range s.FeeTable() {
		out = append(out, account.FeeRule{From: r.From, Transfer: r.Fees.Transfer, CrossTransfer: r.Fees.CrossTransfer, GasPrice: r.Fees.GasPrice})
	}
	return out
}

// shardConfig is the model/account shard setting, including root-only
// networks. The root also hosts the management contract, configured from the
// platform constants and the initial (slot 0) shards only, so registering a
// shard never changes the root's own genesis.
func shardConfig(mf *shard.Manifest, id uint64) *account.ShardConfig {
	pid := mf.PlatformID()
	c := &account.ShardConfig{Platform: pid[:], ID: id}
	if id == account.RootShard {
		mg := &account.Management{CreateFee: mf.Management.CreateFee, PublicitySlots: mf.Management.PublicitySlots, Members: len(mf.Shards[0].Members),
			PairMessages: uint64(mf.Limits.PairMessages), MaxInbound: uint64(mf.Limits.MaxInboundMessages), MaxShards: shard.MaxShards, Initial: map[uint64]uint64{}}
		for _, s := range mf.Shards {
			if !s.Initial() {
				continue
			}
			mg.Initial[s.ID] = 0
			for _, v := range s.Members {
				mg.Keys = append(mg.Keys, bytes.Clone(v.Key.Bytes))
			}
		}
		c.Management = mg
	}
	if g := mf.Governance; g != nil {
		c.Governance = &account.GovernanceConfig{MinStake: g.MinStake, FaultSlots: g.FaultSlots, ActivationDelay: g.ActivationDelay}
		if id == 1 {
			c.Governance.MinStake = g.RootMinStake
		}
	}
	if el := mf.Election; el != nil {
		c.Election = &account.ElectionConfig{TermSlots: el.TermSlots, Seats: el.Seats, MinSelfStake: el.MinSelfStake,
			Rewards: account.ElectionRewards{Reward: el.Reward, DutyRecover: el.DutyRecover}}
		if id == account.RootShard {
			c.Election.MinSelfStake = el.RootMinSelfStake
		}
		if el.DutyDecay != 0 {
			c.Election.Rewards.DutyDecay = assetcap.Ratio{Num: el.DutyDecay, Den: 1000}
		}
		for _, p := range el.Penalties {
			c.Election.Rewards.Penalties = append(c.Election.Rewards.Penalties, account.Penalty{Streak: p.Streak, Ratio: assetcap.Ratio{Num: p.PerMillion, Den: 1_000_000}})
		}
	}
	return c
}

// governed reports whether shard member sets follow chain state: parent
// recovery votes or term elections.
func governed(mf *shard.Manifest) bool { return mf.Governance != nil || mf.Election != nil }

// membersPlugin is the PoA membership a shard node assembles: governed by
// chain state under manifest governance, else the static genesis set.
func membersPlugin(mf *shard.Manifest, s *shard.Shard) map[string]any {
	if governed(mf) {
		return plugin("protocol/composed/poa/governed-members", map[string]any{"members": s.Validators()}, nil)
	}
	return plugin("protocol/composed/poa/members", map[string]any{"members": s.Validators()}, nil)
}

// membersProvider builds the provider membersPlugin configures.
func membersProvider(mf *shard.Manifest, s *shard.Shard) (valcap.Provider, error) {
	if governed(mf) {
		return poa.NewGoverned(poa.GovernedConfig{Members: s.Validators()})
	}
	return poa.NewMembers(poa.MembersConfig{Members: s.Validators()})
}

// Bindings derives every shard's genesis binding (ShardChainID) from the
// manifest by composing the same model, rule and choice a node assembles, in
// manifest order. Claim verifiers need all of them; nodes cannot learn them
// from peers of other shards without trusting those peers.
func Bindings(mf *shard.Manifest) ([]poa.SourceShard, error) {
	_, envs, e := identities(mf)
	if e != nil {
		return nil, e
	}
	out := make([]poa.SourceShard, len(mf.Shards))
	for i := range mf.Shards {
		s := &mf.Shards[i]
		out[i] = poa.SourceShard{Shard: s.ID, Binding: envs[s.ID].Header.Binding, Members: s.Validators()}
	}
	return out, nil
}

// Layouts derives every shard's neighbor layout (protocol.md D3) with the
// genesis IDs of all shards, keyed by shard ID. Every shard of a sharded
// platform, a root-only one included, binds its layout. Genesis IDs never
// depend on the other shards' table entries, so one pass with placeholders
// suffices.
func Layouts(mf *shard.Manifest) (map[uint64]*shardcap.Layout, error) {
	l, _, e := identities(mf)
	return l, e
}

// identities returns every shard's layout and genesis envelope.
func identities(mf *shard.Manifest) (map[uint64]*shardcap.Layout, map[uint64]composed.Envelope, error) {
	contracts, done, e := contractConfig(mf)
	if e != nil {
		return nil, nil, e
	}
	defer done()
	out := make(map[uint64]*shardcap.Layout, len(mf.Shards))
	envs := make(map[uint64]composed.Envelope, len(mf.Shards))
	ids := make(map[uint64]core.ID, len(mf.Shards))
	for i := range mf.Shards {
		id := mf.Shards[i].ID
		l, e := mf.Layout(id)
		if e != nil {
			return nil, nil, e
		}
		for k, c := range l.Chains {
			c.Genesis = core.ID(make([]byte, shardcap.HashSize))
			l.Chains[k] = c
		}
		g, e := genesis(mf, &mf.Shards[i], l, contracts)
		if e != nil {
			return nil, nil, e
		}
		b, e := composed.Wrap(g)
		if e != nil {
			return nil, nil, e
		}
		out[id], envs[id], ids[id] = l, g, b.ID()
	}
	for _, l := range out {
		for k, c := range l.Chains {
			c.Genesis = ids[k]
			l.Chains[k] = c
		}
	}
	return out, envs, nil
}

// contractConfig opens the contract runtime a node assembles when the
// manifest enables contracts: the model version commits to the runtime
// identity and gas schedule, so genesis IDs derived offline must include it
// (graph defaults for contract/vm and storage/journal; the cache is unused).
// It returns nil when contracts are off; done releases the runtime.
func contractConfig(mf *shard.Manifest) (*account.ContractConfig, func(), error) {
	if mf.Contracts.Runtime != shard.ContractRuntime {
		return nil, func() {}, nil
	}
	cache, e := os.MkdirTemp("", "gck-bindings-")
	if e != nil {
		return nil, nil, e
	}
	rt, e := contract.Open(context.Background(), contract.Config{CacheDir: cache})
	if e != nil {
		os.RemoveAll(cache)
		return nil, nil, e
	}
	done := func() { _ = rt.Stop(context.Background()); _ = os.RemoveAll(cache) }
	journals, e := journal.New(journal.Config{})
	if e != nil {
		done()
		return nil, nil, e
	}
	return &account.ContractConfig{Runtime: rt, Journals: journals}, done, nil
}

// genesis composes shard s as a node does and returns its genesis envelope.
func genesis(mf *shard.Manifest, s *shard.Shard, layout *shardcap.Layout, contracts *account.ContractConfig) (composed.Envelope, error) {
	verifier := &gcked.Verifier{}
	c := account.Config{Network: mf.Network(s.ID), Allocations: s.AssetAllocations(), Signatures: verifier, Shard: shardConfig(mf, s.ID), Contracts: contracts, Fees: feeTable(s)}
	engine, e := account.New(c)
	if e != nil {
		return composed.Envelope{}, e
	}
	members, e := membersProvider(mf, s)
	if e != nil {
		return composed.Envelope{}, e
	}
	gt, e := mf.ChainGenesisTime(s)
	if e != nil {
		return composed.Envelope{}, e
	}
	rule, e := poa.New(poa.Config{GenesisTime: gt, SlotSeconds: mf.SlotSeconds, EmptyBlocks: true}, poa.Deps{Members: members, Verifier: verifier})
	if e != nil {
		return composed.Envelope{}, e
	}
	choice, e := poa.NewChoice(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: members, Verifier: verifier})
	if e != nil {
		return composed.Envelope{}, e
	}
	p, e := composed.New(composed.Config{Network: mf.Network(s.ID), GenesisTime: gt, StateCommitment: mf.StateCommitment, Shard: layout}, engine, rule, choice)
	if e != nil {
		return composed.Envelope{}, fmt.Errorf("shard %d: %w", s.ID, e)
	}
	g, _, e := p.Genesis(context.Background())
	if e != nil {
		return composed.Envelope{}, e
	}
	return composed.Unwrap(g)
}
