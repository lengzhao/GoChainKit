package shard

import (
	"bytes"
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
			if layout.Chains[2].Genesis != plan.genesis[2].ID() {
				t.Fatal("wrong neighbor genesis")
			}
			delete(layout.Chains, 2)
			if !bytes.Equal(render(t), want) {
				t.Fatal("manifest or graph mutation changed plan output")
			}
		})
	}
}
