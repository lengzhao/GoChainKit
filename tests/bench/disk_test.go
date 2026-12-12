package bench

import (
	"fmt"
	"sort"
	"testing"
)

// diskSpec pre-grows state with 100 new keys per block.
func diskSpec(mode string, state int) fixtureSpec {
	return fixtureSpec{mode: mode, blocks: state / 100, txs: 100}
}

// BenchmarkDiskGrowth reports storage growth per block for blocks writing W new
// 64-byte keys each (W transactions, W+1 state writes including the nonce),
// on a state of GCK_BENCH_DISK_STATE entries (default 10000). Metrics are per
// block over GCK_BENCH_BLOCKS blocks:
//
//	file-B/block   bolt file growth (page granular; includes freelist/slack)
//	B/block        logical key+value bytes added across all buckets
//	<bucket>-B/block for blocks, nodes, branches, transactions, receipts,
//	               results and the small per-block index buckets
//	branches-dup   branches bytes / (blocks+transactions+receipts+results)
//	               bytes: the share of the branch record that repeats data
//	               already stored elsewhere (storage formats before 5 only)
//	branches-share branches bytes / all bytes added (formats before 5 only)
//	index-share    branchLinks+canonical bytes / all bytes added: the branch
//	               ledger's only per-block overhead in format 5 (branch mode)
//
// It is a measurement, not a timing: run with -benchtime=1x.
func BenchmarkDiskGrowth(b *testing.B) {
	state := envInt(b, "GCK_BENCH_DISK_STATE", 10_000)
	blocks := envInt(b, "GCK_BENCH_BLOCKS", 50)
	for _, mode := range []string{modeLinear, modeBranch} {
		for _, w := range envInts(b, "GCK_BENCH_WRITES", []int{1, 10, 100, 1000}) {
			b.Run(fmt.Sprintf("%s/state=%d/writes=%d", mode, state, w), func(b *testing.B) {
				spec := diskSpec(mode, state)
				f := getFixture(b, spec)
				path := copyFixture(b, f.path)
				before, beforeFile := bucketBytes(b, path), fileSizeOf(b, path)
				n := openNode(b, mode, path, 2*w)
				n.main.nonce, n.keyN = f.nonce, f.keyN
				for i := 0; i < blocks; i++ {
					n.queue(b, w, 0, 64)
					n.produce(b)
				}
				n.close(b)
				after, afterFile := bucketBytes(b, path), fileSizeOf(b, path)
				per := func(v int64) float64 { return float64(v) / float64(blocks) }
				var total int64
				names := make([]string, 0, len(after))
				for name := range after {
					names = append(names, name)
				}
				sort.Strings(names)
				for _, name := range names {
					d := after[name] - before[name]
					total += d
					if name != "meta" {
						b.ReportMetric(per(d), name+"-B/block")
					}
				}
				b.ReportMetric(0, "ns/op") // a measurement, not a timing
				b.ReportMetric(per(total), "B/block")
				b.ReportMetric(per(afterFile-beforeFile), "file-B/block")
				if _, ok := after["branchLinks"]; ok {
					index := after["branchLinks"] - before["branchLinks"] + after["canonical"] - before["canonical"]
					b.ReportMetric(float64(index)/float64(total), "index-share")
				}
				if d, ok := after["branches"]; ok {
					dup := float64(d - before["branches"])
					var rest int64
					for _, name := range []string{"blocks", "transactions", "receipts", "results"} {
						rest += after[name] - before[name]
					}
					b.ReportMetric(dup/float64(rest), "branches-dup")
					b.ReportMetric(dup/float64(total), "branches-share")
				}
			})
		}
	}
}
