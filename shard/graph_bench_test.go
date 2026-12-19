package shard

import (
	"fmt"
	"testing"
)

func fullNodeFixture(tb testing.TB, n uint64, vm bool) (*Manifest, Node) {
	tb.Helper()
	mf := sample(n, 4)
	if vm {
		mf.Contracts.Runtime = ContractRuntime
	}
	if err := mf.Validate(); err != nil {
		tb.Fatal(err)
	}
	node := Node{Directory: "node", Verify: VerifyFull, Follow: map[uint64]Endpoint{}}
	for id := uint64(2); id <= n; id++ {
		node.Follow[id] = Endpoint{API: fmt.Sprintf("127.0.0.1:%d", 9000+id)}
	}
	return mf, node
}

// Each iteration constructs a full node's plugin graph from a cold manifest.
// Excludes YAML rendering, key generation and node startup.
func BenchmarkFullGraph(b *testing.B) {
	for _, tc := range []struct {
		n  uint64
		vm bool
	}{{1, false}, {4, false}, {8, false}, {16, false}, {4, true}} {
		b.Run(fmt.Sprintf("shards=%d/vm=%t", tc.n, tc.vm), func(b *testing.B) {
			mf, node := fullNodeFixture(b, tc.n, tc.vm)
			b.ReportAllocs()
			for b.Loop() {
				graph, err := Graph(mf, 1, "s0-v00", node)
				if err != nil || len(graph) == 0 {
					b.Fatalf("graph: %v", err)
				}
			}
		})
	}
}
