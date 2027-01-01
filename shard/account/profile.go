// Package account assembles account chains with PoA consensus.
package account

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
	_ "github.com/lengzhao/GoChainKit/contract"
	_ "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/account/sourcequeue"
	_ "github.com/lengzhao/GoChainKit/storage/journal"
	"github.com/lengzhao/pluginkit/build"
)

// ModelFees is shard s's model fee table: the manifest entry from height 0,
// none when the manifest sets no fees. Fees are consensus rules and enter
// the genesis binding.
func ModelFees(s *shard.Shard) account.FeeTable {
	if s.Dynamic != nil || s.Fees == (shard.Fees{}) {
		return nil
	}
	return account.FeeTable{{GasPrice: s.Fees.GasPrice}}
}

// ChainConfig is the model/account shard setting, including root-only
// networks. The root also hosts the management contract, configured from the
// platform constants and the initial (slot 0) shards only, so registering a
// shard never changes the root's own genesis.
func (a Assembly) ChainConfig(mf *shard.Manifest, id uint64) *account.ShardConfig {
	pid := mf.PlatformID()
	c := &account.ShardConfig{Platform: pid[:], ID: id}
	if id == system.RootShard {
		mg := &system.Management{CheckpointSlots: mf.CheckpointSlots, LastSlot: uint64((1<<63 - 1 - mf.GenesisTime) / mf.SlotSeconds), Governor: assetcap.Address(mf.Management.Governor), CreateFee: mf.Management.CreateFee, PublicitySlots: mf.Management.PublicitySlots, Members: len(mf.Shards[0].Members),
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
		if a.Finality != nil {
			a.Finality.ConfigureManagement(mg)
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

// chainSettings supplies identical consensus inputs to offline genesis and node graphs.
func (a Assembly) chainSettings(mf *shard.Manifest, s *shard.Shard) (account.Config, poa.Config, error) {
	gt, e := mf.ChainGenesisTime(s)
	if e != nil {
		return account.Config{}, poa.Config{}, e
	}
	var startup uint64
	if !s.Initial() {
		startup = 2 * mf.Delay()
	}
	return account.Config{Network: mf.Network(s.ID), Allocations: s.AssetAllocations(), Shard: a.ChainConfig(mf, s.ID), Fees: ModelFees(s)}, poa.Config{GenesisTime: gt, SlotSeconds: mf.SlotSeconds, PlaceholderBlocks: true, Startup: startup}, nil
}

func (a Assembly) openAccountGenesis(profile *shard.Profile, mf *shard.Manifest) (shard.GenesisBuilder, func(), error) {
	var dir string
	var done func()
	if mf.Contracts.Runtime == shard.ContractRuntime {
		tmp, err := os.MkdirTemp("", "gck-genesis-")
		if err != nil {
			return nil, nil, err
		}
		dir = tmp
		done = func() { _ = os.RemoveAll(tmp) }
	}
	return func(s *shard.Shard, l *shardcap.Layout) (shard.Genesis, error) {
		var result shard.Genesis
		g := shard.GraphScope{}
		graph := map[string]any{"verifier": g.Plugin(profile.Plugins.Verifier, nil, nil)}
		if a.Finality != nil {
			var config any
			if profile.HubConfig != nil {
				var err error
				config, err = profile.HubConfig(shard.VerifyFull)
				if err != nil {
					return result, err
				}
			}
			graph["neighbor-hub"] = g.Plugin(profile.Plugins.Hub, config, nil)
		}
		if err := a.protocolGraph(g, graph, &shard.NodeParts{}, mf, s, "", dir, true); err != nil {
			return result, err
		}
		raw, err := json.Marshal(graph)
		if err != nil {
			return result, err
		}
		var cfg map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err = dec.Decode(&cfg); err != nil {
			return result, err
		}
		err = build.WithRoot[composed.GenesisBuilder](context.Background(), cfg, "protocol", func(ctx context.Context, genesis composed.GenesisBuilder) error {
			env, err := genesis(ctx, l)
			if err != nil {
				return err
			}
			neighbor, err := composed.EncodeNeighbor(env)
			if err != nil {
				return err
			}
			result = shard.Genesis{ID: env.ID(), Timestamp: env.Header.Timestamp, Binding: bytes.Clone(env.Header.Binding), Neighbor: neighbor}
			return nil
		})
		return result, err
	}, done, nil
}

func (a Assembly) configureChoice(g shard.GraphScope, p map[string]any, mf *shard.Manifest) {
	p["choice"] = g.Plugin("protocol/composed/poa/choice", nil, map[string]string{"members": "members", "verifier": "verifier"})
	if a.Finality != nil {
		a.Finality.WrapChoice(g, p, mf)
	}
}

// protocolGraph supplies the same identity-bearing plugins to offline and live roots.
func (a Assembly) protocolGraph(g shard.GraphScope, p map[string]any, parts *shard.NodeParts, mf *shard.Manifest, s *shard.Shard, member, dir string, offline bool) error {
	modelCfg, rc, e := a.chainSettings(mf, s)
	if e != nil {
		return e
	}
	gt, network := rc.GenesisTime, modelCfg.Network

	p["members"] = membersPlugin(g, mf, s)
	evidence := ""
	if !offline {
		evidence = filepath.Join(dir, "block-evidence.cborseq")
	}
	p["rule"] = g.Plugin("protocol/composed/poa/rules", map[string]any{"genesisTime": gt, "slotSeconds": rc.SlotSeconds, "placeholderBlocks": rc.PlaceholderBlocks, "startup": rc.Startup, "evidenceFile": evidence}, map[string]string{"members": "members", "verifier": "verifier"})
	a.configureChoice(g, p, mf)
	root := "protocol/composed"
	if offline {
		root = "protocol/composed/genesis"
	}
	deps := map[string]string{"model": "model", "rule": "rule", "choice": "choice"}
	if parts.References != "" {
		deps["references"] = parts.References
	}
	if parts.Topology != "" {
		deps["topology"] = parts.Topology
	}
	p["protocol"] = g.Plugin(root, map[string]any{"shard": parts.Layout, "network": network, "genesisTime": gt, "producer": hex.EncodeToString([]byte(member)), "stateCommitment": mf.StateCommitment}, deps)
	modelDeps := map[string]string{"signatures": "verifier"}
	if mf.Contracts.Runtime == shard.ContractRuntime {
		modelDeps["contracts"] = "contracts"
		modelDeps["journals"] = "journals"
	}
	cfg := map[string]any{"allocations": modelCfg.Allocations, "fees": modelCfg.Fees, "shard": modelCfg.Shard}
	if mf.Contracts.Runtime == shard.ContractRuntime {
		cfg["gas"] = map[string]any{"objectBlockSeconds": mf.SlotSeconds}
	}
	if d := s.Dynamic; d != nil {
		p["pricing"] = g.Plugin("fee/dynamic", map[string]any{"initial": s.Fees.GasPrice, "min": d.Min, "max": d.Max, "maxTransactions": mf.Limits.MaxBlockTransactions}, nil)
		modelDeps["pricing"] = "pricing"
	}
	if s.SPCTransfers {
		cfg["spcTransfers"] = true
	}
	if s.SPCContracts {
		cfg["spcContracts"] = true
	}
	if w := mf.Contracts.SourceWindow; w != 0 {
		src := account.DefaultSourceConfig(w)
		cfg["source"] = src
		compiler, runtime := fmt.Sprintf("%x", src.Compiler), fmt.Sprintf("%x", src.Runtime)
		builder := "source-builder"
		if a.SourceBuilder != nil {
			builder = a.SourceBuilder(g, p, compiler, runtime)
			if builder == "" || p[builder] == nil {
				return fmt.Errorf("unknown source builder %q", builder)
			}
		} else {
			p[builder] = g.Plugin("shard/account/docker", sourcequeue.DockerConfig{Compiler: compiler, Runtime: runtime}, nil)
		}
		p["source-builds"] = g.Plugin("shard/account/buildqueue", sourcequeue.Config{Limit: int(src.MaxSourceBytes), Workers: 1, MaxRecords: 4096, Timeout: "90s", Retry: "1s"}, map[string]string{"builder": builder})
		p["sourcequeue"] = g.Plugin("shard/account/sourcequeue", nil, map[string]string{"queue": "source-builds"})
		parts.BeforeLedger = append(parts.BeforeLedger, "source-builds")
		parts.CapabilitySources = append(parts.CapabilitySources, "sourcequeue")
		modelDeps["resolver"] = "sourcequeue"
	}
	p["model"] = g.Plugin("model/account", cfg, modelDeps)
	// Contracts (contract-vm.md): deploy and call transactions run in
	// contract/vm against the block journal. Requests and pool entries must
	// fit a compressed deploy package.
	if mf.Contracts.Runtime == shard.ContractRuntime {
		vm := map[string]any{"cacheDir": filepath.Join(dir, "contract-cache")}
		if cost := mf.Contracts.CrossSendGas; cost != 0 {
			vm["crossSendGas"] = cost
		}
		if cost := mf.Contracts.CrossByteGas; cost != 0 {
			vm["crossByteGas"] = cost
		}
		if size := mf.Contracts.CrossMaxInput; size != 0 {
			vm["crossMaxInput"] = size
		}
		p["contracts"] = g.Plugin("contract/vm", vm, nil)
		p["journals"] = g.Plugin("storage/journal", nil, nil)
		parts.MaxTransactionBytes, parts.MaxRequestBytes = account.MaxContractTransactionBytes, 5<<20
	}
	return nil
}

func (a Assembly) configureAccountChain(g shard.GraphScope, p map[string]any, parts *shard.NodeParts, mf *shard.Manifest, s *shard.Shard, member, dir string) error {
	if err := a.protocolGraph(g, p, parts, mf, s, member, dir, false); err != nil {
		return err
	}
	// Signing is separate from verification: only the shard's own members
	// assemble its sealer; everyone else validates and follows.
	if member != "" {
		if e := shard.Signs(mf, s, member); e != nil {
			return e
		}
		p["producer"] = g.Plugin("protocol/composed/poa/sealer", map[string]any{"slotFile": filepath.Join(dir, "sealer-slot.cbor")}, map[string]string{"rule": "rule", "signer": "signer", "observer": "metrics"})
		parts.Producer = "producer"
	}
	// governed members read the state after each block's parent from the
	// ledger, which itself depends on the protocol: a node resource binds
	// them once both exist.
	if shard.Governed(mf) || !s.Initial() {
		p["members-binding"] = g.Plugin("protocol/composed/poa/members-binding", nil, map[string]string{"members": "members", "ledger": "ledger"})
		parts.Bindings = append(parts.Bindings, "members-binding")
	}
	if a.Finality != nil {
		a.Finality.Finalizer(g, p, parts, member, dir)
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

// Assembly shares the account model, PoA slot rules and graph between profiles.
type Assembly struct {
	Finality Finality
	// SourceBuilder installs local build plugins for genesis and live graphs.
	// Return an unqualified role implementing buildqueue.Builder for these digests.
	// A nil hook selects the pinned Docker worker.
	SourceBuilder func(g shard.GraphScope, plugins map[string]any, compiler, runtime string) string
}

// Finality binds consensus choice, runtime and governance as one profile decision.
type Finality interface {
	WrapChoice(shard.GraphScope, map[string]any, *shard.Manifest)
	Finalizer(shard.GraphScope, map[string]any, *shard.NodeParts, string, string)
	ConfigureManagement(*system.Management)
}

// NewProfile returns a fresh profile for each platform plan.
func (a Assembly) NewProfile() *shard.Profile {
	return &shard.Profile{
		OpenGenesis:    a.openAccountGenesis,
		ConfigureChain: a.configureAccountChain,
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
			Pool:             "mempool/persistent",
			PoolBackend:      "storage/backend/bolt",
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
			HeightAPI:        "api/http/height",
			NeighborAPI:      "replication/neighbor/server",
		},
	}
}

// ValidatePoAPublicity reserves one block plus a quorum of descendants.
// Otherwise even uninterrupted production cannot advance the initial horizon.
func ValidatePoAPublicity(n int, slots uint64) error {
	if min := poa.Quorum(n) + 1; slots < uint64(min) {
		return fmt.Errorf("account-poa: publicitySlots must be at least %d for %d validators (got %d)", min, n, slots)
	}
	return nil
}
