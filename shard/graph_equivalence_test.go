package shard

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/lengzhao/pluginkit/app/configio"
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
				g, err = NestedGraph(mf, 2, "node", Endpoint{})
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

func TestGraphExactTime(t *testing.T) {
	mf := sample(2, 4)
	mf.GenesisTime = 9007199254740993
	g, err := NestedGraph(mf, 2, "node", Endpoint{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte("9007199254740993")) {
		t.Error("nested graph lost precision")
	}
	data, err := GraphYAML(mf, 2, "s1-v00", Node{Directory: "node", Verify: VerifyLocal, Trusted: map[uint64][]string{1: {"http://localhost:9999"}}, Neighbors: map[uint64][]string{1: {"http://localhost:9999"}}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := configio.Decode(configio.Document{Data: data})
	if err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("9007199254740993")) {
		t.Error("yaml lost precision")
	}
}
