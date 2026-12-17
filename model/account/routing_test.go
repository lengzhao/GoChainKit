package account

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

func testKey(i byte) ed25519.PrivateKey {
	seed := make([]byte, 32)
	seed[0] = i
	return ed25519.NewKeyFromSeed(seed)
}

func signFor(t testing.TB, key ed25519.PrivateKey, chain core.ID, raw Transaction) Transaction {
	t.Helper()
	if err := raw.Sign(context.Background(), gcked.Key(key), chain); err != nil {
		t.Fatal(err)
	}
	return raw
}

func decode(e *Engine, raw Transaction) error {
	data, _ := json.Marshal(raw)
	_, err := e.DecodeTransaction(data)
	return err
}

// T-WS-1/2/3: the signed Shard alone selects the chain (protocol.md D4–D8);
// misdirected transactions are rejected at decode, validation (pool
// admission) and execution (block building and import).
func TestWrongShardRejected(t *testing.T) {
	ctx := context.Background()
	const n = 4
	k := testKey(1)
	sender := asset.AddressOf(k.Public().(ed25519.PublicKey))
	platform := make([]byte, 32)
	// The same address is funded independently on two chains.
	shard0 := shardEngine(t, platform, 1, n, assetcap.Allocation{Address: sender, Amount: assetcap.Units(7)})
	shard1 := shardEngine(t, platform, 2, n, assetcap.Allocation{Address: sender, Amount: assetcap.Units(100)})
	genesis, _ := shard1.Genesis(ctx)

	good := signFor(t, k, shard1.Chain(), Transaction{Shard: ShardID(2), Nonce: 1, To: sender, Amount: assetcap.Units(5)})
	if err := decode(shard1, good); err != nil {
		t.Fatal("transfer to the sender's own address rejected", err)
	}
	// T-WS-1: a shard-1 transaction sent to shard 1 reports shard 2.
	err := decode(shard0, good)
	var wrong *WrongShardError
	if !errors.As(err, &wrong) || wrong.Expected != 2 || wrong.Shard != 1 || !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("misdirected transaction", err)
	}
	tx, _ := Wrap(good, shard1.Chain())
	if err = shard0.ValidateTransaction(ctx, tx); !errors.As(err, &wrong) || wrong.Expected != 2 {
		t.Fatal("pool admission must report the shard", err)
	}
	if _, err = shard0.CheckAdmission(ctx, modeltest.Reader(genesis), tx, nil); !errors.As(err, &wrong) {
		t.Fatal("admission", err)
	}
	var rejected *core.TransactionError
	if _, err = shard0.Execute(ctx, modeltest.Reader(genesis), []core.Transaction{tx}); !errors.As(err, &rejected) || rejected.Disposition != core.TransactionRejected || !errors.As(err, &wrong) {
		t.Fatal("builders must drop and importers must reject misdirected transactions", err)
	}
	// T-WS-2: Shard and DstShard shape rules, independent of addresses.
	for name, raw := range map[string]Transaction{
		"missing shard":    {Nonce: 1, To: sender, Amount: assetcap.Units(5)},
		"transfer dst":     {Shard: ShardID(2), DstShard: ShardID(3), Nonce: 1, To: sender, Amount: assetcap.Units(5)},
		"xtransfer no dst": {Kind: KindXTransfer, Shard: ShardID(2), Nonce: 1, To: sender, Amount: assetcap.Units(5)},
		"xtransfer self":   {Kind: KindXTransfer, Shard: ShardID(2), DstShard: ShardID(2), Nonce: 1, To: sender, Amount: assetcap.Units(5)},
		"zero dst":         {Kind: KindXTransfer, Shard: ShardID(2), DstShard: ShardID(0), Nonce: 1, To: sender, Amount: assetcap.Units(5)},
		"zero shard":       {Shard: ShardID(0), Nonce: 1, To: sender, Amount: assetcap.Units(5)},
		"call dst":         {Kind: KindCall, Shard: ShardID(2), DstShard: ShardID(1), Nonce: 1, To: sender, GasLimit: 1},
	} {
		raw.PublicKey = k.Public().(ed25519.PublicKey)
		if _, perr := raw.SigningPayload(); perr == nil {
			raw = signFor(t, k, shard1.Chain(), raw)
		}
		if err = decode(shard1, raw); err == nil || errors.As(err, &wrong) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// T-WS-3: an xtransfer may target shard 1 and the sender's own address.
	xfer := signFor(t, k, shard1.Chain(), Transaction{Kind: KindXTransfer, Shard: ShardID(2), DstShard: ShardID(1), Nonce: 1, To: sender, Amount: assetcap.Units(5)})
	if err = decode(shard1, xfer); err != nil {
		t.Fatal("xtransfer to shard 1 rejected", err)
	}
	if err = decode(shard0, xfer); !errors.As(err, &wrong) || wrong.Expected != 2 {
		t.Fatal("misdirected xtransfer", err)
	}
	for _, kind := range []uint8{1, 3, 4, 9} {
		raw := good
		raw.Kind = kind
		if err = decode(shard1, raw); err == nil {
			t.Fatal("unsupported kind accepted", kind)
		}
	}
	// A claim for shard 2 sent to shard 1 names shard 2.
	to := sender
	claim, err := ClaimTransaction(shard0.Chain(), shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 3, Dst: 2, Seq: 1, To: to, Amount: assetcap.Units(1), TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = shard0.ValidateTransaction(ctx, claim); !errors.As(err, &wrong) || wrong.Expected != 2 {
		t.Fatal("misdirected claim", err)
	}
	// On its destination the same claim passes the stateless checks, and its
	// chain-bound ID survives the copy taken during validation.
	home, err := ClaimTransaction(shard1.Chain(), shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 3, Dst: 2, Seq: 1, To: to, Amount: assetcap.Units(1), TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = shard1.ValidateTransaction(ctx, home); err != nil {
		t.Fatal("claim on its destination", err)
	}
	plain := testEngine(t, "plain")
	onShard := signFor(t, k, plain.Chain(), Transaction{Shard: ShardID(1), Nonce: 1, To: sender, Amount: assetcap.Units(5)})
	if err = decode(plain, onShard); err == nil {
		t.Fatal("shard 1 accepted on an unsharded chain")
	}
	if err = decode(plain, signFor(t, k, plain.Chain(), Transaction{Shard: ShardID(0), Nonce: 1, To: sender, Amount: assetcap.Units(5)})); err != nil {
		t.Fatal("explicit shard 0 rejected on an unsharded chain", err)
	}
}

// Both plain-chain forms are valid, but the signature binds field presence.
func TestShardFieldEncoding(t *testing.T) {
	k := testKey(2)
	e := testEngine(t, "enc")
	zero := signFor(t, k, e.Chain(), Transaction{Shard: ShardID(0), Nonce: 1, To: assetcap.Address{1}, Amount: assetcap.Units(1)})
	data, _ := json.Marshal(zero)
	if !strings.Contains(string(data), `"Shard":0,`) || strings.Contains(string(data), "DstShard") {
		t.Fatalf("encoding %s", data)
	}
	missing := strings.Replace(string(data), `"Shard":0,`, `"Shard":null,`, 1)
	if _, err := e.DecodeTransaction([]byte(missing)); err == nil {
		t.Fatal("null shard decoded as shard 0")
	}
	dropped := strings.Replace(string(data), `"Shard":0,`, ``, 1)
	if _, err := e.DecodeTransaction([]byte(dropped)); err == nil {
		t.Fatal("removing signed zero retained the original signature")
	}
	if _, err := e.DecodeTransaction(data); err != nil {
		t.Fatal(err)
	}
	plain := signFor(t, k, e.Chain(), Transaction{Nonce: 1, To: assetcap.Address{1}, Amount: assetcap.Units(1)})
	encoded, err := json.Marshal(plain)
	if err != nil || strings.Contains(string(encoded), `"Shard"`) {
		t.Fatalf("expected omitted shard: %s, %v", encoded, err)
	}
	if _, err = e.DecodeTransaction(encoded); err != nil {
		t.Fatal(err)
	}
	plain.Shard = ShardID(0)
	if err = decode(e, plain); err == nil {
		t.Fatal("adding zero retained the original signature")
	}
	// Explicit and missing destination differ in the signed bytes.
	x := Transaction{Kind: KindXTransfer, Shard: ShardID(1), DstShard: ShardID(0), Nonce: 1, To: assetcap.Address{1}, Amount: assetcap.Units(1), PublicKey: k.Public().(ed25519.PublicKey)}
	p0, err := x.SigningPayload()
	if err != nil || !strings.Contains(string(p0), `"DstShard":0`) {
		t.Fatalf("payload %s %v", p0, err)
	}
}

// T-RP-1/2: a signed transaction verifies only on the chain it was signed
// for, even with the same key, shard number and network name.
func TestCrossChainReplayRejected(t *testing.T) {
	ctx := context.Background()
	key := testKey(4)
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	a := testEngine(t, "same-name", assetcap.Allocation{Address: sender, Amount: assetcap.Units(100)})
	b, err := New(Config{Network: "same-name", Signatures: gcked.Verifier{}, Allocations: []assetcap.Allocation{{Address: sender, Amount: assetcap.Units(100)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.BindChain("another platform binding"); err != nil {
		t.Fatal(err)
	}
	raw := signFor(t, key, a.Chain(), Transaction{Shard: ShardID(0), Nonce: 1, To: assetcap.Address{1}, Amount: assetcap.Units(5)})
	if err = decode(a, raw); err != nil {
		t.Fatal(err)
	}
	if err = decode(b, raw); err == nil {
		t.Fatal("replayed onto another chain")
	}
	txA, _ := Wrap(raw, a.Chain())
	txB, _ := Wrap(raw, b.Chain())
	if txA.ID() == txB.ID() {
		t.Fatal("transaction IDs must be chain bound")
	}
	if err = b.ValidateTransaction(ctx, txA); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("foreign transaction validated", err)
	}
	if err = b.ValidateTransaction(ctx, txB); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("re-wrapped foreign signature validated", err)
	}
	// Changing either shard number after signing breaks the signature.
	n3 := shardEngine(t, make([]byte, 32), 1, 3)
	k := testKey(3)
	signed := signFor(t, k, n3.Chain(), Transaction{Kind: KindXTransfer, Shard: ShardID(1), DstShard: ShardID(2), Nonce: 1, To: assetcap.Address{4}, Amount: assetcap.Units(1)})
	if err = decode(n3, signed); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*Transaction){
		"dst":         func(t *Transaction) { t.DstShard = ShardID(0) },
		"shard":       func(t *Transaction) { t.Shard = ShardID(1); t.DstShard = ShardID(0) },
		"shard moved": func(t *Transaction) { t.Shard, t.DstShard = ShardID(2), ShardID(1) },
	} {
		moved := signed.clone()
		change(&moved)
		if err = decode(n3, moved); err == nil {
			t.Errorf("tampered %s accepted: %v", name, err)
		}
	}
	if err = b.BindChain("again"); err == nil {
		t.Fatal("rebinding accepted")
	}
	unbound, _ := New(Config{Network: "u", Signatures: gcked.Verifier{}})
	if err = decode(unbound, raw); err == nil {
		t.Fatal("unbound engine verified a transaction")
	}
}

func TestShardIDHighBitsAndReservedZero(t *testing.T) {
	const id uint64 = 1<<40 | 1
	e := shardEngine(t, make([]byte, 32), id, id+1)
	key := testKey(7)
	raw := signFor(t, key, e.Chain(), Transaction{Kind: KindXTransfer, Shard: ShardID(id), DstShard: ShardID(id + 1), Nonce: 1, To: assetcap.Address{2}, Amount: assetcap.Units(1)})
	if err := decode(e, raw); err != nil {
		t.Fatal(err)
	}
	changed := raw.clone()
	changed.DstShard = ShardID(2)
	if err := decode(e, changed); err == nil {
		t.Fatal("changing only high destination bits retained a valid signature")
	}
	for _, pair := range [][2]uint64{{0, id}, {id, 0}} {
		tx := raw.clone()
		tx.Shard, tx.DstShard = ShardID(pair[0]), ShardID(pair[1])
		if err := decode(e, signFor(t, key, e.Chain(), tx)); err == nil {
			t.Fatalf("accepted reserved endpoint %v", pair)
		}
	}
}
