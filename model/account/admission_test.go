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

func TestCheckAdmissionNonceAndBalance(t *testing.T) {
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	e, err := New(Config{Network: "accounts", Allocations: []assetcap.Allocation{{Address: sender, Amount: 100}}})
	if err != nil {
		t.Fatal(err)
	}
	genesis, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state := modeltest.Reader(genesis)
	tx := func(nonce, amount uint64) core.Transaction {
		raw := Transaction{Network: "accounts", Nonce: nonce, To: assetcap.Address{1}, Amount: amount, Fee: 1}
		if err := raw.Sign(key); err != nil {
			t.Fatal(err)
		}
		w, err := Wrap(raw)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	a, err := e.CheckAdmission(ctx, state, tx(1, 10), nil)
	if err != nil || a.Deferred || a.Gap != 0 || a.Sender != string(sender[:]) {
		t.Fatal("executable transfer", a, err)
	}
	if a, err = e.CheckAdmission(ctx, state, tx(1, 100), nil); err != nil || !a.Deferred {
		t.Fatal("unfunded next transfer must be deferred", a, err)
	}
	if a, err = e.CheckAdmission(ctx, state, tx(4, 1), nil); err != nil || !a.Deferred || a.Gap != 3 {
		t.Fatal("future nonce gap", a, err)
	}
	result, err := e.Execute(ctx, state, []core.Transaction{tx(1, 10)})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, genesis, result.Writes, result.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.CheckAdmission(ctx, modeltest.Reader(next), tx(1, 10), nil); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("consumed nonce admitted", err)
	}
}
