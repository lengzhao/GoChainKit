package bench

import (
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

const (
	sideLen    = 3 // blocks per stored side chain
	reorgDepth = 4 // canonical blocks detached per reorg
)

func sideSpec(base, sides int) fixtureSpec {
	return fixtureSpec{mode: modeBranch, blocks: base, txs: heightTxs, keySpace: heightKeys, sides: sides, sideLen: sideLen}
}

// BenchmarkBranches measures the pow preset (branch ledger) with N stored side
// chains of sideLen blocks each, forked evenly along a main chain of
// GCK_BENCH_BASE blocks. Sub-benchmarks:
//
//	import-side  replication/importer of a peer block on a fresh fork 8 below the
//	             head (stored, not canonical; no reorg)
//	reorg        replication/importer of the block that makes a reorgDepth-deep side
//	             branch heavier: choice, reorg plan and canonical index switch
//	storage      logical bytes added per stored side block, from bucket deltas
//	             against the sides=0 fixture (metric only)
func BenchmarkBranches(b *testing.B) {
	base := envInt(b, "GCK_BENCH_BASE", 1_000)
	for _, sides := range envInts(b, "GCK_BENCH_SIDES", []int{0, 10, 100}) {
		spec := sideSpec(base, sides)
		prefix := fmt.Sprintf("base=%d/sides=%d", base, sides)
		b.Run(prefix+"/import-side", func(b *testing.B) {
			n, _ := openFixture(b, spec)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				parent := n.ancestor(b, n.head(b), 8)
				acct := newAccount(fmt.Sprintf("fork-%d", i))
				blk, _ := n.child(b, parent, sideTxs(b, acct, heightTxs))
				b.StartTimer()
				if err := n.imp.Import(n.ctx, blk, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(prefix+"/reorg", func(b *testing.B) {
			n, _ := openFixture(b, spec)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				head := n.head(b)
				acct := newAccount(fmt.Sprintf("reorg-%d", i))
				// reorgDepth side blocks tie with the canonical suffix (ties keep
				// the head); the next one is heavier and switches the head.
				tip := n.sideChain(b, n.ancestor(b, head, reorgDepth), reorgDepth, acct, heightTxs)
				if n.head(b) != head {
					b.Fatal("tie switched head")
				}
				blk, _ := n.child(b, tip, sideTxs(b, acct, heightTxs))
				b.StartTimer()
				if err := n.imp.Import(n.ctx, blk, nil); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if n.head(b) != blk.ID() {
					b.Fatal("no reorg")
				}
				b.StartTimer()
			}
			b.ReportMetric(reorgDepth, "detached/op")
		})
		if sides == 0 {
			continue
		}
		b.Run(prefix+"/storage", func(b *testing.B) {
			with := getFixture(b, spec)
			without := getFixture(b, sideSpec(base, 0))
			wb, ob := bucketBytes(b, with.path), bucketBytes(b, without.path)
			blocks := float64(sides * sideLen)
			var total int64
			for name, v := range wb {
				total += v - ob[name]
			}
			b.ReportMetric(0, "ns/op") // a measurement, not a timing
			b.ReportMetric(float64(total)/blocks, "B/side-block")
			if _, ok := wb["branches"]; ok { // storage formats before 5
				b.ReportMetric(float64(wb["branches"]-ob["branches"])/blocks, "branches-B/side-block")
			}
			b.ReportMetric(float64(wb["branchLinks"]-ob["branchLinks"])/blocks, "branchLinks-B/side-block")
			b.ReportMetric(float64(wb["nodes"]-ob["nodes"])/blocks, "nodes-B/side-block")
			b.ReportMetric(float64(fileSizeOf(b, with.path)-fileSizeOf(b, without.path))/blocks, "file-B/side-block")
		})
	}
}

func sideTxs(b *testing.B, acct *account, count int) []core.Transaction {
	out := make([]core.Transaction, count)
	for i := range out {
		out[i] = acct.tx(b, fmt.Sprintf("f%x-%d", acct.key[32:36], acct.nonce), 64)
	}
	return out
}
