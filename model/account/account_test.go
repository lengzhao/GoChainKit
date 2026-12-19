package account

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
)

func TestTransferFeesRewardsAndReplay(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	recipient := assetcap.Address{1}
	miner := assetcap.Address{2}
	e := testEngine(t, "accounts", assetcap.Allocation{Address: sender, Amount: assetcap.Units(100)})
	state, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tx := signed(t, e, key, Transaction{Kind: KindTransfer, Nonce: 1, Fee: assetcap.Units(2), Payload: &TransferPayload{To: recipient, Amount: assetcap.Units(30)}})
	result, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, state, result.Writes, result.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), sender); balance != assetcap.Units(68) {
		t.Fatal(balance)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), recipient); balance != assetcap.Units(30) {
		t.Fatal(balance)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(state), sender); balance != assetcap.Units(100) {
		t.Fatal("parent mutated")
	}
	fees, err := asset.Fees(result)
	if err != nil || fees != assetcap.Units(2) {
		t.Fatal(fees, err)
	}
	minted, err := e.Credit(ctx, modeltest.Reader(next), assetcap.Mint{ID: "reward", To: miner, Amount: fees})
	if err != nil {
		t.Fatal(err)
	}
	next, err = core.ApplyStateChanges(ctx, next, minted.Writes, minted.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), miner); balance != assetcap.Units(2) {
		t.Fatal(balance)
	}
	if _, err := e.Execute(ctx, modeltest.Reader(next), []core.Transaction{tx}); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("replay accepted", err)
	}
	if _, err := e.Credit(ctx, modeltest.Reader(next), assetcap.Mint{ID: "reward", To: miner, Amount: fees}); err == nil {
		t.Fatal("duplicate mint accepted")
	}
	encoded, err := e.EncodeTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	copy, err := e.DecodeTransaction(encoded)
	if err != nil || copy.ID() != tx.ID() {
		t.Fatal(err)
	}
}

func TestMintNamespaceCannotOverlapAccountAddress(t *testing.T) {
	ctx := context.Background()
	e := testEngine(t, "namespace")
	state, _ := e.Genesis(ctx)
	id := core.ID("123456789012345678901234567")
	var recipient assetcap.Address
	copy(recipient[:], []byte("mint/"+string(id)))
	change, err := e.Credit(ctx, modeltest.Reader(state), assetcap.Mint{ID: id, To: recipient, Amount: assetcap.Units(7)})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, state, change.Writes, change.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	balance, err := Balance(ctx, modeltest.Reader(next), recipient)
	if err != nil || balance != assetcap.Units(7) {
		t.Fatalf("mint marker corrupted account: %d %v", balance, err)
	}
}

func TestSelfTransferAndInvalidStateTransitions(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	owner := asset.AddressOf(key.Public().(ed25519.PublicKey))
	e := testEngine(t, "self", assetcap.Allocation{Address: owner, Amount: assetcap.Units(100)})
	state, _ := e.Genesis(ctx)
	raw := Transaction{Kind: KindTransfer, Nonce: 1, Fee: assetcap.Units(3), Payload: &TransferPayload{To: owner, Amount: assetcap.Units(50)}}
	tx := signed(t, e, key, raw)
	result, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, state, result.Writes, result.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), owner); balance != assetcap.Units(97) {
		t.Fatal("self transfer changed principal", balance)
	}
	raw.Nonce = 2
	raw.Payload.(*TransferPayload).Amount = assetcap.Units(100)
	unfunded := signed(t, e, key, raw)
	if _, err := e.Execute(ctx, modeltest.Reader(next), []core.Transaction{unfunded}); !errors.Is(err, core.ErrDeferredTransaction) {
		t.Fatal("insufficient funds accepted", err)
	}
	raw.Nonce = 3
	raw.Payload.(*TransferPayload).Amount = assetcap.Units(1)
	gap := signed(t, e, key, raw)
	if _, err := e.Execute(ctx, modeltest.Reader(next), []core.Transaction{gap}); !errors.Is(err, core.ErrDeferredTransaction) {
		t.Fatal("nonce gap accepted", err)
	}
	other := testEngine(t, "other")
	if err := other.ValidateTransaction(ctx, tx); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("cross network tx accepted")
	}
	raw.Payload.(*TransferPayload).Amount = assetcap.MaxAmount
	raw.Fee = assetcap.Units(1)
	if _, err := sign(e, key, raw); err == nil {
		t.Fatal("overflow accepted")
	}
}
