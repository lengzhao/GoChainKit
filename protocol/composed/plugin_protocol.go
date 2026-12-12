package composed

import (
	"encoding/hex"
	"fmt"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
)

type ComposedConfig struct {
	Network       string `json:"network"`
	ReferenceBody bool   `json:"referenceBody"`
	GenesisTime   int64  `json:"genesisTime"`
	Producer      string `json:"producer"`
	// StateCommitment: "flat/v1" (default) or "state-tree/v1"; a chain rule.
	StateCommitment string `json:"stateCommitment,omitempty"`
}
type ComposedDeps struct {
	Model  model.Engine `json:"model"`
	Rule   Rule         `json:"rule"`
	Choice Choice       `json:"choice"`
}
type ComposedPoWDeps struct {
	Model  model.Engine `json:"model"`
	Rule   WorkRule     `json:"rule"`
	Choice Choice       `json:"choice"`
}

func composedConfig(c ComposedConfig) (Config, error) {
	producer, e := hex.DecodeString(c.Producer)
	if e != nil {
		return Config{}, fmt.Errorf("invalid producer hex: %w", e)
	}
	return Config{Network: c.Network, ReferenceBody: c.ReferenceBody, GenesisTime: c.GenesisTime, Producer: producer, StateCommitment: c.StateCommitment}, nil
}
func NewComposed(c ComposedConfig, d ComposedDeps) (core.Protocol, error) {
	cfg, e := composedConfig(c)
	if e != nil {
		return nil, e
	}
	return New(cfg, d.Model, d.Rule, d.Choice)
}
func NewComposedPoW(c ComposedConfig, d ComposedPoWDeps) (consensuscap.WorkProtocol, error) {
	cfg, e := composedConfig(c)
	if e != nil {
		return nil, e
	}
	return NewPoW(cfg, d.Model, d.Rule, d.Choice)
}
