package bitcoin

import (
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/bitcoin", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
type pluginConfig struct {
	GenesisTime         int64        `json:"genesisTime"`
	Allocations         []Allocation `json:"allocations"`
	MaxTransactionBytes int          `json:"maxTransactionBytes"`
}

func newFactory(c pluginConfig) (model.Factory, error) {
	return func(network string) (model.Engine, error) {
		cfg := Config{Network: network, GenesisTime: c.GenesisTime, Allocations: c.Allocations, MaxTransactionBytes: c.MaxTransactionBytes}
		return New(cfg)
	}, nil
}
