package utxo

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestCheckAdmissionInputs(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	owner := asset.AddressOf(key.Public().(ed25519.PublicKey))
	e, err := New(Config{Network: "utxos", Allocations: []assetcap.Allocation{{Address: owner, Amount: assetcap.Units(100)}}})
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state := modeltest.Reader(genesis)
	spend := func(signer ed25519.PrivateKey, input Outpoint, amount uint64) core.Transaction {
		raw := Transaction{Network: "utxos", Inputs: []Input{{Previous: input}}, Outputs: []Output{{To: assetcap.Address{1}, Amount: amount}}}
		if err := raw.Sign(t.Context(), signertest.Local(signer)); err != nil {
			t.Fatal(err)
		}
		w, err := Wrap(raw)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	coin := e.GenesisOutpoints()[0]
	a, err := e.CheckAdmission(ctx, state, spend(key, coin, 90), nil)
	if err != nil || a.Deferred || a.Sender != string(owner[:]) {
		t.Fatal("spendable input", a, err)
	}
	if _, err = e.CheckAdmission(ctx, state, spend(key, coin, 101), nil); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("overspend admitted", err)
	}
	stranger := ed25519.NewKeyFromSeed(append(make([]byte, 31), 1))
	if _, err = e.CheckAdmission(ctx, state, spend(stranger, coin, 1), nil); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("foreign input admitted", err)
	}
	if a, err = e.CheckAdmission(ctx, state, spend(stranger, Outpoint{TransactionID: [32]byte{9}}, 1), nil); err != nil || !a.Deferred {
		t.Fatal("unknown input must be deferred, as in execution", a, err)
	}
}
