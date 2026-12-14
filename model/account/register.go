package account

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/account", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
// Contract transactions are enabled by the optional contracts dependency
// (contract/vm), which then requires journals (storage/journal).
type pluginConfig struct {
	Allocations []assetcap.Allocation
	Gas         GasSchedule `json:"gas,omitempty"`
}
type pluginDeps struct {
	Contracts capcontract.Engine `json:"contracts,omitempty"`
	Journals  capstate.Factory   `json:"journals,omitempty"`
}

func newFactory(c pluginConfig, d pluginDeps) (model.Factory, error) {
	var contracts *ContractConfig
	if d.Contracts != nil || d.Journals != nil {
		contracts = &ContractConfig{Runtime: d.Contracts, Journals: d.Journals, Gas: c.Gas}
		if _, err := newContracts(*contracts); err != nil {
			return nil, err
		}
	}
	return func(network string) (model.Engine, error) {
		return New(Config{Network: network, Allocations: c.Allocations, Contracts: contracts})
	}, nil
}
