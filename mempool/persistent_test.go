package mempool

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

type replayLedger struct {
	*headLedger
	confirmed core.ID
}

func (l *replayLedger) Receipt(_ context.Context, id core.ID) (core.Receipt, error) {
	if id == l.confirmed {
		return core.Receipt{TransactionID: id}, nil
	}
	return core.Receipt{}, core.ErrNotFound
}

func TestPersistentRecovery(t *testing.T) {
	ctx := t.Context()
	cfg := MemoryConfig{MaxTransactions: 12, MaxBytes: 1 << 20, DeferredTTL: "1m"}
	f := newFixture(t, cfg)
	store, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "pool.db")})
	if err != nil {
		t.Fatal(err)
	}
	ledger := &replayLedger{headLedger: f.ledger}
	open := func() *persistent {
		raw, err := NewPersistent(cfg, PersistentDeps{Backend: store, Protocol: f.protocol, Ledger: ledger})
		if err != nil {
			t.Fatal(err)
		}
		p := raw.(*persistent)
		p.now = func() time.Time { return f.clock }
		if err = p.Start(ctx); err != nil {
			t.Fatal(err)
		}
		f.pool = p.pool
		return p
	}
	p := open()
	defer func() { _ = p.Stop(context.Background()) }()
	for _, label := range []string{"z", "a", "included", "removed", "invalid", "a"} {
		if err := f.add(label, ready); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.add("future", deferred); err != nil {
		t.Fatal(err)
	}
	if err := p.Remove(ctx, []core.ID{testprotocol.Tx{Label: "removed"}.ID()}); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	ledger.confirmed = testprotocol.Tx{Label: "included"}.ID()
	ledger.advance()
	f.protocol.set("invalid", rejected)
	f.clock = f.clock.Add(45 * time.Second)
	p = open()
	txs, err := p.Candidates(ctx)
	if err != nil || len(txs) != 3 || txs[0].(testprotocol.Tx).Label != "z" || txs[1].(testprotocol.Tx).Label != "a" || txs[2].(testprotocol.Tx).Label != "future" {
		t.Fatal(txs, err)
	}
	if err := p.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	ledger.confirmed = ""
	f.protocol.set("invalid", ready)
	f.clock = f.clock.Add(16 * time.Second)
	p = open()
	if got := p.Stats(); got.Transactions != 2 || got.Deferred != 0 {
		t.Fatal(got)
	}
	if err := p.journal.store.Close(); err != nil {
		t.Fatal(err)
	}
	if f.add("failed", ready) == nil {
		t.Fatal("acknowledged failed write")
	}
	if _, err := p.Candidates(ctx); err == nil {
		t.Fatal("served uncertain state")
	}
	_ = p.Stop(ctx)
	p = open()
	if got := p.Stats(); got.Transactions != 2 {
		t.Fatal(got)
	}
}
