package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/shard"
	"gopkg.in/yaml.v3"
)

// Node holds the local, non-consensus settings of one member's process. Every
// consensus parameter comes from the manifest.
type Node struct {
	Directory string   // keys/ and chain.db live here
	P2P       string   // libp2p listen multiaddr
	API       string   // HTTP listen host:port
	Seeds     []string // full multiaddrs with /p2p/<peer ID>
	// Neighbors maps each neighbor shard onto its members' API base URLs
	// (http://host:port); the node reads neighbor blocks from them (D10).
	Neighbors map[uint32][]string
	// Experiment selects a node-local experiment graph ("" for none).
	// "s5x": the root shard gates votes on child signer support, non-root
	// shards stop voting and track finality from signer majority plus the
	// root's finalized anchor (protocol/composed/poa SupportFinality). It
	// changes no manifest field and no chain identity.
	// "s5x-bs2p": as s5x, and the root finalizes with two-phase block
	// signatures (choice-bs2p + block-voter) instead of vote messages; its
	// choice ID gives the root an experiment-only genesis binding.
	// "s5x-bs2p-ph[:N]": as s5x-bs2p, and missed slots on every shard get
	// deterministic unsigned placeholders instead of timeout-certificate
	// fills (no timeout votes); the root accepts at most N consecutive.
	Experiment string
}

// Production policy for one shard member, sized from protocol.md §13:
// 1,000 TPS × 2 s = 2,000 tx/block; pool holds ≥ 4 blocks of the cap.
type policy struct {
	PoolTransactions int
	PoolBytes        int
	PerSender        int
	SyncInterval     string
	ConsensusTick    string
	// BuildTime bounds block building to 40% of the slot so the producer
	// seals and broadcasts inside it (shard 04).
	BuildTime string
}

func defaultPolicy(m *shard.Manifest) policy {
	return policy{
		PoolTransactions: 4 * m.Limits.MaxBlockTransactions,
		PoolBytes:        32 << 20,
		PerSender:        256,
		SyncInterval:     "100ms",
		ConsensusTick:    "100ms",
		BuildTime:        fmt.Sprintf("%dms", m.SlotSeconds*400),
	}
}

func plugin(use string, config, deps any) map[string]any {
	p := map[string]any{"use": use}
	if config != nil {
		p["config"] = config
	}
	if deps != nil {
		p["deps"] = deps
	}
	return p
}

func m(kv ...string) map[string]string {
	out := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

// Graph builds the plugin graph for member of shard id.
func Graph(mf *shard.Manifest, id uint32, member string, n Node) (map[string]any, error) {
	s, e := mf.Shard(id)
	if e != nil {
		return nil, e
	}
	if _, e = s.Member(member); e != nil {
		return nil, e
	}
	if n.Seeds == nil {
		n.Seeds = []string{}
	}
	pol := defaultPolicy(mf)
	network := mf.Network(id)
	p := map[string]any{
		"model":       plugin("model/account", map[string]any{"allocations": s.AssetAllocations(), "fees": feeTable(s)}, m("signatures", "verifier")),
		"members":     plugin("protocol/composed/poa/members", map[string]any{"members": s.Validators()}, nil),
		"verifier":    plugin("keystore/ed25519/verifier", nil, nil),
		"rule":        plugin("protocol/composed/poa/rules", map[string]any{"genesisTime": mf.GenesisTime, "slotSeconds": mf.SlotSeconds, "evidenceFile": filepath.Join(n.Directory, "block-evidence.jsonl")}, m("members", "members", "verifier", "verifier")),
		"choice":      plugin("protocol/composed/poa/choice", nil, m("members", "members", "verifier", "verifier")),
		"protocol":    plugin("protocol/composed", map[string]any{"network": network, "genesisTime": mf.GenesisTime, "producer": hex.EncodeToString([]byte(member)), "stateCommitment": mf.StateCommitment}, m("model", "model", "rule", "rule", "choice", "choice")),
		"backend":     plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(n.Directory, "chain.db")}, nil),
		"metrics":     plugin("api/metrics", nil, nil),
		"ledger":      plugin("storage/kv", nil, m("protocol", "protocol", "backend", "backend", "observer", "metrics")),
		"pool":        plugin("mempool/memory", map[string]any{"maxTransactions": pol.PoolTransactions, "maxBytes": pol.PoolBytes, "maxPerSender": pol.PerSender, "nonceWindow": pol.PerSender}, m("protocol", "protocol", "ledger", "ledger", "observer", "metrics")),
		"executor":    plugin("protocol/composed/executor", nil, m("protocol", "protocol", "history", "ledger")),
		"selector":    plugin("builder/selector/fifo", nil, m("protocol", "protocol")),
		"builder":     plugin("builder/basic", map[string]any{"maxTransactionBytes": mf.Limits.MaxBlockBytes, "maxTransactions": mf.Limits.MaxBlockTransactions, "maxBuildTime": pol.BuildTime}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "executor", "executor", "selector", "selector")),
		"host":        plugin("node/coordinator", nil, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "executor", "executor", "pool", "pool")),
		"key-secret":  plugin("keystore/secret/env", map[string]any{"environment": "GOCHAINKIT_KEYSTORE_PASSWORD"}, nil),
		"keys":        plugin("keystore/encrypted-file", map[string]any{"directory": filepath.Join(n.Directory, "keys")}, m("secret", "key-secret")),
		"signer":      plugin("keystore/signer", map[string]any{"keyID": consensusKey, "unlocked": true}, m("store", "keys")),
		"producer":    plugin("protocol/composed/poa/sealer", map[string]any{"slotFile": filepath.Join(n.Directory, "sealer-slot.json")}, m("rule", "rule", "signer", "signer", "observer", "metrics")),
		"voter":       plugin("protocol/composed/poa/voter", map[string]any{"lockFile": filepath.Join(n.Directory, "vote-lock.json"), "evidenceFile": filepath.Join(n.Directory, "evidence.jsonl")}, m("choice", "choice", "ledger", "ledger", "router", "router", "signer", "signer", "rules", "rule", "inputs", "protocol")),
		"identity":    plugin("network/identity", map[string]any{"keyID": p2pKey}, m("store", "keys")),
		"network":     plugin("network/libp2p", map[string]any{"listen": []string{n.P2P}, "seeds": n.Seeds}, m("protocol", "protocol", "identity", "identity")),
		"importer":    plugin("replication/importer", nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "pool", "pool", "observer", "metrics")),
		"router":      plugin("network/router", map[string]any{}, m("network", "network")),
		"replication": plugin("replication/sync", map[string]any{"interval": pol.SyncInterval}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "network", "network", "router", "router", "importer", "importer", "observer", "metrics")),
		"consensus":   plugin("consensus/authority", map[string]any{"interval": pol.ConsensusTick}, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "importer", "importer", "replication", "replication", "producer", "producer")),
		"api-query":   plugin("api/query", nil, m("protocol", "protocol", "ledger", "ledger", "pool", "pool")),
		"api-model":   plugin("api/http/account", nil, m("protocol", "protocol", "query", "api-query")),
		"api-ops":     plugin("api/http/ops", nil, map[string]any{"capabilities": "capability-snapshot", "ledger": "ledger", "pool": "pool", "network": "network", "height": "protocol", "metrics": "metrics", "storage": []string{"backend"}}),
		"api":         plugin("api/http", map[string]any{"listen": n.API}, map[string]any{"query": "api-query", "network": "network", "modules": []string{"api-model"}, "observer": "metrics"}),
		"node":        plugin("node/default", map[string]any{"shutdownTimeout": "5s"}, map[string]any{"ledger": "ledger", "host": "host", "consensus": "consensus", "resources": []string{"network", "router", "api"}, "workers": []string{"api", "voter"}}),
	}
	// Shard mode (protocol.md D4–D8, cross-shard.md D9–D11): the model
	// rejects misdirected transactions, sends cross-shard transfers to its
	// neighbors and credits theirs from each block's neighbor input. There
	// is no claim verifier: claims are invalid under the neighbor protocol.
	if cfg := shardConfig(mf, id); cfg != nil {
		p["model"] = plugin("model/account", map[string]any{"allocations": s.AssetAllocations(), "fees": feeTable(s), "shard": map[string]any{"platform": cfg.Platform, "id": cfg.ID, "count": cfg.Count}}, m("signatures", "verifier"))
		if e := neighborGraph(p, mf, id, n); e != nil {
			return nil, e
		}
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
		deps["contracts"], deps["journals"] = "contracts", "journals"
		model["deps"] = deps
		p["contracts"] = plugin("contract/vm", map[string]any{"cacheDir": filepath.Join(n.Directory, "contract-cache")}, nil)
		p["journals"] = plugin("storage/journal", nil, nil)
		p["api-query"].(map[string]any)["config"] = map[string]any{"maxTransactionBytes": account.MaxContractTransactionBytes}
		p["api"].(map[string]any)["config"].(map[string]any)["maxRequestBytes"] = 5 << 20
	}
	sources := []string{"ledger", "pool", "importer", "replication", "producer", "api"}
	p["capability-snapshot"] = plugin("node/capabilities", map[string]any{"names": sources}, map[string]any{"sources": sources})
	p["main"] = plugin("node/application", nil, map[string]any{"capabilities": "api-ops", "node": "node", "apis": []string{"api"}, "networks": []string{"network"}})
	return p, nil
}

// neighborGraph enables the neighbor-reference protocol on a shard node
// (protocol.md D3, cross-shard.md D10): the protocol binds its layout and
// resolves references through replication/neighbor, which verifies neighbor
// headers with the PoA neighbor verifier, archives them in neighbor.db and
// prefetches from the neighbors' members. The node serves its own chain and
// that archive on the read-only /v1/shards/{id}/... routes.
func neighborGraph(p map[string]any, mf *shard.Manifest, id uint32, n Node) error {
	layouts, raws, e := neighborIdentities(mf, n.Experiment)
	if e != nil {
		return e
	}
	self := layouts[id]
	var shards []map[string]any
	endpoints := map[string][]string{}
	for _, nb := range mf.Neighbors(id) {
		urls := n.Neighbors[nb]
		if len(urls) == 0 {
			return fmt.Errorf("shard %d: no API endpoints for neighbor shard %d", id, nb)
		}
		endpoints[fmt.Sprint(nb)] = urls
		entry := map[string]any{"layout": layouts[nb], "members": mf.Shards[nb].Validators(), "genesis": raws[nb]}
		if rootBS2P(n.Experiment, nb) {
			entry["rule"] = "bs2p"
		}
		if ph, _ := placeholders(n.Experiment, nb); ph {
			entry["placeholders"] = true
		}
		shards = append(shards, entry)
	}
	proto := p["protocol"].(map[string]any)
	proto["config"].(map[string]any)["shard"] = self
	proto["deps"].(map[string]string)["references"] = "neighbors"
	p["neighbor-verifier"] = plugin("protocol/composed/poa/neighbor-verifier", map[string]any{"genesisTime": mf.GenesisTime, "slotSeconds": mf.SlotSeconds, "shards": shards}, m("verifier", "verifier"))
	p["neighbor-backend"] = plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(n.Directory, "neighbor.db")}, nil)
	p["neighbors"] = plugin("replication/neighbor", map[string]any{"layout": self, "endpoints": endpoints, "evidenceFile": filepath.Join(n.Directory, "neighbor-halt.jsonl")}, m("verifier", "neighbor-verifier", "backend", "neighbor-backend"))
	// Linked rollback (consensus.md §6.2): rewinds the ledger when a
	// neighbor replaces a referenced branch and re-pools displaced
	// transactions; rebuilding is ordinary production under timeouts.
	p["rollback"] = plugin("replication/neighbor/rollback", nil, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "observer", "metrics"))
	p["api-height"] = plugin("api/height", nil, m("protocol", "protocol", "ledger", "ledger"))
	p["api-neighbor"] = plugin("replication/neighbor/server", map[string]any{"shard": id}, m("protocol", "protocol", "ledger", "ledger", "heights", "api-height", "neighbors", "neighbors"))
	api := p["api"].(map[string]any)["deps"].(map[string]any)
	api["modules"] = append(api["modules"].([]string), "api-neighbor")
	node := p["node"].(map[string]any)["deps"].(map[string]any)
	node["resources"] = append([]string{"neighbors"}, node["resources"].([]string)...)
	node["workers"] = append(node["workers"].([]string), "neighbors", "rollback")
	if n.Experiment == "s5x" || strings.HasPrefix(n.Experiment, "s5x-bs2p") {
		voter := p["voter"].(map[string]any)["config"].(map[string]any)
		majority := len(mf.Shards[id].Validators())/2 + 1
		switch {
		case rootBS2P(n.Experiment, id):
			// Votes ride in block signatures; the vote-message voter only
			// keeps timeouts. The protocol uses BlockVotes, the voter keeps
			// its standard choice for timeout certificates.
			voter["noVotes"] = true
			p["choice-bs2p"] = plugin("protocol/composed/poa/choice-bs2p", nil, m("members", "members", "verifier", "verifier"))
			p["protocol"].(map[string]any)["deps"].(map[string]string)["choice"] = "choice-bs2p"
			p["block-voter"] = plugin("protocol/composed/poa/block-voter", map[string]any{"lockFile": filepath.Join(n.Directory, "block-lock.json"), "majority": majority}, m("choice", "choice-bs2p", "ledger", "ledger", "signer", "signer", "inputs", "protocol"))
			node["workers"] = append(node["workers"].([]string), "block-voter")
			// S5.6: a linked rollback never deletes the block a vote lock
			// targets (ErrLockConflict); the voter names it.
			p["rollback"].(map[string]any)["deps"].(map[string]string)["locks"] = "block-voter"
		case id == 0:
			voter["gating"], voter["majority"] = "support", majority
		default:
			voter["noVotes"] = true
			p["support-finality"] = plugin("protocol/composed/poa/support-finality", map[string]any{"majority": majority, "parent": mf.Neighbors(id)[0]}, m("protocol", "protocol", "ledger", "ledger", "parent", "neighbors"))
			node["workers"] = append(node["workers"].([]string), "support-finality")
			api["modules"] = append(api["modules"].([]string), "support-finality")
		}
		if ph, phCap := placeholders(n.Experiment, id); ph {
			rule := p["rule"].(map[string]any)["config"].(map[string]any)
			rule["placeholders"] = true
			if phCap > 0 {
				rule["placeholderCap"] = phCap
			}
			voter["noTimeouts"] = true
			p["placeholder"] = plugin("protocol/composed/poa/placeholder", nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "importer", "importer", "rule", "rule"))
			node["workers"] = append(node["workers"].([]string), "placeholder")
		}
	}
	return nil
}

// neighborIdentities returns every shard's layout and the neighbor encoding
// of its genesis block.
func neighborIdentities(mf *shard.Manifest, experiment string) ([]*shardcap.Layout, [][]byte, error) {
	layouts, e := layoutsFor(mf, experiment)
	if e != nil {
		return nil, nil, e
	}
	contracts, done, e := contractConfig(mf)
	if e != nil {
		return nil, nil, e
	}
	defer done()
	raws := make([][]byte, len(layouts))
	for i, l := range layouts {
		g, e := genesis(mf, &mf.Shards[i], l, contracts, experiment)
		if e != nil {
			return nil, nil, e
		}
		if raws[i], e = composed.EncodeNeighbor(g); e != nil {
			return nil, nil, e
		}
	}
	return layouts, raws, nil
}

// GraphYAML renders a graph through JSON first, so byte slices and fixed
// arrays take exactly the shapes the plugin decoders read.
func GraphYAML(mf *shard.Manifest, id uint32, member string, n Node) ([]byte, error) {
	g, e := Graph(mf, id, member, n)
	if e != nil {
		return nil, e
	}
	raw, e := json.Marshal(g)
	if e != nil {
		return nil, e
	}
	var plain any
	if e = json.Unmarshal(raw, &plain); e != nil {
		return nil, e
	}
	header := fmt.Sprintf("# Generated by gochainkit-shard from platform manifest %s, shard %d, member %s.\n# Consensus parameters come from the manifest; edit only local paths and endpoints.\n", hexID(mf), id, member)
	body, e := yaml.Marshal(plain)
	return append([]byte(header), body...), e
}

func hexID(mf *shard.Manifest) string {
	id := mf.PlatformID()
	return hex.EncodeToString(id[:])
}
