package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

// blockEnv is the execution context of one block of a sharded chain.
type blockEnv struct {
	height uint64
	block  *shardcap.Block
}

func (blockEnv) Parent() core.Block            { return nil }
func (blockEnv) Candidate() core.Block         { return nil }
func (blockEnv) History() model.BlockHistory   { return nil }
func (e blockEnv) Height() uint64              { return e.height }
func (e blockEnv) ShardBlock() *shardcap.Block { return e.block }
func (e blockEnv) at(height uint64) blockEnv   { e.height = height; return e }
func (e blockEnv) with(credits ...shardcap.Envelope) blockEnv {
	b := *e.block
	var err error
	b.Inputs, err = shardcap.PrepareMessages(credits)
	if err != nil {
		panic(err)
	}
	e.block = &b
	return e
}

var neighborPlatform = [32]byte{7}

// neighborEngine is shard id of a seven-shard tree under the neighbor
// protocol (no claim verifier), with its block environment at slot.
func neighborEngine(t *testing.T, id uint64, slot uint64, fees FeeTable, allocations ...assetcap.Allocation) (*Engine, blockEnv) {
	t.Helper()
	e := bound(t, Config{Network: ShardNetwork(neighborPlatform[:], id), Allocations: allocations, Signatures: gcked.Verifier{}, Fees: fees,
		Shard: &ShardConfig{Platform: neighborPlatform[:], ID: id}})
	genesis := make([]core.ID, 7)
	for i := range genesis {
		genesis[i] = core.ID(string(make([]byte, 32)))
	}
	l := &shardcap.Layout{Platform: neighborPlatform, Shard: id, Delay: 3, PairMessages: 2, Chains: shardcap.Table(make([]uint64, 7), genesis)}
	return e, blockEnv{height: slot, block: &shardcap.Block{Layout: l, Slot: slot}}
}

func genesisOf(t *testing.T, e *Engine) modeltest.Reader {
	t.Helper()
	g, err := e.Genesis(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func credit(origin, dst uint64, tag byte, to assetcap.Address, amount uint64) shardcap.Envelope {
	return shardcap.Envelope{Version: shardcap.EnvelopeVersion, Platform: neighborPlatform, Origin: origin, OriginTx: [32]byte{tag},
		Dst: dst, NextHop: dst, Payload: system.CrossShard.Message(system.Receive, shardcap.Transfer{To: to, Amount: assetcap.Units(amount)}.Encode()).Encode()}
}

// disposition is the disposition of a transaction error; ok is false for
// any other outcome.
func disposition(err error) (d core.TransactionDisposition, ok bool) {
	var te *core.TransactionError
	if errors.As(err, &te) {
		return te.Disposition, true
	}
	return d, false
}

func is(err error, want core.TransactionDisposition) bool {
	d, ok := disposition(err)
	return ok && d == want
}

// Credits run before the block's transactions, so a transaction may spend
// what its own block credits; they change no nonce and count as inflow.
func TestNeighborCreditsBeforeTransactions(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	addr := assetcap.Address(Transaction{}.withKey(key).Sender())
	e, env := neighborEngine(t, 2, 10, nil, assetcap.Allocation{Address: addr, Amount: assetcap.Units(3)})
	spend := signed(t, e, key, Transaction{Nonce: 1, MaxFee: assetcap.Units(1), Call: TransferCall(assetcap.Address{9}, assetcap.Units(10))})
	if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), []core.Transaction{spend}, env); !is(err, core.TransactionDeferred) {
		t.Fatalf("spend without credit: %v", err)
	}
	tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), []core.Transaction{spend}, env.with(credit(1, 2, 1, addr, 8), credit(4, 2, 2, addr, 1)))
	if err != nil {
		t.Fatal(err)
	}
	state := modeltest.Reader(tr.Writes)
	if a, _ := ReadAccount(ctx, state, addr); a.Balance != assetcap.Units(1) || a.Nonce != 1 {
		t.Fatalf("sender %+v", a)
	}
	if f, _ := ReadSupply(ctx, state); f.In != assetcap.Units(9) || f.Burned != assetcap.Units(1) {
		t.Fatalf("supply %+v", f)
	}
	// A placeholder block credits all the same.
	tr, err = e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with(credit(1, 2, 1, addr, 8)))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := ReadAccount(ctx, modeltest.Reader(tr.Writes), addr); a.Balance != assetcap.Units(11) || a.Nonce != 0 {
		t.Fatalf("placeholder block credit %+v", a)
	}
	// A message for another shard cannot be credited here.
	if _, err = e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with(credit(1, 5, 1, addr, 8))); err == nil {
		t.Fatal("credited a message for another shard")
	}
}

// Cross-shard transfers name a live neighbor, emit one envelope each through
// the receipt, respect the per-pair quota and pay this chain's minimum.
func TestNeighborOutbound(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	addr := assetcap.Address(Transaction{}.withKey(key).Sender())
	e, env := neighborEngine(t, 2, 10, FeeTable{{GasPrice: assetcap.Units(2)}}, assetcap.Allocation{Address: addr, Amount: assetcap.Units(100)})
	x := func(nonce uint64, dst uint64, fee uint64) core.Transaction {
		return signed(t, e, key, Transaction{Nonce: nonce, MaxFee: assetcap.Units(fee), Call: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: dst, To: addr, Amount: assetcap.Units(5)})})
	}
	tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), []core.Transaction{x(1, 1, 2), x(2, 4, 2)}, env)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.OutboundEnvelopes(tr.Receipts)
	if err != nil || len(out) != 2 || out[0].Dst != 1 || out[1].Dst != 4 || string(out[0].OriginTx[:]) != string(x(1, 1, 2).ID()) {
		t.Fatalf("envelopes %+v %v", out, err)
	}
	locs, err := e.IndexMessages("block", tr.Receipts)
	if err != nil || len(locs) != 2 {
		t.Fatal(locs, err)
	}
	for i, m := range out {
		id := m.ID()
		l := locs[id]
		r := mustReceipt(t, tr.Receipts[i].Data)
		if l.Block != "block" || l.Index != uint64(i) || l.Origin != 2 || l.Tx != tr.Receipts[i].TransactionID || l.Seq != 0 || len(r.Messages) != 1 || !bytes.Equal(r.Output, id[:]) {
			t.Fatal(l, r)
		}
		if _, found, err := execution.ReadMessageResult(ctx, modeltest.Reader(tr.Writes), id); err != nil || found {
			t.Fatal("source result", found, err)
		}
	}
	_, input, _ := system.Receiver(out[0])
	if p, _ := shardcap.DecodeTransfer(input); p.From != addr || p.To != addr || p.Amount != assetcap.Units(5) {
		t.Fatalf("payload %+v", p)
	}
	if a, _ := ReadAccount(ctx, modeltest.Reader(tr.Writes), addr); a.Balance != assetcap.Units(86) || a.Nonce != 2 {
		t.Fatalf("sender %+v", a)
	}
	for name, c := range map[string]struct {
		txs  []core.Transaction
		want core.TransactionDisposition
	}{
		"non-neighbor": {[]core.Transaction{x(1, 3, 2)}, core.TransactionRejected},
		"below fee":    {[]core.Transaction{x(1, 1, 1)}, core.TransactionRejected},
		"quota":        {[]core.Transaction{x(1, 1, 2), x(2, 1, 2), x(3, 1, 2)}, core.TransactionDeferred},
	} {
		if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), c.txs, env); !is(err, c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Pools apply the route and fee of the next block.
	if _, err := e.CheckAdmission(ctx, modeltest.Reader(tr.Writes), x(3, 3, 2), env); !is(err, core.TransactionRejected) {
		t.Fatalf("pool admitted a non-neighbor destination: %v", err)
	}
}

// The fee table applies by height: pools and blocks use the entry of the
// block's own height, so a pending transaction is rejected once a higher
// minimum takes effect, and history keeps the fees it was built with.
func TestFeeTableByHeight(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	addr := assetcap.Address(Transaction{}.withKey(key).Sender())
	fees := FeeTable{{GasPrice: assetcap.Units(5)}, {From: 20, GasPrice: assetcap.Units(9)}}
	e, env := neighborEngine(t, 2, 0, fees, assetcap.Allocation{Address: addr, Amount: assetcap.Units(100)})
	tx := signed(t, e, key, Transaction{Nonce: 1, MaxFee: assetcap.Units(5), Call: TransferCall(assetcap.Address{9}, assetcap.Units(1))})
	state := genesisOf(t, e)
	for h, want := range map[uint64]error{19: nil, 20: core.ErrInvalidTransaction} {
		_, admit := e.CheckAdmission(ctx, state, tx, env.at(h))
		_, exec := e.ExecuteInContext(ctx, state, []core.Transaction{tx}, env.at(h))
		if (admit == nil) != (want == nil) || (exec == nil) != (want == nil) {
			t.Fatalf("height %d: admission %v, execution %v", h, admit, exec)
		}
	}
	if _, err := e.ExecuteInContext(ctx, state, []core.Transaction{tx}, nil); err == nil {
		t.Fatal("a changing fee table executed without the block height")
	}
	for _, bad := range []FeeTable{{{From: 1}}, {{}, {From: 0}}, {{}, {From: 5}, {From: 4}}} {
		if _, err := New(Config{Network: "x", Signatures: gcked.Verifier{}, Fees: bad}); err == nil {
			t.Fatalf("fee table %+v accepted", bad)
		}
	}
	// Fees are consensus rules: they enter the protocol version.
	other, _ := neighborEngine(t, 2, 0, FeeTable{{GasPrice: assetcap.Units(5)}, {From: 20, GasPrice: assetcap.Units(10)}})
	if e.Protocol() == other.Protocol() {
		t.Fatal("fee table not bound")
	}
}

// The neighbor protocol has no claims: they are invalid on every path.

func TestNeighborTransferConsumedOnce(t *testing.T) {
	ctx := context.Background()
	e, env := neighborEngine(t, 2, 10, nil)
	addr := assetcap.Address{1}
	for _, source := range []uint64{1, 4, 5} {
		msg := credit(source, 2, 1, addr, 7)
		tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with(msg))
		if err != nil {
			t.Fatal(source, err)
		}
		state := modeltest.Reader(tr.Writes)
		if _, err = e.ExecuteInContext(ctx, state, nil, env.with(msg)); err == nil || !strings.Contains(err.Error(), "already consumed") {
			t.Fatalf("source %d replay: %v", source, err)
		}
		a, err := ReadAccount(ctx, state, addr)
		if err != nil || a.Balance != assetcap.Units(7) {
			t.Fatal(source, a, err)
		}
	}
}
