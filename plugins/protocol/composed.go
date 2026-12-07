package protocol

import (
	"encoding/hex"
	"fmt"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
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
	Model  model.Engine    `json:"model"`
	Rule   composed.Rule   `json:"rule"`
	Choice composed.Choice `json:"choice"`
}
type ComposedPoWDeps struct {
	Model  model.Engine      `json:"model"`
	Rule   composed.WorkRule `json:"rule"`
	Choice composed.Choice   `json:"choice"`
}

func composedConfig(c ComposedConfig) (composed.Config, error) {
	producer, e := hex.DecodeString(c.Producer)
	if e != nil {
		return composed.Config{}, fmt.Errorf("invalid producer hex: %w", e)
	}
	return composed.Config{Network: c.Network, ReferenceBody: c.ReferenceBody, GenesisTime: c.GenesisTime, Producer: producer, StateCommitment: c.StateCommitment}, nil
}
func NewComposed(c ComposedConfig, d ComposedDeps) (core.Protocol, error) {
	cfg, e := composedConfig(c)
	if e != nil {
		return nil, e
	}
	return composed.New(cfg, d.Model, d.Rule, d.Choice)
}
func NewComposedPoW(c ComposedConfig, d ComposedPoWDeps) (consensuscap.WorkProtocol, error) {
	cfg, e := composedConfig(c)
	if e != nil {
		return nil, e
	}
	return composed.NewPoW(cfg, d.Model, d.Rule, d.Choice)
}
func init() {
	pluginkit.Register("protocol/composed", NewComposed)
	pluginkit.Register("protocol/composed-pow", NewComposedPoW)
}
