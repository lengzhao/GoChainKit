package bench

import (
	"context"
	"fmt"
	"testing"
)

// BenchmarkRestart times storage/kv Start on an existing bolt file: open,
// format/protocol/genesis binding, head block revalidation, full head-state
// tree verification and commitment, and (branch mode) branch graph
// revalidation. This is the ledger part of node Start; the runner adds no
// chain-size dependent work. The OS page cache is warm (the file was just
// written or copied); cold-disk reads are not measured.
//
//	height=H  constant ~1000-entry state, 10 tx/block (GCK_BENCH_HEIGHTS)
//	state=S   S entries grown 100 per block (GCK_BENCH_STATES)
//	sides=N   branch mode with N side chains (GCK_BENCH_SIDES, base GCK_BENCH_BASE)
func BenchmarkRestart(b *testing.B) {
	var cases []struct {
		name string
		spec fixtureSpec
	}
	add := func(name string, spec fixtureSpec) {
		cases = append(cases, struct {
			name string
			spec fixtureSpec
		}{name, spec})
	}
	for _, h := range envInts(b, "GCK_BENCH_HEIGHTS", []int{1_000, 10_000}) {
		for _, mode := range []string{modeLinear, modeBranch} {
			add(fmt.Sprintf("%s/height=%d", mode, h), heightSpec(mode, h))
		}
	}
	for _, s := range envInts(b, "GCK_BENCH_STATES", []int{1_000, 10_000, 100_000}) {
		for _, mode := range []string{modeLinear, modeBranch} {
			add(fmt.Sprintf("%s/state=%d", mode, s), diskSpec(mode, s))
		}
	}
	base := envInt(b, "GCK_BENCH_BASE", 1_000)
	for _, sides := range envInts(b, "GCK_BENCH_SIDES", []int{0, 10, 100}) {
		add(fmt.Sprintf("branch/base=%d/sides=%d", base, sides), sideSpec(base, sides))
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			f := getFixture(b, c.spec)
			path := copyFixture(b, f.path)
			p, _ := protocols(b, c.spec.mode)
			size := float64(fileSizeOf(b, path))
			b.ResetTimer()
			b.ReportMetric(size, "file-bytes")
			for i := 0; i < b.N; i++ {
				s := startLedger(b, p, path)
				b.StopTimer()
				if err := s.Stop(context.Background()); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}
