package bench

import (
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/api/height"
	"github.com/lengzhao/GoChainKit/core"
)

// BenchmarkLedgerStages advances identical fixtures for both write stages.
// Keep the untimed stage in the loop so each iteration uses fresh transactions.
func BenchmarkLedgerStages(b *testing.B) {
	h := envInt(b, "GCK_BENCH_BASE", 1000)
	if h < 10 {
		b.Fatal("GCK_BENCH_BASE must be at least 10")
	}
	spec := heightSpec(modeBranch, h)
	for _, stage := range []string{"execute", "commit"} {
		b.Run(stage, func(b *testing.B) {
			n, _ := openFixture(b, spec)
			parent := n.head(b)
			p := n.bp()
			b.ReportAllocs()
			b.ResetTimer()
			b.StopTimer()
			for i := 0; i < b.N; i++ {
				txs := make([]core.Transaction, heightTxs)
				for k := range txs {
					txs[k] = n.main.tx(b, fmt.Sprintf("k%012d", n.keyN%heightKeys), 64)
					n.keyN++
				}
				pb, err := n.store.Block(n.ctx, parent)
				if err != nil {
					b.Fatal(err)
				}
				draft, err := p.Draft(n.ctx, pb, txs)
				if err != nil {
					b.Fatal(err)
				}
				snap, err := n.store.Snapshot(n.ctx, parent)
				if err != nil {
					b.Fatal(err)
				}
				if stage == "execute" {
					b.StartTimer()
				}
				result, err := n.exec.Execute(n.ctx, snap, draft)
				if stage == "execute" {
					b.StopTimer()
				}
				snap.Close()
				if err != nil {
					b.Fatal(err)
				}
				blk, err := p.Finalize(n.ctx, draft, result)
				if err != nil {
					b.Fatal(err)
				}
				result.BlockID = blk.ID()
				if stage == "commit" {
					b.StartTimer()
				}
				_, err = n.store.Import(n.ctx, parent, blk, result)
				if stage == "commit" {
					b.StopTimer()
				}
				if err != nil {
					b.Fatal(err)
				}
				parent = blk.ID()
				if n.head(b) != parent {
					b.Fatal("import did not advance head")
				}
			}
			b.ReportMetric(float64(b.N*heightTxs)/b.Elapsed().Seconds(), "tx/s")
		})
	}
	b.Run("query", func(b *testing.B) {
		n, _ := openFixture(b, spec)
		idx, err := height.New(height.Config{}, height.Deps{Protocol: n.bp(), Ledger: n.store})
		if err != nil {
			b.Fatal(err)
		}
		head := n.head(b)
		want := n.ancestor(b, head, 10)
		target := n.height(b, head) - 10
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			blk, err := idx.AtHeight(n.ctx, head, target)
			if err != nil {
				b.Fatal(err)
			}
			if blk.ID() != want {
				b.Fatal("unexpected ancestor")
			}
		}
		b.StopTimer()
		b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "queries/s")
	})
}
