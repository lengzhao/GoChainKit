package composed_test

import (
	"context"
	"testing"

	modelcap "github.com/lengzhao/GoChainKit/cap/model"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/pluginkit"
	"github.com/lengzhao/pluginkit/build"
)

type protocolPair struct {
	First  core.Protocol `json:"first"`
	Second core.Protocol `json:"second"`
}
type pairConfig struct{}

func init() {
	pluginkit.Register("test/composed-network-pair", func(_ pairConfig, d protocolPair) (*protocolPair, error) { return &d, nil })
}

// One configured model can be used by two protocols without mutating either
// instance. Network is supplied exclusively by each protocol configuration.
func TestConfiguredModelsDeriveNetworkFromProtocol(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config map[string]any
	}{
		{"account", map[string]any{}}, {"utxo", map[string]any{}},
		{"bitcoin", map[string]any{"genesisTime": int64(1700000000)}},
		{"evm", map[string]any{"chainID": "1337"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph := map[string]any{
				"model": map[string]any{"use": "model/" + tc.name, "config": tc.config},
				"rule":  map[string]any{"use": "protocol/composed/pow"},
			}
			if tc.name == "account" {
				graph["model"].(map[string]any)["deps"] = map[string]any{"signatures": "verifier"}
				graph["verifier"] = map[string]any{"use": "keystore/ed25519/verifier"}
			}
			for _, network := range []string{"first", "second"} {
				graph[network] = map[string]any{"use": "protocol/composed/pow-protocol", "config": map[string]any{"network": network, "genesisTime": int64(1700000000)}, "deps": map[string]any{"model": "model", "rule": "rule", "choice": "rule"}}
			}
			graph["pair"] = map[string]any{"use": "test/composed-network-pair", "deps": map[string]any{"first": "first", "second": "second"}}
			pair, _, err := build.Build[*protocolPair](context.Background(), graph, "pair")
			if err != nil {
				t.Fatal(err)
			}
			first, second := pair.First, pair.Second
			for i, p := range []core.Protocol{first, second} {
				want := []string{"first", "second"}[i]
				if p.Protocol().Network != want || p.(modelcap.Provider).ExecutionModel().Protocol().Network != want {
					t.Fatalf("network not derived: %v", p.Protocol())
				}
			}
			if first.(modelcap.Provider).ExecutionModel() == second.(modelcap.Provider).ExecutionModel() {
				t.Fatal("shared mutable engine")
			}
		})
	}
}
