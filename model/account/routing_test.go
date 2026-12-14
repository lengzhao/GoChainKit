package account

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

// keyHome returns a key whose address lives on shard among count.
func keyHome(t testing.TB, shard, count uint32) ed25519.PrivateKey {
	t.Helper()
	for i := 0; i < 1<<16; i++ {
		seed := make([]byte, 32)
		seed[0], seed[1] = byte(i), byte(i>>8)
		k := ed25519.NewKeyFromSeed(seed)
		if asset.Home(asset.AddressOf(k.Public().(ed25519.PublicKey)), count) == shard {
			return k
		}
	}
	t.Fatal("no key")
	return nil
}

func addrHome(shard, count uint32) assetcap.Address {
	for i := 0; ; i++ {
		a := assetcap.Address{0, 0, 0, 0, 0, 0, byte(i >> 8), byte(i), 9}
		if asset.Home(a, count) == shard {
			return a
		}
	}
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

// T-WS-1/2/3: misdirected transactions are rejected at decode, validation
// (pool admission) and execution (block building and import).
func TestWrongShardRejected(t *testing.T) {
	ctx := context.Background()
	const n = 4
	k1 := keyHome(t, 1, n)
	s1 := asset.AddressOf(k1.Public().(ed25519.PublicKey))
	platform := make([]byte, 32)
	shard0 := shardEngine(t, platform, 0, n)
	shard1 := shardEngine(t, platform, 1, n, assetcap.Allocation{Address: s1, Amount: 100})
	genesis, _ := shard1.Genesis(ctx)

	good := signFor(t, k1, shard1.Chain(), Transaction{Shard: 1, Nonce: 1, To: addrHome(1, n), Amount: 5})
	if err := decode(shard1, good); err != nil {
		t.Fatal("home shard rejected", err)
	}
	// T-WS-1: a shard-1 transaction sent to shard 0 reports shard 1.
	err := decode(shard0, good)
	var wrong *WrongShardError
	if !errors.As(err, &wrong) || wrong.Expected != 1 || wrong.Shard != 0 || !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("misdirected transaction", err)
	}
	tx, _ := Wrap(good, shard1.Chain())
	if err = shard0.ValidateTransaction(ctx, tx); !errors.As(err, &wrong) || wrong.Expected != 1 {
		t.Fatal("pool admission must report the shard", err)
	}
	if _, err = shard0.CheckAdmission(ctx, modeltest.Reader(genesis), tx, nil); !errors.As(err, &wrong) {
		t.Fatal("admission", err)
	}
	var rejected *core.TransactionError
	if _, err = shard0.Execute(ctx, modeltest.Reader(genesis), []core.Transaction{tx}); !errors.As(err, &rejected) || rejected.Disposition != core.TransactionRejected || !errors.As(err, &wrong) {
		t.Fatal("builders must drop and importers must reject misdirected transactions", err)
	}
	// T-WS-2: Shard names this shard but the sender lives elsewhere.
	k0 := keyHome(t, 0, n)
	liar := signFor(t, k0, shard1.Chain(), Transaction{Shard: 1, Nonce: 1, To: addrHome(1, n), Amount: 5})
	if err = decode(shard1, liar); err == nil || errors.As(err, &wrong) {
		t.Fatal("sender outside the shard accepted", err)
	}
	// T-WS-3: a transfer to an account on another shard needs xtransfer,
	// and an xtransfer to a local account is a transfer.
	cross := signFor(t, k1, shard1.Chain(), Transaction{Shard: 1, Nonce: 1, To: addrHome(2, n), Amount: 5})
	if err = decode(shard1, cross); err == nil || errors.As(err, &wrong) {
		t.Fatal("cross-shard transfer accepted", err)
	}
	local := signFor(t, k1, shard1.Chain(), Transaction{Kind: KindXTransfer, Shard: 1, Nonce: 1, To: addrHome(1, n), Amount: 5})
	if err = decode(shard1, local); err == nil {
		t.Fatal("local xtransfer accepted")
	}
	xfer := signFor(t, k1, shard1.Chain(), Transaction{Kind: KindXTransfer, Shard: 1, Nonce: 1, To: addrHome(2, n), Amount: 5})
	if err = decode(shard1, xfer); err != nil {
		t.Fatal("xtransfer rejected", err)
	}
	if err = decode(shard0, xfer); !errors.As(err, &wrong) || wrong.Expected != 1 {
		t.Fatal("misdirected xtransfer", err)
	}
	for _, kind := range []uint8{1, 3, 4, 9} {
		raw := good
		raw.Kind = kind
		if err = decode(shard1, raw); err == nil {
			t.Fatal("unsupported kind accepted", kind)
		}
	}
	// A claim for shard 1 sent to shard 0 names shard 1.
	var to assetcap.Address = addrHome(1, n)
	claim, err := ClaimTransaction(shard0.Chain(), shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 2, Dst: 1, Seq: 1, To: to, Amount: 1, TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = shard0.ValidateTransaction(ctx, claim); !errors.As(err, &wrong) || wrong.Expected != 1 {
		t.Fatal("misdirected claim", err)
	}
	// On its destination the same claim passes the stateless checks, and its
	// chain-bound ID survives the copy taken during validation.
	home, err := ClaimTransaction(shard1.Chain(), shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 2, Dst: 1, Seq: 1, To: to, Amount: 1, TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = shard1.ValidateTransaction(ctx, home); err != nil {
		t.Fatal("claim on its destination", err)
	}
	if home, self := shard0.ShardOf(s1); home != 1 || self != 0 {
		t.Fatal(home, self)
	}
	if _, err = New(Config{Network: ShardNetwork(platform, 0), Signatures: gcked.Verifier{}, Shard: &ShardConfig{Platform: platform, ID: 0, Count: n}, Verifier: rejectAll{}, Allocations: []assetcap.Allocation{{Address: s1, Amount: 1}}}); err == nil {
		t.Fatal("allocation on another shard accepted")
	}
	plain := testEngine(t, "plain")
	if home, self := plain.ShardOf(s1); home != 0 || self != 0 {
		t.Fatal("unsharded", home, self)
	}
	onShard := signFor(t, k1, plain.Chain(), Transaction{Shard: 1, Nonce: 1, To: addrHome(1, n), Amount: 5})
	if err = decode(plain, onShard); err == nil {
		t.Fatal("shard field accepted on an unsharded chain")
	}
}

// T-RP-1/2: a signed transaction verifies only on the chain it was signed
// for, even with the same key, shard number and network name.
func TestCrossChainReplayRejected(t *testing.T) {
	ctx := context.Background()
	key := keyHome(t, 0, 1)
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	a := testEngine(t, "same-name", assetcap.Allocation{Address: sender, Amount: 100})
	b, err := New(Config{Network: "same-name", Signatures: gcked.Verifier{}, Allocations: []assetcap.Allocation{{Address: sender, Amount: 100}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.BindChain("another platform binding"); err != nil {
		t.Fatal(err)
	}
	raw := signFor(t, key, a.Chain(), Transaction{Nonce: 1, To: assetcap.Address{1}, Amount: 5})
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
	// Tampering with Shard breaks the signature too.
	n2a := shardEngine(t, make([]byte, 32), 0, 2)
	k := keyHome(t, 0, 2)
	moved := signFor(t, k, n2a.Chain(), Transaction{Shard: 0, Nonce: 1, To: addrHome(0, 2), Amount: 1})
	moved.Shard = 1
	if err = decode(n2a, moved); err == nil {
		t.Fatal("tampered shard accepted")
	}
	if err = b.BindChain("again"); err == nil {
		t.Fatal("rebinding accepted")
	}
	unbound, _ := New(Config{Network: "u", Signatures: gcked.Verifier{}})
	if err = decode(unbound, raw); err == nil {
		t.Fatal("unbound engine verified a transaction")
	}
}
