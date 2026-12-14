package account

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/account", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
type pluginConfig struct {
	Allocations []assetcap.Allocation
	// Shard enables cross-shard transfers; it requires the verifier dependency.
	Shard *ShardConfig `json:",omitempty"`
}
type pluginDeps struct {
	Verifier shardcap.SourceVerifier `json:"verifier,omitempty"`
}

func newFactory(c pluginConfig, d pluginDeps) (model.Factory, error) {
	return func(network string) (model.Engine, error) {
		cfg := Config{Network: network, Allocations: c.Allocations, Shard: c.Shard, Verifier: d.Verifier}
		return New(cfg)
	}, nil
}
