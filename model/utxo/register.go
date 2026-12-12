package utxo

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/utxo", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
type pluginConfig struct {
	Allocations      []assetcap.Allocation
	CoinbaseMaturity uint64 `json:"coinbaseMaturity,omitempty"`
}

func newFactory(c pluginConfig) (model.Factory, error) {
	return func(network string) (model.Engine, error) {
		cfg := Config{Network: network, Allocations: c.Allocations, CoinbaseMaturity: c.CoinbaseMaturity}
		return New(cfg)
	}, nil
}
