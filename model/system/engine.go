package system

import (
	"context"
	"encoding/binary"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
)

// ShardConfig places the engine in a sharded platform (protocol.md D2/D5).
type ShardConfig struct {
	// Platform is the 32-byte PlatformID: the stable platform identity,
	// independent of which shards exist (topology is dynamic, see Layout).
	Platform []byte
	ID       uint64
	// Governance enables stake voting over this shard's children and the
	// execution of member changes from its parent (governance.go).
	Governance *GovernanceConfig `json:",omitempty"`
	// Election enables candidate vaults and term elections (vault.go).
	Election *ElectionConfig `json:",omitempty"`
	// Management enables the shard management contract; root shard only.
	Management *Management `json:",omitempty"`
}

type Engine struct {
	shard      *ShardConfig
	signatures signcap.Verifier
}

func New(cfg *ShardConfig, signatures signcap.Verifier) *Engine {
	return &Engine{shard: cfg, signatures: signatures}
}

type getter = execution.Getter
type store = execution.Store
type FeeRule = execution.FeeRule

func seqKey(prefix string, shard uint64) string {
	return prefix + string(binary.BigEndian.AppendUint64(nil, shard))
}

const supplyKey = "shard/supply"

// Supply is a shard's cumulative cross-shard and fee flow since genesis.
// Platform-wide: Σ balances + Σ stake + Σ Burned + Σ Out − Σ In = Σ genesis
// allocations, where Σ stake is each shard's total stake (ReadStake).
// Each total is a 16-byte amount.
type Supply struct {
	Out, In, Burned assetcap.Amount
}

type Flow struct{ Out, In, Burned assetcap.Amount }

func decodeSupply(data []byte) (Supply, error) {
	const n = assetcap.AmountSize
	if len(data) != 3*n {
		return Supply{}, fmt.Errorf("corrupt shard supply")
	}
	out, _ := assetcap.AmountFromBytes(data[:n])
	in, _ := assetcap.AmountFromBytes(data[n : 2*n])
	burned, _ := assetcap.AmountFromBytes(data[2*n:])
	return Supply{out, in, burned}, nil
}

// ReadSupply reads the shard's cumulative supply flow.
func ReadSupply(ctx context.Context, s core.StateReader) (Supply, error) {
	data, err := s.Get(ctx, []byte(supplyKey))
	if err == core.ErrNotFound {
		return Supply{}, nil
	}
	if err != nil {
		return Supply{}, err
	}
	return decodeSupply(data)
}

func (e *Engine) Binding() string {
	var version string
	if g := e.governance(); g != nil {
		version += "+governance/" + g.Binding()
	}
	if c := e.election(); c != nil {
		version += "+election/v4/" + c.Binding()
	}
	if e.shard != nil && e.shard.Management != nil {
		version += "+management/" + e.shard.Management.Binding()
	}
	return version
}
