package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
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
func Bindings(mf *shard.Manifest) ([]poa.SourceShard, error) { return bindings(mf, "") }

// bindings derives the bindings under a node-local experiment: "s5x-bs2p"
// composes the root shard with the BlockVotes choice, whose ID enters the
// root's binding (an experiment network has its own root genesis).
func bindings(mf *shard.Manifest, experiment string) ([]poa.SourceShard, error) {
	contracts, done, e := contractConfig(mf)
	if e != nil {
		return nil, e
	}
	defer done()
	out := make([]poa.SourceShard, mf.ShardCount)
	// Multi-shard nodes bind their neighbor layout into genesis (graph.go).
	layouts := make([]*shardcap.Layout, mf.ShardCount)
	if mf.ShardCount > 1 {
		if layouts, e = layoutsFor(mf, experiment); e != nil {
			return nil, e
		}
	}
	for i := range mf.Shards {
		s := &mf.Shards[i]
		g, e := genesis(mf, s, layouts[i], contracts, experiment)
		if e != nil {
			return nil, e
		}
		out[i] = poa.SourceShard{Shard: s.ID, Binding: g.Header.Binding, Members: s.Validators()}
	}
	return out, nil
}

// Layouts derives every shard's neighbor layout (protocol.md D3) with the
// genesis IDs of all shards. Genesis IDs never depend on that table, so one
// pass with placeholders suffices.
func Layouts(mf *shard.Manifest) ([]*shardcap.Layout, error) { return layoutsFor(mf, "") }

func layoutsFor(mf *shard.Manifest, experiment string) ([]*shardcap.Layout, error) {
	contracts, done, e := contractConfig(mf)
	if e != nil {
		return nil, e
	}
	defer done()
	out := make([]*shardcap.Layout, mf.ShardCount)
	ids := make([]core.ID, mf.ShardCount)
	for i := range mf.Shards {
		l, e := mf.Layout(uint32(i))
		if e != nil {
			return nil, e
		}
		for j := range l.Genesis {
			l.Genesis[j] = core.ID(make([]byte, shardcap.HashSize))
		}
		g, e := genesis(mf, &mf.Shards[i], l, contracts, experiment)
		if e != nil {
			return nil, e
		}
		b, e := composed.Wrap(g)
		if e != nil {
			return nil, e
		}
		out[i], ids[i] = l, b.ID()
	}
	for _, l := range out {
		copy(l.Genesis, ids)
	}
	return out, nil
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
func genesis(mf *shard.Manifest, s *shard.Shard, layout *shardcap.Layout, contracts *account.ContractConfig, experiment string) (composed.Envelope, error) {
	verifier := &gcked.Verifier{}
	c := account.Config{Network: mf.Network(s.ID), Allocations: s.AssetAllocations(), Signatures: verifier, Shard: shardConfig(mf, s.ID), Contracts: contracts, Fees: feeTable(s)}
	engine, e := account.New(c)
	if e != nil {
		return composed.Envelope{}, e
	}
	members, e := poa.NewMembers(poa.MembersConfig{Members: s.Validators()})
	if e != nil {
		return composed.Envelope{}, e
	}
	ph, phCap := placeholders(experiment, s.ID)
	rule, e := poa.New(poa.Config{GenesisTime: mf.GenesisTime, SlotSeconds: mf.SlotSeconds, Placeholders: ph, PlaceholderCap: phCap}, poa.Deps{Members: members, Verifier: verifier})
	if e != nil {
		return composed.Envelope{}, e
	}
	var choice composed.FinalityChoice
	if rootBS2P(experiment, s.ID) {
		choice, e = poa.NewBlockVotes(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: members, Verifier: verifier})
	} else {
		choice, e = poa.NewChoice(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: members, Verifier: verifier})
	}
	if e != nil {
		return composed.Envelope{}, e
	}
	p, e := composed.New(composed.Config{Network: mf.Network(s.ID), GenesisTime: mf.GenesisTime, StateCommitment: mf.StateCommitment, Shard: layout}, engine, rule, choice)
	if e != nil {
		return composed.Envelope{}, fmt.Errorf("shard %d: %w", s.ID, e)
	}
	g, _, e := p.Genesis(context.Background())
	if e != nil {
		return composed.Envelope{}, e
	}
	return composed.Unwrap(g)
}

// rootBS2P reports whether shard id runs the S5x phase 2 root rule
// (experiments "s5x-bs2p" and "s5x-bs2p-ph[:cap]").
func rootBS2P(experiment string, id uint32) bool {
	return strings.HasPrefix(experiment, "s5x-bs2p") && id == 0
}

// placeholders reports whether shard id accepts S5x deterministic
// placeholders and the root's consecutive cap: "s5x-bs2p-ph" (no cap) or
// "s5x-bs2p-ph:N" (root at most N consecutive; other shards unbounded).
func placeholders(experiment string, id uint32) (bool, uint64) {
	rest, ok := strings.CutPrefix(experiment, "s5x-bs2p-ph")
	if !ok {
		return false, 0
	}
	var cap uint64
	if n, ok := strings.CutPrefix(rest, ":"); ok && id == 0 {
		cap, _ = strconv.ParseUint(n, 10, 64)
	}
	return true, cap
}
