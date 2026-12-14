package account

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("model/account", newFactory) }

// newFactory defers network-bound construction to the composed protocol.
type pluginConfig struct {
	Allocations []assetcap.Allocation
	// Shard enables cross-shard transfers: under the neighbor protocol
	// without the verifier dependency, else through legacy claims.
	Shard *ShardConfig `json:",omitempty"`
	// Fees is the chain's fee table (fees.go); empty charges no minimum.
	Fees FeeTable `json:"fees,omitempty"`
	// Gas is the contract gas schedule; zero fields take the defaults.
	Gas GasSchedule `json:"gas,omitempty"`
}

// Contract transactions are enabled by the optional contracts dependency
// (contract/vm), which then requires journals (storage/journal).
type pluginDeps struct {
	// Signatures verifies transaction signatures (keystore/ed25519/verifier).
	Signatures signcap.Verifier `json:"signatures"`
	// Verifier checks claim source proofs (protocol/composed/poa/source-verifier).
	Verifier  shardcap.SourceVerifier `json:"verifier,omitempty"`
	Contracts capcontract.Engine      `json:"contracts,omitempty"`
	Journals  capstate.Factory        `json:"journals,omitempty"`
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
		cfg := Config{Network: network, Allocations: c.Allocations, Signatures: d.Signatures, Shard: c.Shard, Verifier: d.Verifier, Contracts: contracts, Fees: c.Fees}
		return New(cfg)
	}, nil
}
