package shard

import (
	"encoding/json"
	"testing"
)

func TestGraphDependenciesResolve(t *testing.T) {
	mf := sample(2, 4)
	for _, vm := range []bool{false, true} {
		if vm {
			mf.Contracts.Runtime = ContractRuntime
		}
		for _, mode := range []string{VerifyFull, VerifyLocal, "nested"} {
			var g map[string]any
			var err error
			if mode == "nested" {
				g, err = NestedGraph(mf, 2, "node", Endpoint{}, "key")
			} else {
				var trust map[uint64][]string
				if mode == VerifyLocal {
					trust = map[uint64][]string{1: {"http://localhost:9999"}}
				}
				g, err = Graph(mf, 2, "s1-v00", Node{Trusted: trust, Verify: mode, Directory: "node", Follow: map[uint64]Endpoint{1: {API: "root"}}, Neighbors: map[uint64][]string{1: {"http://localhost:9999"}}})
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(g)
			if err != nil {
				t.Fatal(err)
			}
			// Normalize typed dependency lists just as a config reader does.
			var plugins map[string]struct{ Deps map[string]any }
			if err := json.Unmarshal(data, &plugins); err != nil {
				t.Fatal(err)
			}
			for name, plugin := range plugins {
				for key, v := range plugin.Deps {
					refs, ok := v.([]any)
					if !ok {
						refs = []any{v}
					}
					for _, ref := range refs {
						if _, exists := plugins[ref.(string)]; !exists {
							t.Errorf("vm=%t %s: %s.%s missing %s", vm, mode, name, key, ref)
						}
					}
				}
			}
		}
	}
}
