package consensus

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	builder "github.com/lengzhao/GoChainKit/builder"
	selector "github.com/lengzhao/GoChainKit/builder/selector"
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	mempool "github.com/lengzhao/GoChainKit/mempool"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	powrules "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	replication "github.com/lengzhao/GoChainKit/replication"
	storage "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/routertest"
	"github.com/lengzhao/GoChainKit/tests/testledger"
)

type countedSeal struct {
	consensuscap.WorkProtocol
	calls atomic.Int32
}

func (p *countedSeal) Seal(ctx context.Context, b core.Block) (core.Block, error) {
	p.calls.Add(1)
	return p.WorkProtocol.Seal(ctx, b)
}
func TestPoWMinerExplicitlySealsFinalizedProposal(t *testing.T) {
	model, _ := account.New(account.Config{Signatures: gcked.Verifier{}, Network: "seal"})
	rule, _ := powrules.New(powrules.Config{})
	protocol, e := composed.NewPoW(composed.Config{Network: "seal", GenesisTime: time.Now().Add(-time.Hour).Unix()}, model, rule, rule)
	if e != nil {
		t.Fatal(e)
	}
	p := &countedSeal{WorkProtocol: protocol}
	ledger, e := testledger.Open(storage.KVDeps{Protocol: protocol})
	if e != nil {
		t.Fatal(e)
	}
	pool, _ := mempool.NewMemory(mempool.MemoryConfig{MaxTransactions: 10, MaxBytes: 4096}, mempool.Deps{Protocol: protocol})
	sel, _ := selector.NewFIFO(selector.FIFOConfig{}, selector.Deps{Protocol: protocol})
	executor, e := composed.NewExecutor(protocol, ledger)
	if e != nil {
		t.Fatal(e)
	}
	builder, e := builder.NewBasic(builder.BasicConfig{MaxTransactionBytes: 4096}, builder.Deps{Protocol: protocol, Ledger: ledger, Pool: pool, Executor: executor, Selector: sel})
	if e != nil {
		t.Fatal(e)
	}
	imp, e := replication.NewImporter(replication.ImportConfig{}, replication.ImportDeps{Rules: p, Ledger: ledger, Executor: executor, Pool: pool})
	if e != nil {
		t.Fatal(e)
	}
	rep, e := replication.NewSync(replication.SyncConfig{Interval: "1h"}, replication.SyncDeps{Rules: p, Ledger: ledger, Pool: pool, Router: routertest.Start(t, nullPoWNetwork{descriptor: p.Protocol()}), Network: nullPoWNetwork{descriptor: p.Protocol()}, Importer: imp})
	if e != nil {
		t.Fatal(e)
	}
	miner, e := NewPoW(PoWConfig{Interval: "1ms"}, PoWDeps{Protocol: p, Ledger: ledger, Builder: builder, Importer: imp, Replication: rep})
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- miner.Run(ctx, boundPoWHost{owner: ledger.LedgerID()}) }()
	g, _ := ledger.Head(ctx)
	for {
		head, err := ledger.Head(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if head != g {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("miner exited before commit: %v", err)
		case <-ctx.Done():
			t.Fatal("miner did not commit")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if p.calls.Load() == 0 {
		t.Fatal("miner never called Seal")
	}
}
