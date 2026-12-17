package account

import (
	"context"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"

	"testing"
)

func TestEscrowLocksRealBalanceAndReleasesOnce(t *testing.T) {
	ctx := context.Background()
	owner := assetcap.Address{1}
	e := testEngine(t, "locked", assetcap.Allocation{Address: owner, Amount: assetcap.Units(100)})
	state, _ := e.Genesis(ctx)
	locked, err := e.Lock(ctx, modeltest.Reader(state), assetcap.Lock{ID: "position", Owner: owner, Amount: assetcap.Units(60)})
	if err != nil {
		t.Fatal(err)
	}
	next, err := core.ApplyStateChanges(ctx, state, locked.Writes, locked.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), owner); balance != assetcap.Units(40) {
		t.Fatal("stake remained spendable", balance)
	}
	if _, err := e.Lock(ctx, modeltest.Reader(next), assetcap.Lock{ID: "too-much", Owner: owner, Amount: assetcap.Units(50)}); err == nil {
		t.Fatal("unfunded stake accepted")
	}
	released, err := e.Release(ctx, modeltest.Reader(next), assetcap.Release{ID: "position", To: owner})
	if err != nil {
		t.Fatal(err)
	}
	next, err = core.ApplyStateChanges(ctx, next, released.Writes, released.Deletes)
	if err != nil {
		t.Fatal(err)
	}
	if balance, _ := Balance(ctx, modeltest.Reader(next), owner); balance != assetcap.Units(100) {
		t.Fatal("release changed supply", balance)
	}
	if _, err := e.Release(ctx, modeltest.Reader(next), assetcap.Release{ID: "position", To: owner}); err == nil {
		t.Fatal("duplicate release accepted")
	}
	if _, err := e.Lock(ctx, modeltest.Reader(next), assetcap.Lock{ID: "position", Owner: owner, Amount: assetcap.Units(1)}); err == nil {
		t.Fatal("position ID reused")
	}
}
