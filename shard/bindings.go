package shard

import (
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

// Bindings derives every shard's genesis binding (ShardChainID) from the
// manifest by composing the same model, rule and choice a node assembles, in
// manifest order.
type GenesisBinding struct {
	Shard   uint64
	Binding []byte
}

func Bindings(mf *Manifest) ([]GenesisBinding, error) {
	plan, e := BuildPlatformPlan(mf)
	if e != nil {
		return nil, e
	}
	out := make([]GenesisBinding, len(mf.Shards))
	for i := range mf.Shards {
		s := &mf.Shards[i]
		out[i] = GenesisBinding{Shard: s.ID, Binding: plan.genesis[s.ID].Binding}
	}
	return out, nil
}

// Layouts derives every shard's neighbor layout (protocol.md D3) with the
// genesis IDs of all shards, keyed by shard ID. Every shard of a sharded
// platform, a root-only one included, binds its layout. Genesis IDs never
// depend on the other shards' table entries, so one pass with placeholders
// suffices.
func Layouts(mf *Manifest) (map[uint64]*shardcap.Layout, error) {
	l, _, e := Identities(mf)
	return l, e
}

// Identities returns every shard's layout and genesis record.
func Identities(mf *Manifest) (map[uint64]*shardcap.Layout, map[uint64]Genesis, error) {
	plan, e := BuildPlatformPlan(mf)
	if e != nil {
		return nil, nil, e
	}
	out := make(map[uint64]*shardcap.Layout, len(plan.genesis))
	for id := range plan.genesis {
		out[id] = plan.layout(id)
	}
	return out, plan.genesis, nil
}

// BuildGenesis builds a single genesis with the manifest's profile.
func BuildGenesis(mf *Manifest, s *Shard, layout *shardcap.Layout) (Genesis, error) {
	if s == nil || layout == nil || layout.Shard != s.ID {
		return Genesis{}, fmt.Errorf("genesis requires matching shard and layout")
	}
	profile, err := resolveProfile(mf)
	if err != nil {
		return Genesis{}, err
	}
	genesis, close, err := profile.openGenesis(mf)
	if err != nil {
		return Genesis{}, err
	}
	defer close()
	return genesis(s, layout)
}
