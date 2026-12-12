package account

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/account", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
type pluginConfig struct {
	Allocations []assetcap.Allocation
}

func newFactory(c pluginConfig) (model.Factory, error) {
	return func(network string) (model.Engine, error) {
		cfg := Config{Network: network, Allocations: c.Allocations}
		return New(cfg)
	}, nil
}
