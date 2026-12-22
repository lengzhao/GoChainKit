package shard

import (
	"bytes"
	"encoding/json"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

func TestPlatformPlanIsolation(t *testing.T) {
	mf, node := fullNodeFixture(t, 4, false)
	plan, err := BuildPlatformPlan(mf)
	if err != nil {
		t.Fatal(err)
	}
	render := func(t *testing.T) []byte {
		t.Helper()
		data, err := plan.GraphYAML(1, "s0-v00", node)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	want := render(t)
	mf.Shards[0].Members[0].Key.Bytes[0] ^= 1
	mf.Shards[1].Allocations = nil
	mf.SlotSeconds++
	for range 4 {
		t.Run("render", func(t *testing.T) {
			t.Parallel()
			graph, err := plan.graph(1, "s0-v00", node)
			if err != nil {
				t.Fatal(err)
			}
			proto := graph[ShardPrefix(1)+"protocol"].(map[string]any)
			layout := proto["config"].(map[string]any)["shard"].(*shardcap.Layout)
			if layout.Chains[2].Genesis != plan.genesis[2].ID {
				t.Fatal("wrong neighbor genesis")
			}
			delete(layout.Chains, 2)
			if !bytes.Equal(render(t), want) {
				t.Fatal("manifest or graph mutation changed plan output")
			}
		})
	}
}

func TestProfileSelection(t *testing.T) {
	mf, node := fullNodeFixture(t, 1, false)
	original := mf.PlatformID()
	mf.Profile = DefaultProfile
	if mf.PlatformID() != original {
		t.Fatal("explicit default changed identity")
	}
	mf.Profile = "test-custom"
	raw, err := mf.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := Parse(raw)
	if err != nil || parsed.Profile != mf.Profile || parsed.PlatformID() == original {
		t.Fatal("profile not bound to manifest", err)
	}
	plan, err := BuildPlatformPlan(parsed)
	if err != nil {
		t.Fatal(err)
	}
	full, err := plan.graph(1, "s0-v00", node)
	if err != nil {
		t.Fatal(err)
	}
	if full["neighbor-hub"].(map[string]any)["use"] != "test/hub" {
		t.Fatal("hub ignored")
	}
	node.Verify = VerifyLocal
	local, err := plan.graph(1, "s0-v00", node)
	if err != nil {
		t.Fatal(err)
	}
	nested, err := plan.nestedGraph(1, "node", Endpoint{}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		graph  map[string]any
		prefix string
	}{{full, ShardPrefix(1)}, {local, ""}, {nested, ""}} {
		if tc.graph[tc.prefix+"selector"].(map[string]any)["use"] != "test/selector" {
			t.Fatal("selector ignored")
		}
		pool := tc.graph[tc.prefix+"pool"].(map[string]any)["config"].(map[string]any)
		if pool["maxPerSender"] != 19 && pool["maxPerSender"] != json.Number("19") {
			t.Fatal("policy ignored")
		}
	}
	mf.Profile = "not-registered"
	if _, err := BuildPlatformPlan(mf); err == nil {
		t.Fatal("unknown profile accepted")
	}
}

func TestScopePreservesPluginTemplates(t *testing.T) {
	scope := GraphScope{prefix: "s1-", shared: map[string]any{"keys": true}}
	deps := map[string]any{"resources": []string{"keys", "api"}, "ledger": "ledger"}
	for range 2 {
		out := scope.Plugin("test/role", nil, deps)["deps"].(map[string]any)
		resources := out["resources"].([]string)
		if resources[0] != "keys" || resources[1] != "s1-api" || out["ledger"] != "s1-ledger" {
			t.Fatal(out)
		}
	}
	if deps["resources"].([]string)[1] != "api" || deps["ledger"] != "ledger" {
		t.Fatal(deps)
	}
}
