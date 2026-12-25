package composed

import (
	"context"
	"encoding/hex"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type ComposedConfig struct {
	Network       string `json:"network"`
	ReferenceBody bool   `json:"referenceBody"`
	GenesisTime   int64  `json:"genesisTime"`
	Producer      string `json:"producer"`
	// StateCommitment: "flat/v1" (default) or "state-tree/v1"; a chain rule.
	StateCommitment string `json:"stateCommitment,omitempty"`
	// Shard enables the neighbor-reference protocol (protocol.md D3).
	Shard *shardcap.Layout `json:"shard,omitempty"`
}
type ComposedDeps struct {
	Model  model.Factory `json:"model"`
	Rule   Rule          `json:"rule"`
	Choice Choice        `json:"choice"`
	// References resolves neighbor references above K (replication/neighbor).
	References shardcap.ReferenceSource `json:"references,omitempty"`
	// Topology supplies the activation table at each slot when shards are
	// registered at run time (root-management.md §3).
	Topology shardcap.Topology `json:"topology,omitempty"`
}

func composedConfig(c ComposedConfig) (Config, error) {
	producer, e := hex.DecodeString(c.Producer)
	if e != nil {
		return Config{}, fmt.Errorf("invalid producer hex: %w", e)
	}
	return Config{Network: c.Network, ReferenceBody: c.ReferenceBody, GenesisTime: c.GenesisTime, Producer: producer, StateCommitment: c.StateCommitment, Shard: c.Shard}, nil
}
func NewComposed(c ComposedConfig, d ComposedDeps) (core.Protocol, error) {
	return assembleProtocol(c, d, true)
}

// GenesisBuilder borrows the frozen plan layout without serializing every
// shard's activation table once per genesis. It cannot serve live blocks.
type GenesisBuilder func(context.Context, *shardcap.Layout) (Envelope, error)

func offlineGenesis(c ComposedConfig, d ComposedDeps) (GenesisBuilder, error) {
	return func(ctx context.Context, layout *shardcap.Layout) (Envelope, error) {
		cfg := c
		cfg.Shard = layout
		p, err := assembleProtocol(cfg, d, false)
		if err != nil {
			return Envelope{}, err
		}
		b, _, err := p.Genesis(ctx)
		if err != nil {
			return Envelope{}, err
		}
		return Unwrap(b)
	}, nil
}

func assembleProtocol(c ComposedConfig, d ComposedDeps, live bool) (core.Protocol, error) {
	cfg, engine, err := prepareModel(c, d.Model)
	if err != nil {
		return nil, err
	}
	if d.References != nil && cfg.Shard == nil {
		return nil, fmt.Errorf("neighbor references need a shard layout")
	}
	if d.Topology != nil && cfg.Shard == nil {
		return nil, fmt.Errorf("a dynamic topology needs a shard layout")
	}
	if live && cfg.Shard != nil && cfg.Shard.Start(cfg.Shard.Shard) > 0 {
		if _, ok := d.References.(ParentHeaderSource); !ok {
			return nil, fmt.Errorf("dynamic shard startup requires verified parent headers")
		}
	}
	cfg.References, cfg.Topology = d.References, d.Topology
	// Preserve the capabilities of the outer rule, including a wrapper.
	if work, ok := d.Rule.(WorkRule); ok {
		return NewPoW(cfg, engine, work, d.Choice)
	}
	p, err := New(cfg, engine, d.Rule, d.Choice)
	if err != nil {
		return nil, err
	}
	if sealer, ok := d.Rule.(SealingRule); ok {
		return &SealingProtocol{p, sealer}, nil
	}
	return p, nil
}
func prepareModel(c ComposedConfig, factory model.Factory) (Config, model.Engine, error) {
	cfg, e := composedConfig(c)
	if e != nil {
		return Config{}, nil, e
	}
	if factory == nil {
		return Config{}, nil, fmt.Errorf("model factory required")
	}
	engine, err := factory(cfg.Network)
	if err != nil {
		return Config{}, nil, fmt.Errorf("model: %w", err)
	}
	return cfg, engine, nil
}
