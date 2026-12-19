package shard

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"gopkg.in/yaml.v3"
)

// Keystore entries of a member: the consensus signing key and the libp2p
// identity, both in <directory>/keys.
const (
	ConsensusKey = "consensus"
	P2PKey       = "p2p"
)

// Verification modes (docs/sharding/2026-12-16-architecture.md §1).
const (
	// VerifyFull executes every shard in parallel and confirms neighbors from
	// the local, fully validated history. It is the default.
	VerifyFull = "full"
	// VerifyLocal executes only the member's shard, keeps verified neighbor
	// headers and messages and checks references with trusted full nodes.
	VerifyLocal = "local"
)

// Node holds the local, non-consensus settings of one member's process. Every
// consensus parameter comes from the manifest.
type Node struct {
	Directory string   // keys/ and chain.db live here
	P2P       string   // libp2p listen multiaddr
	API       string   // HTTP listen host:port
	Seeds     []string // full multiaddrs with /p2p/<peer ID>
	// Verify is VerifyFull (default) or VerifyLocal.
	Verify string
	// Neighbors maps each neighbor shard onto its members' API base URLs
	// (http://host:port); a local-verification node reads neighbor blocks
	// from them (D10).
	Neighbors map[uint64][]string
	// Trusted maps each neighbor shard onto trusted full nodes' API base
	// URLs for that shard (local verification only).
	Trusted map[uint64][]string
	// Follow holds a full-verification node's listen addresses and seeds of
	// every other shard it executes without signing.
	Follow map[uint64]Endpoint
	// Expand is where a full-verification node runs the shards the root
	// registers while it runs (root-management.md §3).
	Expand Expand
}

// Expand allocates listen ports to shards adopted at run time: the shard
// registered k-th (from 0, in root registration order) listens on each base
// port + k, and seeds the other nodes' bases + k.
type Expand struct {
	P2P   string   `json:"p2p"`             // /ip4/<host>/tcp/<base port>
	API   string   `json:"api"`             // <host>:<base port>
	Seeds []string `json:"seeds,omitempty"` // /ip4/<host>/tcp/<base port>/p2p/<peer ID>
}

// Endpoint is where one shard of a full-verification node listens.
type Endpoint struct {
	P2P   string   `json:"p2p"`
	API   string   `json:"api"`
	Seeds []string `json:"seeds"`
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

func defaultPolicy(m *Manifest) policy {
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

// Graph builds the plugin graph for member of shard id. A plain chain or a
// one-shard platform (root-only included) runs that shard only; it binds its
// layout but assembles no neighbor module until a child is registered.
// With several shards the default is full verification: every shard runs in
// this process with its own ledger, pool, executor, sync and API, neighbors
// are read from the local ledgers, and only the member's shard and shards
// whose manifest lists member get a signer, producer and voter. On governed
// shards member need not be in the manifest (Signs). Local verification runs the
// member's shard against remote neighbor data and trusted full nodes.
func Graph(mf *Manifest, id uint64, member string, n Node) (map[string]any, error) {
	s, e := mf.Shard(id)
	if e != nil {
		return nil, e
	}
	if e = Signs(mf, s, member); e != nil {
		return nil, e
	}
	if n.Verify == "" {
		n.Verify = VerifyFull
	}
	if n.Verify != VerifyFull && n.Verify != VerifyLocal {
		return nil, fmt.Errorf("verify mode %q: want %s or %s", n.Verify, VerifyFull, VerifyLocal)
	}
	if n.Verify == VerifyLocal {
		p, e := shardGraph(mf, id, member, n.Directory, Endpoint{n.P2P, n.API, n.Seeds})
		if e != nil {
			return nil, e
		}
		if e := neighborGraph(p, mf, id, n.Directory, n.Neighbors, n.Trusted, false); e != nil {
			return nil, e
		}
		application(p, "", []string{""})
		return p, nil
	}
	if len(n.Trusted) > 0 {
		return nil, fmt.Errorf("trusted nodes need local verification")
	}
	p := map[string]any{}
	var prefixes []string
	endpoints := map[string]string{}
	for _, j := range mf.IDs() {
		ep, dir, signer := Endpoint{n.P2P, n.API, n.Seeds}, n.Directory, ""
		if j != id {
			f, ok := n.Follow[j]
			if !ok {
				return nil, fmt.Errorf("full verification: no endpoints for shard %d", j)
			}
			ep, dir = f, filepath.Join(n.Directory, "shards", fmt.Sprint(j))
		}
		endpoints[fmt.Sprint(j)] = ep.API
		// The member signs its own shard (a candidate once elected) and
		// any other shard whose genesis set lists it.
		if sj, _ := mf.Shard(j); j == id || sj != nil && listed(sj, member) {
			signer = member
		}
		sub, e := shardGraph(mf, j, signer, dir, ep)
		if e != nil {
			return nil, e
		}
		pre := ShardPrefix(j)
		if e := neighborGraph(sub, mf, j, dir, nil, nil, true); e != nil {
			return nil, e
		}
		for k, v := range rename(sub, pre) {
			p[k] = v
		}
		prefixes = append(prefixes, pre)
	}
	for k, v := range shared(mf, id, member, n.Directory) {
		p[k] = v
	}
	p["neighbor-hub"] = plugin("replication/neighbor/hub", nil, nil)
	manifest, e := mf.Marshal()
	if e != nil {
		return nil, e
	}
	// Registrations of finalized root blocks grow the topology of every
	// shard; the expander assembles the shards they create (§3).
	p["topology"] = plugin("shard/topology", map[string]any{"manifest": string(manifest), "file": filepath.Join(n.Directory, "topology.json")}, nil)
	root := ShardPrefix(1)
	p["expander"] = plugin("shard/expander", map[string]any{"directory": n.Directory, "endpoints": endpoints, "expand": n.Expand},
		m("topology", "topology", "root", root+"ledger", "protocol", root+"protocol", "hub", "neighbor-hub"))
	rootAPI := p[root+"api"].(map[string]any)["deps"].(map[string]any)
	rootAPI["modules"] = append(rootAPI["modules"].([]string), "expander")
	rootNode := p[root+"node"].(map[string]any)["deps"].(map[string]any)
	rootNode["workers"] = append(rootNode["workers"].([]string), "expander")
	for _, pre := range prefixes {
		if pre != ShardPrefix(id) {
			delete(p, pre+"api-ops") // the process reports its own shard
		}
	}
	if len(n.Follow) != len(mf.Shards)-1 {
		return nil, fmt.Errorf("full verification: follow endpoints for %d shards, platform has %d others", len(n.Follow), len(mf.Shards)-1)
	}
	application(p, ShardPrefix(id), prefixes)
	return p, nil
}

// Signs checks that member may hold a signer for shard s: a genesis member,
// or on a governed shard (elections or stake votes) any other ID. Its sealer and
// voter read the set of every parent from chain state and sign only while
// the set holds its key, so a key outside the manifest starts as a plain
// full verifier and gains (or loses) production with the elected roster.
// With a static set the manifest is final and other IDs are refused.
func Signs(mf *Manifest, s *Shard, member string) error {
	if listed(s, member) || Governed(mf) && member != "" {
		return nil
	}
	_, e := s.Member(member)
	return e
}

func listed(s *Shard, member string) bool {
	_, e := s.Member(member)
	return e == nil
}

func ShardPrefix(id uint64) string { return fmt.Sprintf("s%d-", id) }

// sharedPlugins are process-wide in a full-verification graph: one keystore,
// one p2p identity, one signature verifier.
var sharedPlugins = []string{"verifier", "key-secret", "keys", "identity", "signer", "neighbor-hub", "topology", "expander"}

func shared(mf *Manifest, id uint64, member, dir string) map[string]any {
	p, _ := shardGraph(mf, id, member, dir, Endpoint{})
	out := map[string]any{}
	for _, k := range sharedPlugins {
		if v, ok := p[k]; ok {
			out[k] = v
		}
	}
	return out
}

// rename prefixes every plugin of a shard graph and its references to them,
// leaving the shared plugins alone.
func rename(sub map[string]any, pre string) map[string]any {
	local := map[string]bool{}
	for k := range sub {
		local[k] = !slices.Contains(sharedPlugins, k)
	}
	name := func(v string) string {
		if local[v] {
			return pre + v
		}
		return v
	}
	out := map[string]any{}
	for k, v := range sub {
		if !local[k] {
			continue
		}
		pl := maps.Clone(v.(map[string]any))
		switch d := pl["deps"].(type) {
		case map[string]string:
			nd := map[string]string{}
			for dk, dv := range d {
				nd[dk] = name(dv)
			}
			pl["deps"] = nd
		case map[string]any:
			nd := map[string]any{}
			for dk, dv := range d {
				switch x := dv.(type) {
				case string:
					nd[dk] = name(x)
				case []string:
					l := make([]string, len(x))
					for i, s := range x {
						l[i] = name(s)
					}
					nd[dk] = l
				default:
					nd[dk] = dv
				}
			}
			pl["deps"] = nd
		}
		out[pre+k] = pl
	}
	return out
}

// application adds the process entry: capability report of the member's
// shard (prefix own) and one node per shard prefix.
func application(p map[string]any, own string, prefixes []string) {
	sources := []string{own + "ledger", own + "pool", own + "importer", own + "replication", own + "api"}
	if _, ok := p[own+"producer"]; ok {
		sources = append(sources, own+"producer")
	}
	p["capability-snapshot"] = plugin("node/capabilities", map[string]any{"names": sources}, map[string]any{"sources": sources})
	p[own+"api-ops"].(map[string]any)["deps"].(map[string]any)["capabilities"] = "capability-snapshot"
	var apis, networks, nodes []string
	for _, pre := range prefixes {
		apis, networks, nodes = append(apis, pre+"api"), append(networks, pre+"network"), append(nodes, pre+"node")
	}
	node := nodes[0]
	if len(nodes) > 1 {
		p["node"] = plugin("node/group", nil, map[string]any{"nodes": nodes})
		node = "node"
	}
	p["main"] = plugin("node/application", nil, map[string]any{"capabilities": own + "api-ops", "node": node, "apis": apis, "networks": networks})
}

// shardGraph is one shard's chain: ledger, pool, execution, p2p sync and API.
// member signs for the shard (sealer and voter); empty member follows it.
func shardGraph(mf *Manifest, id uint64, member string, dir string, ep Endpoint) (map[string]any, error) {
	s, e := mf.Shard(id)
	if e != nil {
		return nil, e
	}
	if ep.Seeds == nil {
		ep.Seeds = []string{}
	}
	pol := defaultPolicy(mf)
	gt, e := mf.ChainGenesisTime(s)
	if e != nil {
		return nil, e
	}
	network := mf.Network(id)
	p := map[string]any{
		"members":     membersPlugin(mf, s),
		"verifier":    plugin("keystore/ed25519/verifier", nil, nil),
		"rule":        plugin("protocol/composed/poa/rules", map[string]any{"genesisTime": gt, "slotSeconds": mf.SlotSeconds, "emptyBlocks": true, "evidenceFile": filepath.Join(dir, "block-evidence.jsonl")}, m("members", "members", "verifier", "verifier")),
		"choice":      plugin("protocol/composed/poa/choice", nil, m("members", "members", "verifier", "verifier")),
		"protocol":    plugin("protocol/composed", map[string]any{"network": network, "genesisTime": gt, "producer": hex.EncodeToString([]byte(member)), "stateCommitment": mf.StateCommitment}, m("model", "model", "rule", "rule", "choice", "choice")),
		"backend":     plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(dir, "chain.db")}, nil),
		"metrics":     plugin("api/metrics", nil, nil),
		"ledger":      plugin("storage/kv", nil, m("protocol", "protocol", "backend", "backend", "observer", "metrics")),
		"pool":        plugin("mempool/memory", map[string]any{"maxTransactions": pol.PoolTransactions, "maxBytes": pol.PoolBytes, "maxPerSender": pol.PerSender, "nonceWindow": pol.PerSender}, m("protocol", "protocol", "ledger", "ledger", "observer", "metrics")),
		"executor":    plugin("protocol/composed/executor", nil, m("protocol", "protocol", "history", "ledger")),
		"selector":    plugin("builder/selector/fifo", nil, m("protocol", "protocol")),
		"builder":     plugin("builder/basic", map[string]any{"maxTransactionBytes": mf.Limits.MaxBlockBytes, "maxTransactions": mf.Limits.MaxBlockTransactions, "maxBuildTime": pol.BuildTime}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "executor", "executor", "selector", "selector")),
		"host":        plugin("node/coordinator", nil, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "executor", "executor", "pool", "pool")),
		"key-secret":  plugin("keystore/secret/env", map[string]any{"environment": "GOCHAINKIT_KEYSTORE_PASSWORD"}, nil),
		"keys":        plugin("keystore/encrypted-file", map[string]any{"directory": filepath.Join(dir, "keys")}, m("secret", "key-secret")),
		"identity":    plugin("network/identity", map[string]any{"keyID": P2PKey}, m("store", "keys")),
		"network":     plugin("network/libp2p", map[string]any{"listen": []string{ep.P2P}, "seeds": ep.Seeds}, m("protocol", "protocol", "identity", "identity")),
		"importer":    plugin("replication/importer", nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "pool", "pool", "observer", "metrics")),
		"router":      plugin("network/router", map[string]any{}, m("network", "network")),
		"replication": plugin("replication/sync", map[string]any{"interval": pol.SyncInterval}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "network", "network", "router", "router", "importer", "importer", "observer", "metrics")),
		"consensus":   plugin("consensus/authority", map[string]any{"interval": pol.ConsensusTick}, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "importer", "importer", "replication", "replication")),
		"api-query":   plugin("api/query", nil, m("protocol", "protocol", "ledger", "ledger", "pool", "pool")),
		"api-model":   plugin("api/http/account", nil, m("protocol", "protocol", "query", "api-query")),
		"api-ops":     plugin("api/http/ops", nil, map[string]any{"ledger": "ledger", "pool": "pool", "network": "network", "height": "protocol", "metrics": "metrics", "storage": []string{"backend"}}),
		"api":         plugin("api/http", map[string]any{"listen": ep.API}, map[string]any{"query": "api-query", "network": "network", "modules": []string{"api-model"}, "observer": "metrics"}),
		// Missed slots are filled by deterministic empty blocks
		// (2026-12-16-architecture.md §2), built by every node.
		"empty": plugin("protocol/composed/poa/empty", nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "importer", "importer", "rule", "rule")),
		"node":  plugin("node/default", map[string]any{"shutdownTimeout": "5s"}, map[string]any{"ledger": "ledger", "host": "host", "consensus": "consensus", "resources": []string{"network", "router", "api"}, "workers": []string{"api", "empty"}}),
	}
	// Signing is separate from verification: only the shard's own members
	// assemble its sealer and voter; everyone else validates and follows.
	if member != "" {
		if e := Signs(mf, s, member); e != nil {
			return nil, e
		}
		p["signer"] = plugin("keystore/signer", map[string]any{"keyID": ConsensusKey, "unlocked": true}, m("store", "keys"))
		p["producer"] = plugin("protocol/composed/poa/sealer", map[string]any{"slotFile": filepath.Join(dir, "sealer-slot.json")}, m("rule", "rule", "signer", "signer", "observer", "metrics"))
		p["voter"] = plugin("protocol/composed/poa/voter", map[string]any{"lockFile": filepath.Join(dir, "vote-lock.json"), "evidenceFile": filepath.Join(dir, "evidence.jsonl")}, m("choice", "choice", "ledger", "ledger", "router", "router", "signer", "signer", "rules", "rule", "inputs", "protocol"))
		p["consensus"].(map[string]any)["deps"].(map[string]string)["producer"] = "producer"
		node := p["node"].(map[string]any)["deps"].(map[string]any)
		node["workers"] = append(node["workers"].([]string), "voter")
	} else if Governed(mf) {
		// An elected set may consist of keys that only know the full nodes
		// they synced from. Votes travel between voters, so every full node
		// of a governed shard relays and aggregates them without signing;
		// otherwise newly elected members never see each other's votes.
		p["voter"] = plugin("protocol/composed/poa/voter", nil, m("choice", "choice", "ledger", "ledger", "router", "router", "rules", "rule", "inputs", "protocol"))
		node := p["node"].(map[string]any)["deps"].(map[string]any)
		node["workers"] = append(node["workers"].([]string), "voter")
	}
	// Shard mode (protocol.md D4–D8, cross-shard.md D9–D11): the model
	// rejects misdirected transactions, sends cross-shard transfers to its
	// neighbors and credits theirs from each block's neighbor input. There
	// is no claim verifier: claims are invalid under the neighbor protocol.
	cfg := ChainConfig(mf, id)
	p["model"] = plugin("model/account", map[string]any{"allocations": s.AssetAllocations(), "fees": ModelFees(s), "shard": cfg}, m("signatures", "verifier"))
	// governed members read the state after each block's parent from the
	// ledger, which itself depends on the protocol: a node resource binds
	// them once both exist.
	if Governed(mf) {
		p["members-binding"] = plugin("protocol/composed/poa/members-binding", nil, m("members", "members", "ledger", "ledger"))
		node := p["node"].(map[string]any)["deps"].(map[string]any)
		node["resources"] = append([]string{"members-binding"}, node["resources"].([]string)...)
	}
	// Contracts (contract-vm.md): deploy and call transactions run in
	// contract/vm against the block journal. Requests and pool entries must
	// fit a compressed deploy package.
	if mf.Contracts.Runtime == ContractRuntime {
		model := p["model"].(map[string]any)
		deps := map[string]any{}
		for k, v := range model["deps"].(map[string]string) {
			deps[k] = v
		}
		deps["contracts"], deps["journals"] = "contracts", "journals"
		model["deps"] = deps
		p["contracts"] = plugin("contract/vm", map[string]any{"cacheDir": filepath.Join(dir, "contract-cache")}, nil)
		p["journals"] = plugin("storage/journal", nil, nil)
		p["api-query"].(map[string]any)["config"] = map[string]any{"maxTransactionBytes": account.MaxContractTransactionBytes}
		p["api"].(map[string]any)["config"].(map[string]any)["maxRequestBytes"] = 5 << 20
	}
	return p, nil
}

// neighborGraph enables the neighbor-reference protocol on a shard node
// (protocol.md D3, cross-shard.md D10): the protocol binds its layout and
// resolves references through replication/neighbor, which verifies neighbor
// headers with the PoA neighbor verifier and archives them in neighbor.db.
// Data comes from the neighbor shards this process executes itself (local:
// the process hub, full verification) or from the neighbors'
// members (endpoints), cross-checked with trusted full nodes (local
// verification). The node serves its own chain and that archive on the
// read-only /v1/shards/{id}/... routes. Every shard binds its layout; a shard
// without registered neighbors (a root-only platform) needs no neighbor
// service until a child is registered.
func neighborGraph(p map[string]any, mf *Manifest, id uint64, dir string, endpoints, trusted map[uint64][]string, local bool) error {
	layouts, envs, e := Identities(mf)
	if e != nil {
		return e
	}
	self := layouts[id]
	proto := p["protocol"].(map[string]any)
	proto["config"].(map[string]any)["shard"] = self
	// Full verification follows the adopted topology: a shard without
	// neighbors yet still assembles the service its future children join.
	if len(mf.Neighbors(id)) == 0 && !local {
		return nil
	}
	var shards []map[string]any
	urls, trust := map[string][]string{}, map[string][]string{}
	for _, nb := range mf.Neighbors(id) {
		switch {
		case local:
		case len(endpoints[nb]) == 0:
			return fmt.Errorf("shard %d: no API endpoints for neighbor shard %d", id, nb)
		case len(trusted[nb]) == 0:
			return fmt.Errorf("shard %d: local verification needs trusted full nodes for neighbor shard %d", id, nb)
		default:
			urls[fmt.Sprint(nb)], trust[fmt.Sprint(nb)] = endpoints[nb], trusted[nb]
		}
		raw, e := composed.EncodeNeighbor(envs[nb])
		if e != nil {
			return e
		}
		ns, _ := mf.Shard(nb)
		shards = append(shards, map[string]any{"layout": layouts[nb], "members": ns.Validators(), "genesis": raw, "emptyBlocks": true})
	}
	proto["deps"].(map[string]string)["references"] = "neighbors"
	vcfg, vdeps := map[string]any{"genesisTime": mf.GenesisTime, "slotSeconds": mf.SlotSeconds, "shards": shards}, m("verifier", "verifier")
	if local {
		proto["deps"].(map[string]string)["topology"] = "topology"
		vcfg["self"], vdeps["topology"] = self, "topology"
	}
	if shards == nil {
		vcfg["shards"] = []map[string]any{}
	}
	p["neighbor-verifier"] = plugin("protocol/composed/poa/neighbor-verifier", vcfg, vdeps)
	p["neighbor-backend"] = plugin("storage/backend/bolt", map[string]any{"path": filepath.Join(dir, "neighbor.db")}, nil)
	cfg := map[string]any{"layout": self, "endpoints": urls}
	deps := map[string]any{"verifier": "neighbor-verifier", "backend": "neighbor-backend"}
	if local {
		deps["hub"], deps["topology"] = "neighbor-hub", "topology"
	} else {
		cfg["trusted"] = trust
	}
	p["neighbors"] = plugin("replication/neighbor", cfg, deps)
	p["api-height"] = plugin("api/height", nil, m("protocol", "protocol", "ledger", "ledger"))
	srv := m("protocol", "protocol", "ledger", "ledger", "heights", "api-height", "neighbors", "neighbors")
	if local {
		srv["hub"] = "neighbor-hub"
	}
	p["api-neighbor"] = plugin("replication/neighbor/server", map[string]any{"shard": id}, srv)
	api := p["api"].(map[string]any)["deps"].(map[string]any)
	api["modules"] = append(api["modules"].([]string), "api-neighbor")
	node := p["node"].(map[string]any)["deps"].(map[string]any)
	node["resources"] = append([]string{"neighbors"}, node["resources"].([]string)...)
	node["workers"] = append(node["workers"].([]string), "neighbors")
	return nil
}

// GraphYAML renders a graph through JSON first, so byte slices and fixed
// arrays take exactly the shapes the plugin decoders read.
func GraphYAML(mf *Manifest, id uint64, member string, n Node) ([]byte, error) {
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
	header := fmt.Sprintf("# Generated by gochainkit-shard from platform manifest %s, shard %d, member %s.\n# Consensus parameters come from the manifest; edit only local paths and endpoints.\n", PlatformHex(mf), id, member)
	body, e := yaml.Marshal(plain)
	return append([]byte(header), body...), e
}

func PlatformHex(mf *Manifest) string {
	id := mf.PlatformID()
	return hex.EncodeToString(id[:])
}
