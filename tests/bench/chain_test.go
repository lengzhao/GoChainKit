// Package bench holds the performance baseline. It drives the real KV protocol,
// FIFO selector, basic builder and ledger so numbers reflect the production
// build+commit path, not a stub. Run: go test ./tests/bench -run '^$' -bench . -benchmem
package bench

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	"github.com/lengzhao/GoChainKit/core"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	storage "github.com/lengzhao/GoChainKit/storage"
	backend "github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/GoChainKit/tests/signertest"
	"github.com/lengzhao/GoChainKit/tests/testledger"
)

const txsPerBlock = 100

// lastBoltPath is the file of the most recent bolt chain, for disk metrics.
var lastBoltPath string

type ledger interface {
	core.Ledger
	core.StateStore
}

type chain struct {
	ctx    context.Context
	p      core.Protocol
	ledger ledger
	pool   core.Mempool
	build  core.BlockBuilder
	key    ed25519.PrivateKey
	nonce  uint64
	keyN   uint64
}

func newChain(b *testing.B, kind string) *chain {
	b.Helper()
	ctx := context.Background()
	// A "-tree" suffix selects the state-tree/v1 commitment scheme.
	commitment := ""
	if strings.HasSuffix(kind, "-tree") {
		kind, commitment = strings.TrimSuffix(kind, "-tree"), "state-tree/v1"
	}
	p, err := kv.New(kv.Config{ChainID: "bench", StateCommitment: commitment})
	if err != nil {
		b.Fatal(err)
	}
	var l ledger
	switch kind {
	case "memory":
		m, err := testledger.Open(storage.KVDeps{Protocol: p})
		if err != nil {
			b.Fatal(err)
		}
		l = m
	case "bolt":
		path := filepath.Join(b.TempDir(), "chain.db")
		lastBoltPath = path
		be, err := backend.NewBolt(backend.BoltConfig{Path: path})
		if err != nil {
			b.Fatal(err)
		}
		s, err := storage.NewKV(storage.KVConfig{}, storage.KVDeps{Backend: be, Protocol: p})
		if err != nil {
			b.Fatal(err)
		}
		if err := s.Start(ctx); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { _ = s.Stop(context.Background()) })
		l = s
	default:
		b.Fatal(kind)
	}
	pool, err := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10 * txsPerBlock, MaxBytes: 64 << 20}, mempool.Deps{Protocol: p})
	if err != nil {
		b.Fatal(err)
	}
	sel, err := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: p})
	if err != nil {
		b.Fatal(err)
	}
	ex, err := kv.NewExecutor(p)
	if err != nil {
		b.Fatal(err)
	}
	bl, err := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 64 << 20}, builder.Deps{Protocol: p, Pool: pool, Ledger: l, Executor: ex, Selector: sel})
	if err != nil {
		b.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(nil)
	return &chain{ctx: ctx, p: p, ledger: l, pool: pool, build: bl, key: priv}
}

// fill queues n distinct-key transactions (signing is excluded from timings).
func (c *chain) fill(b *testing.B, n int) {
	b.Helper()
	for i := 0; i < n; i++ {
		c.nonce++
		c.keyN++
		t := kv.Transaction{ChainID: "bench", Nonce: c.nonce, Key: []byte(fmt.Sprintf("k%012d", c.keyN)), Value: make([]byte, 64)}
		if err := t.Sign(b.Context(), signertest.Local(c.key)); err != nil {
			b.Fatal(err)
		}
		w, err := kv.WrapTransaction(t)
		if err != nil {
			b.Fatal(err)
		}
		if err := c.pool.Add(c.ctx, w); err != nil {
			b.Fatal(err)
		}
	}
}

// step builds and commits one block, returning built transaction count.
func (c *chain) step(b *testing.B, timed *testing.B) {
	head, err := c.ledger.Head(c.ctx)
	if err != nil {
		b.Fatal(err)
	}
	blk, res, err := c.build.Build(c.ctx, head)
	if err != nil {
		b.Fatal(err)
	}
	if err := c.ledger.Commit(c.ctx, head, blk, res); err != nil {
		b.Fatal(err)
	}
	txs, err := c.p.Transactions(blk)
	if err != nil {
		b.Fatal(err)
	}
	ids := make([]core.ID, len(txs))
	for i, t := range txs {
		ids[i] = t.ID()
	}
	if err := c.pool.Remove(c.ctx, ids); err != nil {
		b.Fatal(err)
	}
}

func (c *chain) grow(b *testing.B, entries int) {
	for c.keyN < uint64(entries) {
		c.fill(b, txsPerBlock)
		c.step(b, b)
	}
}

// BenchmarkBlock measures one full block (txsPerBlock txs): snapshot, execute,
// state commitment, validation and atomic commit, against a pre-grown state.
// ns/op is per block; tx/s is derived. Cost growth across state sizes exposes
// the full-snapshot / full-state-root scan.
func BenchmarkBlock(b *testing.B) {
	for _, kind := range []string{"memory", "bolt", "bolt-tree"} {
		for _, entries := range []int{1_000, 10_000, 50_000} {
			b.Run(fmt.Sprintf("%s/state=%d", kind, entries), func(b *testing.B) {
				c := newChain(b, kind)
				c.grow(b, entries)
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					c.fill(b, txsPerBlock)
					b.StartTimer()
					c.step(b, b)
				}
				b.StopTimer()
				b.ReportMetric(float64(txsPerBlock)*float64(b.N)/b.Elapsed().Seconds(), "tx/s")
			})
		}
	}
}

// BenchmarkStateCommitment isolates the reference full-scan state root over n
// entries (CommitState with an empty base). It is the baseline an incremental
// commitment scheme should beat; the name is kept for CI bench-smoke.
func BenchmarkStateCommitment(b *testing.B) {
	p, err := kv.New(kv.Config{ChainID: "bench"})
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("entries=%d", n), func(b *testing.B) {
			state := make(map[string][]byte, n)
			for i := 0; i < n; i++ {
				state[fmt.Sprintf("k%012d", i)] = make([]byte, 64)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := p.CommitState(context.Background(), nil, state, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkSnapshotGet measures opening the head state and reading one key,
// the path every block's builder, coordinator and importer take.
func BenchmarkSnapshotGet(b *testing.B) {
	for _, entries := range []int{1_000, 10_000, 50_000} {
		b.Run(fmt.Sprintf("bolt/state=%d", entries), func(b *testing.B) {
			c := newChain(b, "bolt")
			c.grow(b, entries)
			head, err := c.ledger.Head(c.ctx)
			if err != nil {
				b.Fatal(err)
			}
			key := []byte(fmt.Sprintf("k%012d", entries/2))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				snap, err := c.ledger.Snapshot(c.ctx, head)
				if err != nil {
					b.Fatal(err)
				}
				_, _ = snap.Get(c.ctx, key)
				snap.Close()
			}
		})
	}
}

// BenchmarkDiskPerBlock reports bolt file growth per committed block against
// a pre-grown state (bytes/block), the storage cost of keeping every version.
func BenchmarkDiskPerBlock(b *testing.B) {
	for _, entries := range []int{1_000, 10_000} {
		b.Run(fmt.Sprintf("bolt/state=%d", entries), func(b *testing.B) {
			c := newChain(b, "bolt")
			c.grow(b, entries)
			const blocks = 20
			before := fileSize(b, lastBoltPath)
			for i := 0; i < blocks; i++ {
				c.fill(b, txsPerBlock)
				c.step(b, b)
			}
			after := fileSize(b, lastBoltPath)
			b.ReportMetric(float64(after-before)/blocks, "bytes/block")
			b.ReportMetric(float64(after), "file-bytes")
		})
	}
}

func fileSize(b *testing.B, path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return st.Size()
}
