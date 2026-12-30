package replication

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/observe"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
	storage "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/signertest"
	"github.com/lengzhao/GoChainKit/tests/testledger"
)

type executeCounter struct {
	core.Executor
	calls atomic.Int32
}

func (e *executeCounter) Execute(ctx context.Context, s core.StateReader, b core.Block) (core.ExecutionResult, error) {
	e.calls.Add(1)
	return e.Executor.Execute(ctx, s, b)
}

type powSource struct {
	t      *testing.T
	ctx    context.Context
	ledger *storage.KVStore
	build  core.BlockBuilder
	pool   core.Mempool
}

// powFixture returns a protocol, an executor and a constructor for source
// ledgers on which test chains are mined.
func powFixture(t *testing.T, chain string) (core.Protocol, core.Executor, func() *powSource) {
	p, e := pow.New(pow.Config{ChainID: chain})
	if e != nil {
		t.Fatal(e)
	}
	base, _ := kv.New(kv.Config{ChainID: p.Protocol().Network})
	inner, _ := kv.NewExecutor(base)
	executor, _ := pow.NewExecutor(p, inner)
	return p, executor, func() *powSource {
		ledger, e := testledger.Open(storage.KVDeps{Protocol: p})
		if e != nil {
			t.Fatal(e)
		}
		pool, _ := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, mempool.Deps{Protocol: p})
		sel, _ := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: p})
		b, e := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 4096}, builder.Deps{Protocol: p, Ledger: ledger, Pool: pool, Executor: executor, Selector: sel})
		if e != nil {
			t.Fatal(e)
		}
		return &powSource{t: t, ctx: context.Background(), ledger: ledger, build: b, pool: pool}
	}
}

// mine extends the source head n times and returns the blocks.
func (s *powSource) mine(n int) []core.Block {
	s.t.Helper()
	var out []core.Block
	for i := 0; i < n; i++ {
		h, _ := s.ledger.Head(s.ctx)
		b, r, e := s.build.Build(s.ctx, h)
		if e != nil {
			s.t.Fatal(e)
		}
		if _, e = s.ledger.Import(s.ctx, h, b, r); e != nil {
			s.t.Fatal(e)
		}
		out = append(out, b)
	}
	return out
}

// distinct queues a transaction so this source's next block differs from
// blocks other sources mine on the same parent.
func (s *powSource) distinct(p core.Protocol, value string) {
	s.t.Helper()
	tx := pow.Transaction{ChainID: p.Protocol().Network, Nonce: 1, Key: []byte("k"), Value: []byte(value)}
	if e := tx.Sign(s.ctx, signertest.Local(ed25519.NewKeyFromSeed(make([]byte, 32)))); e != nil {
		s.t.Fatal(e)
	}
	wrapped, _ := pow.WrapTransaction(tx)
	if e := s.pool.Add(s.ctx, wrapped); e != nil {
		s.t.Fatal(e)
	}
}

func newLocal(t *testing.T, p core.Protocol, executor core.Executor, c storage.SideBranchConfig, ic ImportConfig) (*storage.KVStore, replicationcap.BlockImporter, *executeCounter, *recorder) {
	t.Helper()
	ledger, e := testledger.OpenWithConfig(storage.KVConfig{SideBranches: c}, storage.KVDeps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	pool, _ := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, mempool.Deps{Protocol: p})
	counting := &executeCounter{Executor: executor}
	obs := &recorder{}
	imp, e := NewImporter(ic, ImportDeps{Rules: p.(ImportProtocol), Ledger: ledger, Executor: counting, Pool: pool, Observer: obs})
	if e != nil {
		t.Fatal(e)
	}
	return ledger, imp, counting, obs
}

func importAll(t *testing.T, ctx context.Context, imp replicationcap.BlockImporter, blocks []core.Block) {
	t.Helper()
	for _, b := range blocks {
		if e := imp.Import(ctx, b, nil); e != nil {
			t.Fatal(e)
		}
	}
}

func sideReason(e error) string {
	var side *chaincap.SideBranchError
	if errors.As(e, &side) {
		return side.Reason
	}
	return ""
}

func TestImporterAcceptsFourBlockReorgFromPeer(t *testing.T) {
	ctx := replicationcap.WithPeer(context.Background(), "peer-a")
	p, executor, source := powFixture(t, "side-reorg")
	main, alt := source(), source()
	alt.distinct(p, "alt")
	local, imp, _, obs := newLocal(t, p, executor, storage.SideBranchConfig{}, ImportConfig{})
	importAll(t, ctx, imp, main.mine(4))
	importAll(t, ctx, imp, alt.mine(5))
	head, _ := local.Head(ctx)
	if altHead, _ := alt.ledger.Head(ctx); head != altHead {
		t.Fatal("heavier branch not adopted")
	}
	if len(obs.rejected) != 0 || len(obs.reorgs) != 1 || obs.reorgs[0] != 4 {
		t.Fatalf("rejected %v reorgs %v", obs.rejected, obs.reorgs)
	}
}

func TestImporterRejectsDeepForkBeforeExecution(t *testing.T) {
	ctx := context.Background()
	p, executor, source := powFixture(t, "side-depth")
	main, alt := source(), source()
	alt.distinct(p, "alt")
	_, imp, counting, obs := newLocal(t, p, executor, storage.SideBranchConfig{MaxForkDepth: 2}, ImportConfig{})
	importAll(t, ctx, imp, main.mine(4))
	calls := counting.calls.Load()
	e := imp.Import(ctx, alt.mine(1)[0], nil)
	if sideReason(e) != chaincap.SideForkDepth {
		t.Fatalf("deep fork: %v", e)
	}
	var local *replicationcap.LocalServiceError
	if errors.As(e, &local) {
		t.Fatal("admission refusal reported as local fault")
	}
	if counting.calls.Load() != calls {
		t.Fatal("deep fork executed")
	}
	if len(obs.rejected) != 1 || obs.rejected[0] != observe.RejectForkDepth {
		t.Fatalf("rejections %v", obs.rejected)
	}
}

func TestImporterPeerSideQuota(t *testing.T) {
	base := context.Background()
	a, b := replicationcap.WithPeer(base, "peer-a"), replicationcap.WithPeer(base, "peer-b")
	p, executor, source := powFixture(t, "side-quota")
	main, alt := source(), source()
	alt.distinct(p, "alt")
	mainBlocks := main.mine(3)
	altBlocks := alt.mine(2)
	local, imp, counting, obs := newLocal(t, p, executor, storage.SideBranchConfig{}, ImportConfig{PeerSideBlocks: 1, PeerSideWindow: "1h"})
	importAll(t, a, imp, mainBlocks)
	if e := imp.Import(a, altBlocks[0], nil); e != nil {
		t.Fatal(e)
	}
	calls := counting.calls.Load()
	if e := imp.Import(a, altBlocks[1], nil); sideReason(e) != chaincap.SidePeerQuota {
		t.Fatalf("quota: %v", e)
	}
	if counting.calls.Load() != calls {
		t.Fatal("over-quota block executed")
	}
	if e := imp.Import(b, altBlocks[1], nil); e != nil {
		t.Fatalf("other peer: %v", e)
	}
	// Extending the head is never limited, and local imports carry no peer.
	importAll(t, a, imp, main.mine(1))
	if _, e := local.Block(base, altBlocks[1].ID()); e != nil {
		t.Fatal(e)
	}
	if len(obs.rejected) != 1 || obs.rejected[0] != observe.RejectPeerQuota {
		t.Fatalf("rejections %v", obs.rejected)
	}
}

func TestPeerQuotaWindowAndBound(t *testing.T) {
	now := time.Unix(1000, 0)
	q := &peerQuota{limit: 1, window: time.Minute, now: func() time.Time { return now }, peers: map[string]*quotaEntry{}}
	q.charge("a", 1)
	if !q.exhausted("a") || q.exhausted("b") {
		t.Fatal("quota not per peer")
	}
	now = now.Add(time.Minute)
	if q.exhausted("a") {
		t.Fatal("window did not reset")
	}
	for i := 0; i < maxQuotaPeers+10; i++ {
		q.exhausted(string(rune(i)) + "peer")
	}
	if len(q.peers) > maxQuotaPeers {
		t.Fatalf("tracked %d peers", len(q.peers))
	}
}
