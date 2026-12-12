package evm

import (
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/evm", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
type pluginConfig struct {
	ChainID     string             `json:"chainID"`
	GasLimit    uint64             `json:"gasLimit"`
	BaseFee     string             `json:"baseFee"`
	Coinbase    string             `json:"coinbase"`
	Allocations map[string]Account `json:"allocations"`
}

func newFactory(c pluginConfig) (model.Factory, error) {
	return func(network string) (model.Engine, error) {
		cfg := Config{Network: network, ChainID: c.ChainID, GasLimit: c.GasLimit, BaseFee: c.BaseFee, Coinbase: c.Coinbase, Allocations: c.Allocations}
		return New(cfg)
	}, nil
}
