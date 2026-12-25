// Package accountpoa assembles account chains with PoA consensus.
package accountpoa

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/contract"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
)

// ModelFees is shard s's model fee table: the manifest entry from height 0,
// none when the manifest sets no fees. Fees are consensus rules and enter
// the genesis binding.
func ModelFees(s *shard.Shard) account.FeeTable {
	if s.Fees == (shard.Fees{}) {
		return nil
	}
	return account.FeeTable{{GasPrice: s.Fees.GasPrice}}
}

// ChainConfig is the model/account shard setting, including root-only
// networks. The root also hosts the management contract, configured from the
// platform constants and the initial (slot 0) shards only, so registering a
// shard never changes the root's own genesis.
func ChainConfig(mf *shard.Manifest, id uint64) *account.ShardConfig {
	pid := mf.PlatformID()
	c := &account.ShardConfig{Platform: pid[:], ID: id}
	if id == system.RootShard {
		mg := &system.Management{C1Handoff: mf.Profile == shard.C1Profile, LastSlot: uint64((1<<63 - 1 - mf.GenesisTime) / mf.SlotSeconds), Governor: assetcap.Address(mf.Management.Governor), CreateFee: mf.Management.CreateFee, PublicitySlots: mf.Management.PublicitySlots, Members: len(mf.Shards[0].Members),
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
	if el := mf.Election; el != nil {
		c.Election = &system.ElectionConfig{TermSlots: el.TermSlots, Seats: el.Seats, MinSelfStake: el.MinSelfStake,
			Reward: el.Reward, AbsencePPM: el.AbsencePPM}
		if id == system.RootShard {
			c.Election.MinSelfStake = el.RootMinSelfStake
		}

	}
	return c
}

// membersPlugin is the PoA membership a shard node assembles: governed by
// chain state under term elections, else the static genesis set.
func membersPlugin(g shard.GraphScope, mf *shard.Manifest, s *shard.Shard) map[string]any {
	if shard.Governed(mf) || !s.Initial() {
		return g.Plugin("protocol/composed/poa/governed-members", map[string]any{"members": s.Validators()}, nil)
	}
	return g.Plugin("protocol/composed/poa/members", map[string]any{"members": s.Validators()}, nil)
}

// membersProvider builds the provider membersPlugin configures.
func membersProvider(mf *shard.Manifest, s *shard.Shard) (valcap.Provider, error) {
	if shard.Governed(mf) || !s.Initial() {
		return poa.NewGoverned(poa.GovernedConfig{Members: s.Validators()})
	}
	return poa.NewMembers(poa.MembersConfig{Members: s.Validators()})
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

// chainSettings supplies identical consensus inputs to offline genesis and node graphs.
func chainSettings(mf *shard.Manifest, s *shard.Shard) (account.Config, poa.Config, error) {
	gt, e := mf.ChainGenesisTime(s)
	if e != nil {
		return account.Config{}, poa.Config{}, e
	}
	var startup uint64
	if !s.Initial() {
		startup = 2 * mf.Delay()
	}
	return account.Config{Network: mf.Network(s.ID), Allocations: s.AssetAllocations(), Shard: ChainConfig(mf, s.ID), Fees: ModelFees(s)}, poa.Config{GenesisTime: gt, SlotSeconds: mf.SlotSeconds, PlaceholderBlocks: true, Startup: startup}, nil
}

func openAccountGenesis(mf *shard.Manifest) (shard.GenesisBuilder, func(), error) {
	contracts, close, err := contractConfig(mf)
	if err != nil {
		return nil, nil, err
	}
	return func(s *shard.Shard, l *shardcap.Layout) (shard.Genesis, error) {
		env, err := accountGenesis(mf, s, l, contracts)
		if err != nil {
			return shard.Genesis{}, err
		}
		raw, err := composed.EncodeNeighbor(env)
		if err != nil {
			return shard.Genesis{}, err
		}
		return shard.Genesis{ID: env.ID(), Timestamp: env.Header.Timestamp, Binding: env.Header.Binding, Neighbor: raw}, nil
	}, close, nil
}

func accountGenesis(mf *shard.Manifest, s *shard.Shard, layout *shardcap.Layout, contracts *account.ContractConfig) (composed.Envelope, error) {
	verifier := &gcked.Verifier{}
	c, rc, e := chainSettings(mf, s)
	if e != nil {
		return composed.Envelope{}, e
	}
	c.Signatures, c.Contracts = verifier, contracts
	engine, e := account.New(c)
	if e != nil {
		return composed.Envelope{}, e
	}
	members, e := membersProvider(mf, s)
	if e != nil {
		return composed.Envelope{}, e
	}
	rule, e := poa.New(rc, poa.Deps{Members: members, Verifier: verifier})
	if e != nil {
		return composed.Envelope{}, e
	}
	var choice composed.Choice
	choice, e = poa.NewChoice(poa.ChoiceConfig{}, poa.ChoiceDeps{Members: members, Verifier: verifier})
	if e != nil {
		return composed.Envelope{}, e
	}
	if mf.Profile == shard.C1Profile {
		g := shard.GraphScope{}
		graph := map[string]any{"members": membersPlugin(g, mf, s), "verifier": g.Plugin("keystore/ed25519/verifier", nil, nil), "neighbor-hub": g.Plugin("replication/neighbor/hub", nil, nil)}
		configureChoice(g, graph, true)
		raw, err := json.Marshal(graph)
		if err != nil {
			return composed.Envelope{}, err
		}
		var cfg map[string]any
		if err = json.Unmarshal(raw, &cfg); err != nil {
			return composed.Envelope{}, err
		}
		choice, _, e = build.Build[composed.Choice](context.Background(), cfg, "choice")
		if e != nil {
			return composed.Envelope{}, e
		}
	}
	p, e := composed.New(composed.Config{Network: c.Network, GenesisTime: rc.GenesisTime, StateCommitment: mf.StateCommitment, Shard: layout}, engine, rule, choice)
	if e != nil {
		return composed.Envelope{}, fmt.Errorf("shard %d: %w", s.ID, e)
	}
	g, _, e := p.Genesis(context.Background())
	if e != nil {
		return composed.Envelope{}, e
	}
	return composed.Unwrap(g)
}

func configureChoice(g shard.GraphScope, p map[string]any, c1 bool) {
	p["choice"] = g.Plugin("protocol/composed/poa/choice", nil, map[string]string{"members": "members", "verifier": "verifier"})
	if c1 {
		p["base-choice"] = p["choice"]
		p["choice"] = g.Plugin("protocol/composed/c1/choice", nil, map[string]string{"base": "base-choice", "members": "members", "verifier": "verifier", "references": "neighbor-hub"})
	}
}

// configureAccountChain adds the model, consensus and their optional resources.
func configureAccountChain(g shard.GraphScope, p map[string]any, mf *shard.Manifest, s *shard.Shard, member, dir string) error {
	modelCfg, rc, e := chainSettings(mf, s)
	if e != nil {
		return e
	}
	gt, network := rc.GenesisTime, modelCfg.Network

	p["members"] = membersPlugin(g, mf, s)
	p["rule"] = g.Plugin("protocol/composed/poa/rules", map[string]any{"genesisTime": gt, "slotSeconds": rc.SlotSeconds, "placeholderBlocks": rc.PlaceholderBlocks, "startup": rc.Startup, "evidenceFile": filepath.Join(dir, "block-evidence.cborseq")}, map[string]string{"members": "members", "verifier": "verifier"})
	configureChoice(g, p, mf.Profile == shard.C1Profile)
	p["protocol"] = g.Plugin("protocol/composed", map[string]any{"network": network, "genesisTime": gt, "producer": hex.EncodeToString([]byte(member)), "stateCommitment": mf.StateCommitment}, map[string]string{"model": "model", "rule": "rule", "choice": "choice"})
	// Signing is separate from verification: only the shard's own members
	// assemble its sealer; everyone else validates and follows.
	if member != "" {
		if e := shard.Signs(mf, s, member); e != nil {
			return e
		}
		p["producer"] = g.Plugin("protocol/composed/poa/sealer", map[string]any{"slotFile": filepath.Join(dir, "sealer-slot.cbor")}, map[string]string{"rule": "rule", "signer": "signer", "observer": "metrics"})
		p["consensus"].(map[string]any)["deps"].(map[string]string)["producer"] = g.Name("producer")
	}
	// Shard mode (protocol.md D4–D8, cross-shard.md D9–D11): the model
	// rejects misdirected transactions, sends cross-shard transfers to its
	// neighbors and credits theirs from each block's neighbor input.

	p["model"] = g.Plugin("model/account", map[string]any{"allocations": modelCfg.Allocations, "fees": modelCfg.Fees, "shard": modelCfg.Shard}, map[string]string{"signatures": "verifier"})
	// governed members read the state after each block's parent from the
	// ledger, which itself depends on the protocol: a node resource binds
	// them once both exist.
	if shard.Governed(mf) || !s.Initial() {
		p["members-binding"] = g.Plugin("protocol/composed/poa/members-binding", nil, map[string]string{"members": "members", "ledger": "ledger"})
		node := p["node"].(map[string]any)["deps"].(map[string]any)
		node["resources"] = append([]string{g.Name("members-binding")}, node["resources"].([]string)...)
	}
	if mf.Profile == shard.C1Profile {
		p["vote-log"] = g.Plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(dir, "c1.db")}, nil)
		deps := map[string]string{"protocol": "protocol", "ledger": "ledger", "importer": "importer", "journal": "vote-log", "peers": "network", "router": "router"}
		if member != "" {
			deps["signer"] = "signer"
			deps["sealer"] = "producer"
		}
		p["finalizer"] = g.Plugin("protocol/composed/c1/host", nil, deps)
		node := p["node"].(map[string]any)["deps"].(map[string]any)
		resources := node["resources"].([]string)
		// Network and router must serve recovery requests before business opens.
		node["resources"] = append(resources[:len(resources)-1], g.Name("finalizer"), g.Name("api"))
		node["workers"] = append(node["workers"].([]string), g.Name("finalizer"))
	}
	// Contracts (contract-vm.md): deploy and call transactions run in
	// contract/vm against the block journal. Requests and pool entries must
	// fit a compressed deploy package.
	if mf.Contracts.Runtime == shard.ContractRuntime {
		model := p["model"].(map[string]any)
		deps := map[string]any{}
		for k, v := range model["deps"].(map[string]string) {
			deps[k] = v
		}
		deps["contracts"], deps["journals"] = g.Name("contracts"), g.Name("journals")
		model["deps"] = deps
		p["contracts"] = g.Plugin("contract/vm", map[string]any{"cacheDir": filepath.Join(dir, "contract-cache")}, nil)
		p["journals"] = g.Plugin("storage/journal", nil, nil)
		p["api-query"].(map[string]any)["config"] = map[string]any{"maxTransactionBytes": account.MaxContractTransactionBytes}
		p["api"].(map[string]any)["config"].(map[string]any)["maxRequestBytes"] = 5 << 20
	}
	return nil
}

func defaultPolicy(m *shard.Manifest) shard.NodePolicy {
	return shard.NodePolicy{
		PoolTransactions: 4 * m.Limits.MaxBlockTransactions,
		PoolBytes:        32 << 20,
		PerSender:        256,
		SyncInterval:     "100ms",
		ConsensusTick:    "100ms",
		BuildTime:        fmt.Sprintf("%dms", m.SlotSeconds*400),
	}
}

func init() {
	pluginkit.Register("shard/profile/"+shard.C1Profile, func() (*shard.Profile, error) { return NewProfile(), nil })
	pluginkit.Register("shard/profile/"+shard.DefaultProfile, func() (*shard.Profile, error) { return NewProfile(), nil })
}

// NewProfile returns a fresh profile for each platform plan.
func NewProfile() *shard.Profile {
	return &shard.Profile{
		OpenGenesis:    openAccountGenesis,
		ConfigureChain: configureAccountChain,
		Policy:         defaultPolicy,
		Plugins: shard.NodePlugins{
			Hub:              "replication/neighbor/hub",
			Topology:         "shard/topology",
			Registry:         "model/account/shard-registry",
			Expander:         "shard/expander",
			Verifier:         "keystore/ed25519/verifier",
			Secret:           "keystore/secret/env",
			Keys:             "keystore/encrypted-file",
			Identity:         "network/identity",
			Signer:           "keystore/signer",
			Capabilities:     "node/capabilities",
			Group:            "node/group",
			Application:      "node/application",
			Backend:          "storage/backend/bolt",
			Metrics:          "api/metrics",
			Ledger:           "storage/kv",
			Pool:             "mempool/memory",
			Executor:         "protocol/composed/executor",
			Selector:         "builder/selector/fifo",
			Builder:          "builder/basic",
			Coordinator:      "node/coordinator",
			Network:          "network/libp2p",
			Importer:         "replication/importer",
			Router:           "network/router",
			Sync:             "replication/sync",
			Consensus:        "consensus/authority",
			Query:            "api/query",
			ModelAPI:         "api/http/account",
			Ops:              "api/http/ops",
			HTTP:             "api/http",
			Placeholder:      "protocol/composed/poa/placeholder",
			Node:             "node/default",
			NeighborVerifier: "protocol/composed/poa/neighbor-verifier",
			Neighbors:        "replication/neighbor",
			Height:           "api/height",
			NeighborAPI:      "replication/neighbor/server",
		},
	}
}
