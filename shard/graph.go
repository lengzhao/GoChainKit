package shard

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"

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
// whose manifest lists member get a signer and producer. On governed
// shards member need not be in the manifest (Signs). Local verification runs the
// member's shard against remote neighbor data and trusted full nodes.
func Graph(mf *Manifest, id uint64, member string, n Node) (map[string]any, error) {
	plan, e := BuildPlatformPlan(mf)
	if e != nil {
		return nil, e
	}
	return plan.graph(id, member, n)
}

func (plan *PlatformPlan) graph(id uint64, member string, n Node) (map[string]any, error) {
	mf := plan.mf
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
		if mf.Profile == C1Profile {
			return nil, fmt.Errorf("C1 requires full verification")
		}
		scope := GraphScope{profile: plan.profile}
		p, e := scope.shardGraph(mf, id, member, n.Directory, Endpoint{n.P2P, n.API, n.Seeds})
		if e != nil {
			return nil, e
		}
		maps.Copy(p, plan.profile.Plugins.processPlugins(n.Directory, member != ""))
		if e := scope.neighborGraph(p, plan, id, n.Directory, n.Neighbors, n.Trusted, false); e != nil {
			return nil, e
		}
		plan.profile.Plugins.application(p, "", []string{""})
		return p, nil
	}
	if len(n.Trusted) > 0 {
		return nil, fmt.Errorf("trusted nodes need local verification")
	}
	p := plan.profile.Plugins.processPlugins(n.Directory, member != "")
	var hubConfig any
	if mf.Profile == C1Profile {
		hubConfig = map[string]any{"requireJoined": true}
	}
	p["neighbor-hub"] = plugin(plan.profile.Plugins.Hub, hubConfig, nil)
	manifest, e := mf.Marshal()
	if e != nil {
		return nil, e
	}
	// Registrations of finalized root blocks grow the topology of every
	// shard; the expander assembles the shards they create (§3).
	p["topology"] = plugin(plan.profile.Plugins.Topology, map[string]any{"manifest": string(manifest), "file": filepath.Join(n.Directory, "topology.cbor")}, nil)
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
		if sj, _ := mf.Shard(j); j == id || sj != nil && (listed(sj, member) || !sj.Initial() && Governed(mf)) {
			signer = member
		}
		pre := ShardPrefix(j)
		scope := GraphScope{prefix: pre, shared: p, profile: plan.profile}
		sub, e := scope.shardGraph(mf, j, signer, dir, ep)
		if e != nil {
			return nil, e
		}
		if e := scope.neighborGraph(sub, plan, j, dir, nil, nil, true); e != nil {
			return nil, e
		}
		for k, v := range sub {
			if k != "api-ops" || j == id {
				p[pre+k] = v
			}
		}
		prefixes = append(prefixes, pre)
	}
	root := ShardPrefix(1)
	p["shard-registry"] = plugin(plan.profile.Plugins.Registry, nil, nil)
	p["expander"] = plugin(plan.profile.Plugins.Expander, map[string]any{"member": member, "directory": n.Directory, "endpoints": endpoints, "expand": n.Expand},
		m("registry", "shard-registry", "topology", "topology", "root", root+"ledger", "protocol", root+"protocol", "hub", "neighbor-hub"))
	rootAPI := p[root+"api"].(map[string]any)["deps"].(map[string]any)
	rootAPI["modules"] = append(rootAPI["modules"].([]string), "expander")
	rootNode := p[root+"node"].(map[string]any)["deps"].(map[string]any)
	// Register checkpoint children before the root participates in recovery.
	rootNode["resources"] = append([]string{"expander", root + "ledger"}, rootNode["resources"].([]string)...)
	rootNode["workers"] = append(rootNode["workers"].([]string), "expander")
	if len(n.Follow) != len(mf.Shards)-1 {
		return nil, fmt.Errorf("full verification: follow endpoints for %d shards, platform has %d others", len(n.Follow), len(mf.Shards)-1)
	}
	plan.profile.Plugins.application(p, ShardPrefix(id), prefixes)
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

// Process resources are constructed once, independently of any shard.
func (names NodePlugins) processPlugins(dir string, signing bool) map[string]any {
	p := map[string]any{
		"verifier":   plugin(names.Verifier, nil, nil),
		"key-secret": plugin(names.Secret, map[string]any{"environment": "GOCHAINKIT_KEYSTORE_PASSWORD"}, nil),
		"keys":       plugin(names.Keys, map[string]any{"directory": filepath.Join(dir, "keys")}, m("secret", "key-secret")),
		"identity":   plugin(names.Identity, map[string]any{"keyID": P2PKey}, m("store", "keys")),
	}
	if signing {
		p["signer"] = plugin(names.Signer, map[string]any{"keyID": ConsensusKey, "unlocked": true}, m("store", "keys"))
	}
	return p
}

// GraphScope qualifies dependencies as plugins are declared. Process
// resources keep their unqualified names.
type GraphScope struct {
	profile *Profile
	prefix  string
	shared  map[string]any
}

// Name resolves a local role or shared process resource.
func (g GraphScope) Name(k string) string {
	if _, ok := g.shared[k]; ok {
		return k
	}
	return g.prefix + k
}

// Plugin qualifies dependency names without mutating a plugin’s templates.
func (g GraphScope) Plugin(use string, config, deps any) map[string]any {
	switch d := deps.(type) {
	case map[string]string:
		d = maps.Clone(d)
		deps = d
		for k, v := range d {
			d[k] = g.Name(v)
		}
	case map[string]any:
		d = maps.Clone(d)
		deps = d
		for k, v := range d {
			switch x := v.(type) {
			case string:
				d[k] = g.Name(x)
			case []string:
				x = slices.Clone(x)
				d[k] = x
				for i, n := range x {
					x[i] = g.Name(n)
				}
			}
		}
	}
	return plugin(use, config, deps)
}

// application adds the process entry: capability report of the member's
// shard (prefix own) and one node per shard prefix.
func (names NodePlugins) application(p map[string]any, own string, prefixes []string) {
	sources := []string{own + "ledger", own + "pool", own + "importer", own + "replication", own + "api"}
	if _, ok := p[own+"producer"]; ok {
		sources = append(sources, own+"producer")
	}
	p["capability-snapshot"] = plugin(names.Capabilities, map[string]any{"names": sources}, map[string]any{"sources": sources})
	p[own+"api-ops"].(map[string]any)["deps"].(map[string]any)["capabilities"] = "capability-snapshot"
	var apis, networks, nodes []string
	for _, pre := range prefixes {
		apis, networks, nodes = append(apis, pre+"api"), append(networks, pre+"network"), append(nodes, pre+"node")
	}
	node := nodes[0]
	if len(nodes) > 1 {
		p["node"] = plugin(names.Group, nil, map[string]any{"nodes": nodes})
		node = "node"
	}
	p["main"] = plugin(names.Application, nil, map[string]any{"capabilities": own + "api-ops", "node": node, "apis": apis, "networks": networks})
}

// shardGraph is one shard's chain: ledger, pool, execution, p2p sync and API.
// member signs for the shard (sealer); empty member follows it.
func (g GraphScope) shardGraph(mf *Manifest, id uint64, member string, dir string, ep Endpoint) (map[string]any, error) {
	s, e := mf.Shard(id)
	if e != nil {
		return nil, e
	}
	if ep.Seeds == nil {
		ep.Seeds = []string{}
	}
	pol := g.profile.Policy(mf)
	names := g.profile.Plugins
	p := map[string]any{
		"backend":     g.Plugin(names.Backend, map[string]any{"path": filepath.Join(dir, "chain.db")}, nil),
		"metrics":     g.Plugin(names.Metrics, nil, nil),
		"ledger":      g.Plugin(names.Ledger, nil, m("protocol", "protocol", "backend", "backend", "observer", "metrics")),
		"pool":        g.Plugin(names.Pool, map[string]any{"maxTransactions": pol.PoolTransactions, "maxBytes": pol.PoolBytes, "maxPerSender": pol.PerSender, "nonceWindow": pol.PerSender}, m("protocol", "protocol", "ledger", "ledger", "observer", "metrics")),
		"executor":    g.Plugin(names.Executor, nil, m("protocol", "protocol", "history", "ledger")),
		"selector":    g.Plugin(names.Selector, nil, m("protocol", "protocol")),
		"builder":     g.Plugin(names.Builder, map[string]any{"maxTransactionBytes": mf.Limits.MaxBlockBytes, "maxTransactions": mf.Limits.MaxBlockTransactions, "maxBuildTime": pol.BuildTime}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "executor", "executor", "selector", "selector")),
		"host":        g.Plugin(names.Coordinator, nil, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "executor", "executor", "pool", "pool")),
		"network":     g.Plugin(names.Network, map[string]any{"listen": []string{ep.P2P}, "seeds": ep.Seeds}, m("protocol", "protocol", "identity", "identity")),
		"importer":    g.Plugin(names.Importer, nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "pool", "pool", "observer", "metrics")),
		"router":      g.Plugin(names.Router, map[string]any{}, m("network", "network")),
		"replication": g.Plugin(names.Sync, map[string]any{"interval": pol.SyncInterval}, m("protocol", "protocol", "ledger", "ledger", "pool", "pool", "network", "network", "router", "router", "importer", "importer", "observer", "metrics")),
		"consensus":   g.Plugin(names.Consensus, map[string]any{"interval": pol.ConsensusTick}, m("protocol", "protocol", "ledger", "ledger", "builder", "builder", "importer", "importer", "replication", "replication")),
		"api-query":   g.Plugin(names.Query, nil, m("protocol", "protocol", "ledger", "ledger", "pool", "pool")),
		"api-model":   g.Plugin(names.ModelAPI, nil, m("protocol", "protocol", "query", "api-query")),
		"api-ops":     g.Plugin(names.Ops, nil, map[string]any{"ledger": "ledger", "pool": "pool", "network": "network", "height": "protocol", "metrics": "metrics", "storage": []string{"backend"}}),
		"api":         g.Plugin(names.HTTP, map[string]any{"listen": ep.API}, map[string]any{"query": "api-query", "network": "network", "modules": []string{"api-model"}, "observer": "metrics"}),
		"node":        g.Plugin(names.Node, map[string]any{"shutdownTimeout": "5s"}, map[string]any{"ledger": "ledger", "host": "host", "consensus": "consensus", "resources": []string{"network", "router", "api"}, "workers": []string{"api"}}),
	}
	if names.Placeholder != "" {
		p["placeholder"] = g.Plugin(names.Placeholder, nil, m("protocol", "protocol", "ledger", "ledger", "executor", "executor", "importer", "importer", "rule", "rule"))
		node := p["node"].(map[string]any)["deps"].(map[string]any)
		node["workers"] = append(node["workers"].([]string), g.Name("placeholder"))
	}
	if err := g.profile.ConfigureChain(g, p, mf, s, member, dir); err != nil {
		return nil, err
	}
	return p, nil
}

// neighborGraph enables the neighbor-reference protocol on a shard node
// (protocol.md D3, cross-shard.md D10): the protocol binds its layout and
// resolves references through the profile’s verifier and neighbor archive.
// Data comes from the neighbor shards this process executes itself (local:
// the process hub, full verification) or from the neighbors'
// members (endpoints), cross-checked with trusted full nodes (local
// verification). The node serves its own chain and that archive on the
// read-only /v1/shards/{id}/... routes. Every shard binds its layout; a shard
// without registered neighbors (a root-only platform) needs no neighbor
// service until a child is registered.
func (g GraphScope) neighborGraph(p map[string]any, plan *PlatformPlan, id uint64, dir string, endpoints, trusted map[uint64][]string, local bool) error {
	mf := plan.mf
	names := g.profile.Plugins
	self := plan.layout(id)
	proto, _ := p["protocol"].(map[string]any)
	config, _ := proto["config"].(map[string]any)
	protocolDeps, _ := proto["deps"].(map[string]string)
	if config == nil || protocolDeps == nil {
		return fmt.Errorf("shard %d: profile must supply protocol config and dependencies", id)
	}
	config["shard"] = self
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
		raw := bytes.Clone(plan.genesis[nb].Neighbor)
		ns, _ := mf.Shard(nb)
		shards = append(shards, map[string]any{"layout": plan.layout(nb), "members": ns.Validators(), "genesis": raw, "placeholderBlocks": names.Placeholder != ""})
	}
	protocolDeps["references"] = g.Name("neighbors")
	vcfg, vdeps := map[string]any{"genesisTime": mf.GenesisTime, "slotSeconds": mf.SlotSeconds, "shards": shards}, m("verifier", "verifier")
	if local {
		protocolDeps["topology"] = "topology"
		vcfg["self"], vdeps["topology"] = self, "topology"
	}
	if shards == nil {
		vcfg["shards"] = []map[string]any{}
	}
	p["neighbor-verifier"] = g.Plugin(names.NeighborVerifier, vcfg, vdeps)
	p["neighbor-backend"] = g.Plugin(names.Backend, map[string]any{"path": filepath.Join(dir, "neighbor.db")}, nil)
	cfg := map[string]any{"layout": self, "endpoints": urls}
	deps := map[string]any{"verifier": "neighbor-verifier", "backend": "neighbor-backend"}
	if local {
		p["ledger"].(map[string]any)["deps"].(map[string]string)["group"] = "neighbor-hub"
		if deps := p["consensus"].(map[string]any)["deps"].(map[string]string); deps["producer"] != "" {
			deps["guard"] = "neighbor-hub"
		}
		deps["hub"], deps["topology"] = "neighbor-hub", "topology"
	} else {
		cfg["trusted"] = trust
	}
	p["neighbors"] = g.Plugin(names.Neighbors, cfg, deps)
	p["api-height"] = g.Plugin(names.Height, nil, m("protocol", "protocol", "ledger", "ledger"))
	srv := m("protocol", "protocol", "ledger", "ledger", "heights", "api-height", "neighbors", "neighbors")
	if local {
		srv["hub"] = "neighbor-hub"
	}
	p["api-neighbor"] = g.Plugin(names.NeighborAPI, map[string]any{"shard": id}, srv)
	api := p["api"].(map[string]any)["deps"].(map[string]any)
	api["modules"] = append(api["modules"].([]string), g.Name("api-neighbor"))
	node := p["node"].(map[string]any)["deps"].(map[string]any)
	node["resources"] = append([]string{g.Name("neighbors")}, node["resources"].([]string)...)
	node["workers"] = append(node["workers"].([]string), g.Name("neighbors"))
	return nil
}

// GraphYAML renders a graph through JSON first, so byte slices and fixed
// arrays take exactly the shapes the plugin decoders read.
func GraphYAML(mf *Manifest, id uint64, member string, n Node) ([]byte, error) {
	plan, e := BuildPlatformPlan(mf)
	if e != nil {
		return nil, e
	}
	return plan.GraphYAML(id, member, n)
}

// GraphYAML renders a node using this snapshot's precomputed identities.
func (plan *PlatformPlan) GraphYAML(id uint64, member string, n Node) ([]byte, error) {
	g, e := plan.graph(id, member, n)
	if e != nil {
		return nil, e
	}
	raw, e := json.Marshal(g)
	if e != nil {
		return nil, e
	}
	var plain any
	// YAML decodes JSON integers as int or uint64, preserving all bits.
	if e = yaml.Unmarshal(raw, &plain); e != nil {
		return nil, e
	}
	header := fmt.Sprintf("# Generated by gochainkit-shard from platform manifest %s, shard %d, member %s.\n# Consensus parameters come from the manifest; edit only local paths and endpoints.\n", PlatformHex(plan.mf), id, member)
	body, e := yaml.Marshal(plain)
	return append([]byte(header), body...), e
}

func PlatformHex(mf *Manifest) string {
	id := mf.PlatformID()
	return hex.EncodeToString(id[:])
}

// Governed reports whether shard member sets follow term elections.
func Governed(mf *Manifest) bool { return mf.Election != nil }
