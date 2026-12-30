package shard

import (
	"context"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit/build"
)

const DefaultProfile = "account-poa"

// ManifestRules describes the data needed to validate and extend a platform.
// Its zero value is the original, inherited-membership manifest format.
type ManifestRules struct {
	// Defaults precedes generic defaults. Validate runs after basic manifest checks.
	Defaults      func(*Manifest)
	Validate      func(*Manifest) error
	Registrations RegistrationPolicy
}

// Reading a default manifest does not require a node or a registered graph.
// Planning always resolves the complete profile, including the default one.
func (m *Manifest) manifestRules() (ManifestRules, error) {
	if m != nil && (m.Profile == "" || m.Profile == DefaultProfile) {
		return ManifestRules{}, nil
	}
	p, err := resolveProfile(m)
	if err != nil {
		return ManifestRules{}, err
	}
	return p.ManifestRules, nil
}

// Profile plugins are pure constructors. The returned configuration is shared
// by concurrent graph renders. Only OpenGenesis may acquire resources.
type Profile struct {
	ManifestRules
	// HubConfig validates the requested verification mode and supplies fresh hub settings.
	HubConfig      func(verify string) (any, error)
	OpenGenesis    func(*Profile, *Manifest) (GenesisBuilder, func(), error)
	ConfigureChain func(GraphScope, map[string]any, *NodeParts, *Manifest, *Shard, string, string) error
	Policy         func(*Manifest) NodePolicy
	Plugins        NodePlugins
}

// Genesis contains protocol-independent identity and the encoded neighbor header.
type Genesis struct {
	ID        core.ID
	Timestamp int64 // The encoded header may omit time when it is derived from the slot.
	Binding   []byte
	Neighbor  []byte
}

// GenesisBuilder uses the plan's frozen activation table across shards.
type GenesisBuilder func(*Shard, *shardcap.Layout) (Genesis, error)

// NodePlugins selects implementations by graph role. Each implementation
// must accept that role's configuration and dependency contracts.
type NodePlugins struct {
	Hub              string
	AttachedHub      string
	Topology         string
	Registry         string
	Expander         string
	Verifier         string
	Secret           string
	Keys             string
	Identity         string
	Signer           string
	Capabilities     string
	Group            string
	Application      string
	Backend          string
	Metrics          string
	Ledger           string
	Pool             string
	PoolBackend      string // Optional dedicated backend for a lifecycle-managed pool.
	Executor         string
	Selector         string
	Builder          string
	Coordinator      string
	Network          string
	Importer         string
	Router           string
	Sync             string
	Consensus        string
	Query            string
	ModelAPI         string
	Ops              string
	HTTP             string
	Placeholder      string // Optional worker for protocols with deterministic placeholder blocks.
	Node             string
	NeighborVerifier string
	Neighbors        string
	Height           string
	HeightAPI        string
	NeighborAPI      string
}

// Production policy for one shard member, sized from protocol.md §13:
// 1,000 TPS × 2 s = 2,000 tx/block; pool holds ≥ 4 blocks of the cap.
type NodePolicy struct {
	PoolTransactions int
	PoolBytes        int
	PerSender        int
	SyncInterval     string
	ConsensusTick    string
	// BuildTime bounds block building to 40% of the slot so the producer
	// seals and broadcasts inside it (shard 04).
	BuildTime string
}

func (p *Profile) openGenesis(mf *Manifest) (GenesisBuilder, func(), error) {
	buildGenesis, done, err := p.OpenGenesis(p, mf)
	if err != nil {
		return nil, nil, err
	}
	if done == nil {
		done = func() {}
	}
	if buildGenesis == nil {
		done()
		return nil, nil, fmt.Errorf("shard profile: missing genesis builder")
	}
	return func(s *Shard, layout *shardcap.Layout) (Genesis, error) {
		g, err := buildGenesis(s, layout)
		if err != nil {
			return Genesis{}, fmt.Errorf("shard %d genesis: %w", s.ID, err)
		}
		if len(g.ID) != shardcap.HashSize || len(g.Binding) == 0 || len(g.Neighbor) == 0 {
			return Genesis{}, fmt.Errorf("shard %d: incomplete genesis identity", s.ID)
		}
		return g, nil
	}, done, nil
}

func resolveProfile(mf *Manifest) (*Profile, error) {
	if mf == nil {
		return nil, fmt.Errorf("missing platform manifest")
	}
	name := mf.Profile
	if name == "" {
		name = DefaultProfile
	}
	graph := map[string]any{"profile": plugin("shard/profile/"+name, nil, nil)}
	profile, _, err := build.Build[*Profile](context.Background(), graph, "profile")
	if err != nil {
		return nil, fmt.Errorf("shard profile %q: %w", name, err)
	}
	if profile == nil || profile.OpenGenesis == nil || profile.ConfigureChain == nil || profile.Policy == nil {
		return nil, fmt.Errorf("incomplete shard profile %q", name)
	}
	return profile, nil
}
