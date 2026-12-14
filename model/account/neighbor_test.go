package account

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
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
	b.Credits = credits
	e.block = &b
	return e
}

var neighborPlatform = [32]byte{7}

// neighborEngine is shard id of a seven-shard tree under the neighbor
// protocol (no claim verifier), with its block environment at slot.
func neighborEngine(t *testing.T, id uint32, slot uint64, fees FeeTable, allocations ...assetcap.Allocation) (*Engine, blockEnv) {
	t.Helper()
	e := bound(t, Config{Network: ShardNetwork(neighborPlatform[:], id), Allocations: allocations, Signatures: gcked.Verifier{}, Fees: fees,
		Shard: &ShardConfig{Platform: neighborPlatform[:], ID: id, Count: 7}})
	genesis := make([]core.ID, 7)
	for i := range genesis {
		genesis[i] = core.ID(string(make([]byte, 32)))
	}
	l := &shardcap.Layout{Platform: neighborPlatform, Shard: id, Delay: 3, PairMessages: 2, Activation: make([]uint64, 7), Genesis: genesis}
	return e, blockEnv{height: slot, block: &shardcap.Block{Layout: l, Height: slot, Slot: slot}}
}

func genesisOf(t *testing.T, e *Engine) modeltest.Reader {
	t.Helper()
	g, err := e.Genesis(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func credit(origin, dst uint32, tag byte, to assetcap.Address, amount uint64) shardcap.Envelope {
	return shardcap.Envelope{Version: shardcap.EnvelopeVersion, Kind: shardcap.KindTransfer, Platform: neighborPlatform, Origin: origin, OriginTx: [32]byte{tag},
		Dst: dst, NextHop: dst, Payload: shardcap.Transfer{To: to, Amount: amount}.Encode()}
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
	e, env := neighborEngine(t, 1, 10, nil, assetcap.Allocation{Address: addr, Amount: 3})
	spend := signed(t, e, key, Transaction{Nonce: 1, To: assetcap.Address{9}, Amount: 10, Fee: 1})
	if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), []core.Transaction{spend}, env); !is(err, core.TransactionDeferred) {
		t.Fatalf("spend without credit: %v", err)
	}
	tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), []core.Transaction{spend}, env.with(credit(0, 1, 1, addr, 8), credit(3, 1, 2, addr, 1)))
	if err != nil {
		t.Fatal(err)
	}
	state := modeltest.Reader(tr.Writes)
	if a, _ := ReadAccount(ctx, state, addr); a.Balance != 1 || a.Nonce != 1 {
		t.Fatalf("sender %+v", a)
	}
	if f, _ := ReadSupply(ctx, state); f.In != 9 || f.Burned != 1 {
		t.Fatalf("supply %+v", f)
	}
	// An empty block credits all the same.
	tr, err = e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with(credit(0, 1, 1, addr, 8)))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := ReadAccount(ctx, modeltest.Reader(tr.Writes), addr); a.Balance != 11 || a.Nonce != 0 {
		t.Fatalf("empty block credit %+v", a)
	}
	// A message for another shard cannot be credited here.
	if _, err = e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with(credit(0, 4, 1, addr, 8))); err == nil {
		t.Fatal("credited a message for another shard")
	}
}

// Cross-shard transfers name any shard of the tree, emit one first-hop
// envelope each through the receipt, record the send, respect the per-pair
// quota and pay this chain's minimum.
func TestNeighborOutbound(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	addr := assetcap.Address(Transaction{}.withKey(key).Sender())
	e, env := neighborEngine(t, 1, 10, FeeTable{{CrossTransfer: 2}}, assetcap.Allocation{Address: addr, Amount: 100})
	x := func(nonce uint64, dst uint32, fee uint64) core.Transaction {
		return signed(t, e, key, Transaction{Kind: KindXTransfer, DstShard: ShardID(dst), Nonce: nonce, To: addr, Amount: 5, Fee: fee})
	}
	tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), []core.Transaction{x(1, 0, 2), x(2, 3, 2), x(3, 6, 2)}, env)
	if err != nil {
		t.Fatal(err)
	}
	out, err := e.OutboundEnvelopes(tr.Receipts)
	if err != nil || len(out) != 3 || out[0].Dst != 0 || out[1].Dst != 3 || string(out[0].OriginTx[:]) != string(x(1, 0, 2).ID()) {
		t.Fatalf("envelopes %+v %v", out, err)
	}
	// 1→6 leaves through the parent: 1→0→2→6.
	if out[2].Dst != 6 || out[2].NextHop != 0 {
		t.Fatalf("multi-hop envelope %+v", out[2])
	}
	var id [32]byte
	copy(id[:], x(3, 6, 2).ID())
	if r, ok, err := ReadTransfer(ctx, modeltest.Reader(tr.Writes), 1, id); err != nil || !ok || r != (TransferRecord{Role: TransferSent, Dst: 6, NextHop: 0, Slot: 10, Height: 10, Amount: 5}) {
		t.Fatalf("send record %+v %v %v", r, ok, err)
	}
	if p, _ := shardcap.DecodeTransfer(out[0].Payload); p.From != addr || p.To != addr || p.Amount != 5 {
		t.Fatalf("payload %+v", p)
	}
	if a, _ := ReadAccount(ctx, modeltest.Reader(tr.Writes), addr); a.Balance != 79 || a.Nonce != 3 {
		t.Fatalf("sender %+v", a)
	}
	for name, c := range map[string]struct {
		txs  []core.Transaction
		want core.TransactionDisposition
	}{
		"below fee": {[]core.Transaction{x(1, 0, 1)}, core.TransactionRejected},
		"quota":     {[]core.Transaction{x(1, 0, 2), x(2, 0, 2), x(3, 0, 2)}, core.TransactionDeferred},
	} {
		if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), c.txs, env); !is(err, c.want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Pools apply the route and fee of the next block.
	if _, err := e.CheckAdmission(ctx, modeltest.Reader(tr.Writes), x(4, 2, 2), env); err != nil {
		t.Fatalf("pool refused a multi-hop destination: %v", err)
	}
}

// The fee table applies by height: pools and blocks use the entry of the
// block's own height, so a pending transaction is rejected once a higher
// minimum takes effect, and history keeps the fees it was built with.
func TestFeeTableByHeight(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	addr := assetcap.Address(Transaction{}.withKey(key).Sender())
	fees := FeeTable{{Transfer: 5}, {From: 20, Transfer: 9}}
	e, env := neighborEngine(t, 1, 0, fees, assetcap.Allocation{Address: addr, Amount: 100})
	tx := signed(t, e, key, Transaction{Nonce: 1, To: assetcap.Address{9}, Amount: 1, Fee: 5})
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
	other, _ := neighborEngine(t, 1, 0, FeeTable{{Transfer: 5}, {From: 20, Transfer: 10}})
	if e.Protocol() == other.Protocol() {
		t.Fatal("fee table not bound")
	}
}

// The neighbor protocol has no claims: they are invalid on every path.
func TestNeighborRejectsClaims(t *testing.T) {
	e, env := neighborEngine(t, 1, 10, nil)
	claim, err := ClaimTransaction(e.Chain(), shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 0, Dst: 1, Seq: 1, Amount: 1, TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ValidateTransaction(context.Background(), claim); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatalf("claim validated: %v", err)
	}
	if _, err := e.ExecuteInContext(context.Background(), genesisOf(t, e), []core.Transaction{claim}, env); err == nil {
		t.Fatal("claim executed")
	}
}

func forward(origin, dst, next uint32, tag byte, to assetcap.Address, amount uint64) shardcap.Envelope {
	m := credit(origin, dst, tag, to, amount)
	m.NextHop = next
	return m
}

// Forwards pass through: the shard records them and counts them in and out,
// balances, nonces and fees stay untouched. A message seen before on this
// chain — in an earlier block or twice in one — makes the block invalid.
func TestNeighborForwards(t *testing.T) {
	ctx := context.Background()
	addr := assetcap.Address{5}
	e, env := neighborEngine(t, 0, 10, FeeTable{{CrossTransfer: 9}}, assetcap.Allocation{Address: addr, Amount: 50})
	fwd := forward(3, 6, 2, 1, addr, 40) // 3→1→0→2→6, at the root
	env.block.Forwards = []shardcap.Envelope{fwd}
	tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with(credit(1, 0, 2, addr, 7)))
	if err != nil {
		t.Fatal(err)
	}
	st := modeltest.Reader(tr.Writes)
	if a, _ := ReadAccount(ctx, st, addr); a.Balance != 57 || a.Nonce != 0 {
		t.Fatalf("account %+v: only the credit may change it", a)
	}
	if f, _ := ReadSupply(ctx, st); f.In != 47 || f.Out != 40 || f.Burned != 0 {
		t.Fatalf("supply %+v", f)
	}
	if r, ok, _ := ReadTransfer(ctx, st, 3, [32]byte{1}); !ok || r != (TransferRecord{Role: TransferForwarded, Dst: 6, NextHop: 2, Slot: 10, Height: 10, Amount: 40}) {
		t.Fatalf("forward record %+v", r)
	}
	if r, ok, _ := ReadTransfer(ctx, st, 1, [32]byte{2}); !ok || r != (TransferRecord{Role: TransferCredited, Dst: 0, Slot: 10, Height: 10, Amount: 7}) {
		t.Fatalf("credit record %+v", r)
	}
	if _, ok, _ := ReadTransfer(ctx, st, 3, [32]byte{9}); ok {
		t.Fatal("record for an unknown message")
	}
	// The same message again in a later block.
	if _, err := e.ExecuteInContext(ctx, st, nil, env.with()); err == nil {
		t.Fatal("forwarded a message twice")
	}
	again := env.with(credit(3, 0, 1, addr, 1)) // same identity as fwd
	if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), nil, again); err == nil {
		t.Fatal("one message both forwarded and credited")
	}
	unknown := fwd
	unknown.Kind = 9
	env.block.Forwards = []shardcap.Envelope{unknown}
	if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with()); err == nil {
		t.Fatal("forwarded an unknown kind")
	}
	env.block.Forwards = []shardcap.Envelope{forward(3, 0, 0, 3, addr, 1)}
	if _, err := e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.with()); err == nil {
		t.Fatal("forwarded a message for this shard")
	}
}

// A destination raising its fees while a transfer is in flight still
// credits the full amount: inbound processing never reads the fee table.
func TestNeighborFeeChangeInFlight(t *testing.T) {
	ctx := context.Background()
	addr := assetcap.Address{6}
	e, env := neighborEngine(t, 6, 0, FeeTable{{Transfer: 1, CrossTransfer: 1}, {From: 20, Transfer: 50, CrossTransfer: 50}})
	tr, err := e.ExecuteInContext(ctx, genesisOf(t, e), nil, env.at(25).with(credit(2, 6, 1, addr, 30)))
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := ReadAccount(ctx, modeltest.Reader(tr.Writes), addr); a.Balance != 30 {
		t.Fatalf("credited %d of 30", a.Balance)
	}
}
