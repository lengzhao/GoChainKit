package account

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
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
	tx := signed(t, e, key, Transaction{Nonce: 1, MaxFee: assetcap.Units(2), Call: TransferCall(recipient, assetcap.Units(30))})
	result, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, state, result.Writes, result.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), sender); balance != assetcap.Units(69) {
		t.Fatal(balance)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), recipient); balance != assetcap.Units(30) {
		t.Fatal(balance)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(state), sender); balance != assetcap.Units(100) {
		t.Fatal("parent mutated")
	}
	fees, err := asset.Fees(result)
	if err != nil || fees != assetcap.Units(1) {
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
	if balance, _ := Balance(ctx, modeltest.Reader(next), miner); balance != assetcap.Units(1) {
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
	raw := Transaction{Nonce: 1, MaxFee: assetcap.Units(3), Call: TransferCall(owner, assetcap.Units(50))}
	tx := signed(t, e, key, raw)
	result, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{tx})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, state, result.Writes, result.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), owner); balance != assetcap.Units(99) {
		t.Fatal("self transfer changed principal", balance)
	}
	raw.Nonce = 2
	raw.Call = TransferCall(owner, assetcap.Units(100))
	unfunded := signed(t, e, key, raw)
	if _, err := e.Execute(ctx, modeltest.Reader(next), []core.Transaction{unfunded}); !errors.Is(err, core.ErrDeferredTransaction) {
		t.Fatal("insufficient funds accepted", err)
	}
	raw.Nonce = 3
	raw.Call = TransferCall(owner, assetcap.Units(1))
	gap := signed(t, e, key, raw)
	if _, err := e.Execute(ctx, modeltest.Reader(next), []core.Transaction{gap}); !errors.Is(err, core.ErrDeferredTransaction) {
		t.Fatal("nonce gap accepted", err)
	}
	other := testEngine(t, "other")
	if err := other.ValidateTransaction(ctx, tx); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("cross network tx accepted")
	}
	raw.Call = TransferCall(owner, assetcap.MaxAmount)
	raw.MaxFee = assetcap.Units(1)
	if _, err := e.CheckAdmission(ctx, modeltest.Reader(next), signed(t, e, key, raw), nil); err == nil {
		t.Fatal("overflow accepted")
	}
}

func TestBatchReceiptOrderAndFailureIsolation(t *testing.T) {
	ctx := t.Context()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	e := testEngine(t, "batch", assetcap.Allocation{Address: sender, Amount: assetcap.Units(100)})
	state, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	transfer := func(n uint64) core.Transaction {
		return signed(t, e, key, Transaction{Nonce: n, MaxFee: assetcap.Units(n), Call: TransferCall(assetcap.Address{1}, assetcap.Units(10))})
	}
	first, second, missing := transfer(1), transfer(2), transfer(3)
	for _, tc := range []struct {
		tx          core.Transaction
		disposition core.TransactionDisposition
	}{{first, core.TransactionRejected}, {missing, core.TransactionDeferred}} {
		out, err := e.Execute(ctx, modeltest.Reader(state), []core.Transaction{first, tc.tx})
		var failure *core.TransactionError
		if !errors.As(err, &failure) || failure.TransactionID != tc.tx.ID() || failure.Disposition != tc.disposition {
			t.Fatalf("wrong transaction error: %v", err)
		}
		if len(out.Receipts)+len(out.Writes)+len(out.Deletes)+len(out.Effects) != 0 {
			t.Fatal("partial transition returned")
		}
	}
	txs := []core.Transaction{first, second}
	out, err := e.Execute(ctx, modeltest.Reader(state), txs)
	if err != nil || len(out.Receipts) != len(txs) {
		t.Fatalf("receipts: %v, %v", out.Receipts, err)
	}
	for i, r := range out.Receipts {
		receipt, err := DecodeReceipt(r.Data)
		if err != nil || r.TransactionID != txs[i].ID() || receipt.Status != StatusSuccess || receipt.Fee != assetcap.Units(1) {
			t.Fatalf("receipt %d: %+v %v", i, r, err)
		}
	}
	if fees, err := asset.Fees(out); err != nil || fees != assetcap.Units(2) {
		t.Fatalf("fees %v: %v", fees, err)
	}
	out.Receipts[0].Data[0] ^= 0xff
	if _, err := DecodeReceipt(out.Receipts[1].Data); err != nil {
		t.Fatalf("receipt buffers alias: %v", err)
	}
}

func TestReplacementIntentAndCap(t *testing.T) {
	e := testEngine(t, "accounts")
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	makeTx := func(fee, amount, nonce uint64) *transaction {
		return signed(t, e, key, Transaction{Nonce: nonce, MaxFee: assetcap.Units(fee), Call: TransferCall(assetcap.Address{1}, assetcap.Units(amount))}).(*transaction)
	}
	old := makeTx(11, 1, 1)
	if makeTx(12, 1, 1).CanReplace(old) || makeTx(13, 2, 1).CanReplace(old) || makeTx(13, 1, 2).CanReplace(old) || !makeTx(13, 1, 1).CanReplace(old) {
		t.Fatal("invalid replacement decision")
	}
	max := assetcap.AmountFromParts(^uint64(0), ^uint64(0))
	if !FeeBump(assetcap.Units(1), max) || FeeBump(max, max) {
		t.Fatal("fee comparison overflow")
	}
}
