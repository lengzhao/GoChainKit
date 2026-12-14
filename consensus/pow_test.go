package consensus

import (
	"context"
	"errors"
	"fmt"
	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	networkcap "github.com/lengzhao/GoChainKit/cap/network"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/routertest"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
	replication "github.com/lengzhao/GoChainKit/replication"
	storage "github.com/lengzhao/GoChainKit/storage"
	"math/big"
	"testing"
	"time"
)

func TestPoWRejectsMissingDependencies(t *testing.T) {
	if _, err := NewPoW(PoWConfig{Interval: "1ms"}, PoWDeps{}); err == nil {
		t.Fatal("accepted missing dependencies")
	}
}
func TestPoWCommittedCancellationIsFatal(t *testing.T) {
	if transientProduction(&core.CommittedError{BlockID: "committed", Cause: context.Canceled}) {
		t.Fatal("committed maintenance failure swallowed as cancellation")
	}
	if transientProduction(errors.Join(context.Canceled, errors.New("disk failure"))) {
		t.Fatal("mixed cancellation swallowed")
	}
	if !transientProduction(fmt.Errorf("mining canceled: %w", context.Canceled)) {
		t.Fatal("pure cancellation not retryable")
	}
	// A sharded block whose neighbor data vanished between drafting and
	// execution waits for the next tick instead of stopping the node.
	if !transientProduction(fmt.Errorf("execute: list: %w", fmt.Errorf("neighbor data unavailable: %w", chaincap.ErrDependency))) {
		t.Fatal("missing dependency stops production")
	}
	// The import of an own block that raced a neighbor reorg fails with
	// several dependency causes at once (diverged view, reference no
	// longer canonical): still transient.
	both := fmt.Errorf("shard 1@91: %w", fmt.Errorf("%w: %w: shard 1 slot 91", fmt.Errorf("unavailable: %w", chaincap.ErrDependency), fmt.Errorf("not canonical: %w", chaincap.ErrDependency)))
	if !transientProduction(both) {
		t.Fatal("dependency failure with several causes stops production")
	}
	if transientProduction(errors.Join(fmt.Errorf("%w", chaincap.ErrDependency), errors.New("disk failure"))) {
		t.Fatal("dependency mixed with a local failure swallowed")
	}
}

type barrierCleanupPool struct {
	core.Mempool
	entered, release chan struct{}
	err              error
}

func (p *barrierCleanupPool) Remove(context.Context, []core.ID) error {
	close(p.entered)
	<-p.release
	return p.err
}

type nullPoWNetwork struct {
	networkcap.Network
	descriptor core.ProtocolDescriptor
}

func (n nullPoWNetwork) Protocol() core.ProtocolDescriptor { return n.descriptor }
func (nullPoWNetwork) Handle(networkcap.Handler) error     { return nil }
func (nullPoWNetwork) Peers() []string                     { return nil }

type boundPoWHost struct {
	core.ConsensusHost
	owner *core.LedgerIdentity
}

func (h boundPoWHost) LedgerID() *core.LedgerIdentity { return h.owner }
func TestPoWShutdownPreservesCommittedCleanupFailure(t *testing.T) {
	p, _ := pow.New(pow.Config{ChainID: "shutdown"})
	ledger, e := storage.NewMemory(storage.MemoryConfig{}, storage.Deps{Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	base, _ := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, mempool.Deps{Protocol: p})
	failure := errors.New("cleanup failed after shutdown")
	pool := &barrierCleanupPool{Mempool: base, entered: make(chan struct{}), release: make(chan struct{}), err: failure}
	baseProtocol, _ := kv.New(kv.Config{ChainID: p.Protocol().Network})
	inner, _ := kv.NewExecutor(baseProtocol)
	ex, _ := pow.NewExecutor(p, inner)
	sel, _ := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: p})
	b, e := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 4096}, builder.Deps{Protocol: p, Ledger: ledger, Pool: pool, Executor: ex, Selector: sel})
	if e != nil {
		t.Fatal(e)
	}
	imp, e := replication.NewImporter(replication.ImportConfig{}, replication.ImportDeps{Rules: p, Ledger: ledger, Executor: ex, Pool: pool})
	if e != nil {
		t.Fatal(e)
	}
	rep, e := replication.NewSync(replication.SyncConfig{Interval: "1h"}, replication.SyncDeps{Rules: p, Ledger: ledger, Pool: pool, Router: routertest.Start(t, nullPoWNetwork{descriptor: p.Protocol()}), Network: nullPoWNetwork{descriptor: p.Protocol()}, Importer: imp})
	if e != nil {
		t.Fatal(e)
	}
	c, e := NewPoW(PoWConfig{Interval: "1ms"}, PoWDeps{Protocol: p, Ledger: ledger, Builder: b, Importer: imp, Replication: rep})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, boundPoWHost{owner: ledger.LedgerID()}) }()
	select {
	case <-pool.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("did not reach committed cleanup")
	}
	cancel()
	close(pool.release)
	select {
	case e := <-done:
		var committed *core.CommittedError
		if !errors.As(e, &committed) || !errors.Is(e, failure) {
			t.Fatal("shutdown lost committed error", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown stuck")
	}
}

type powTestProtocol struct{ consensuscap.WorkProtocol }

func (powTestProtocol) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "test", Version: "1", Network: "test"}
}

type workLedger struct {
	core.LedgerReader
	head core.ID
}

func (l *workLedger) Head(context.Context) (core.ID, error) { return l.head, nil }
func (l *workLedger) Block(_ context.Context, id core.ID) (core.Block, error) {
	return workBlock(id), nil
}

type workBlock core.ID

func (b workBlock) ID() core.ID { return core.ID(b) }

type workProtocol struct{ consensuscap.WorkProtocol }

func (workProtocol) Work(b core.Block) (*big.Int, error) {
	if b.ID() == "genesis" {
		return new(big.Int), nil
	}
	return new(big.Int).Lsh(big.NewInt(1), 70), nil
}

type workRecorder struct{ values []float64 }

func (r *workRecorder) WorkDifficulty(v float64) { r.values = append(r.values, v) }

func TestPoWReportsHeadWorkOncePerHead(t *testing.T) {
	ledger := &workLedger{head: "genesis"}
	rec := &workRecorder{}
	p := &powConsensus{PoWDeps: PoWDeps{Protocol: workProtocol{}, Ledger: ledger, Observer: rec}}
	var last core.ID
	p.reportWork(context.Background(), &last)
	ledger.head = "b1"
	p.reportWork(context.Background(), &last)
	p.reportWork(context.Background(), &last)
	if len(rec.values) != 1 || rec.values[0] != 1<<70 {
		t.Fatalf("reports %v", rec.values)
	}
	(&powConsensus{PoWDeps: PoWDeps{Protocol: workProtocol{}, Ledger: ledger}}).reportWork(context.Background(), new(core.ID))
}
