package account

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	common "github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/internal/view"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

func TestDynamicPricingArithmetic(t *testing.T) {
	u := asset.Units
	p, err := NewDynamicFee(FeeParameters{Initial: u(1000), Min: u(1), Max: u(1500), MaxTransactions: 1})
	if err != nil {
		t.Fatal(err)
	}
	for load, want := range map[uint64]uint64{0: 875, 2000: 938, 3000: 969, 4000: 1000, 5000: 1000, 6000: 1000, 7000: 1031, 7500: 1046, 8000: 1062, 10000: 1125} {
		got, _, e := p.Adjust(u(1000), load, 0)
		if e != nil || got != u(want) {
			t.Fatal(load, got, e)
		}
	}
	price, rem := u(1), int64(0)
	for range 8 {
		price, rem, err = p.Adjust(price, 10000, rem)
		if err != nil {
			t.Fatal(err)
		}
	}
	if price != u(2) || rem != 0 {
		t.Fatal(price, rem)
	}
	if v, rem, _ := p.Adjust(u(1500), 10000, 0); v != u(1500) || rem != 0 {
		t.Fatal(v, rem)
	}
	if v, rem, _ := p.Adjust(u(1), 0, 0); v != u(1) || rem != 0 {
		t.Fatal(v, rem)
	}
	if ratioBPS(^uint64(0), ^uint64(0)) != 10000 {
		t.Fatal("overflow")
	}
}

func TestDynamicPeriodAndReadmission(t *testing.T) {
	ctx := context.Background()
	u := asset.Units
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender := common.AddressOf(key.Public().(ed25519.PublicKey))
	c := Config{Network: "fees", Signatures: suite.Verifier{}, Allocations: []asset.Allocation{{Address: sender, Amount: u(1000000)}}}
	params := FeeParameters{Initial: u(1000), Min: u(100), Max: u(10000), MaxTransactions: 1}
	p, _ := NewDynamicFee(params)
	e, err := NewWithPricing(c, PricingDeps{Policy: p})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.BindChain("chain/fees"); err != nil {
		t.Fatal(err)
	}
	params.MaxTransactions++
	other, _ := NewDynamicFee(params)
	alt, err := NewWithPricing(c, PricingDeps{Policy: other})
	if err != nil || e.Protocol() == alt.Protocol() {
		t.Fatal("capacity not bound", err)
	}
	state, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	initial := state
	tx := func(n uint64) core.Transaction {
		return signed(t, e, key, Transaction{Nonce: n, MaxFee: u(1000), Call: TransferCall(asset.Address{1}, u(1))})
	}
	if _, err = e.ExecuteInContext(ctx, modeltest.Reader(state), []core.Transaction{tx(1), tx(2)}, blockEnv{height: 1}); !errors.Is(err, core.ErrDeferredTransaction) {
		t.Fatal("capacity", err)
	}
	for h := uint64(1); h <= 120; h++ {
		var txs []core.Transaction
		if h <= 60 {
			txs = []core.Transaction{tx(h)}
		}
		tr, err := e.ExecuteInContext(ctx, modeltest.Reader(state), txs, blockEnv{height: h})
		if err != nil {
			t.Fatal(h, err)
		}
		state, err = core.ApplyStateChanges(ctx, state, tr.Writes, tr.Deletes)
		if err != nil {
			t.Fatal(err)
		}
		view, err := e.ReadFees(ctx, modeltest.Reader(state))
		if err != nil || view.Height != h {
			t.Fatal(view, err)
		}
		if h < 60 && view.BaseGasPrice != u(1000) {
			t.Fatal("early adjustment", h)
		}
		if h == 60 {
			if view.AppliedPrice != u(1000) || view.BaseGasPrice != u(1125) || view.From != 61 || view.Load != 10000 || view.GasUsed != 1 || view.NextAdjustment != 120 {
				t.Fatal(view)
			}
			a, err := e.CheckAdmission(ctx, modeltest.Reader(state), tx(61), blockEnv{height: 61})
			if err != nil || !a.Deferred || !a.Blocked {
				t.Fatal(a, err)
			}
			if _, err = e.ExecuteInContext(ctx, modeltest.Reader(state), []core.Transaction{tx(61)}, blockEnv{height: 61}); !errors.Is(err, core.ErrDeferredTransaction) {
				t.Fatal("underpriced executed", err)
			}
		}
		if h == 120 {
			if view.BaseGasPrice != u(985) || len(view.History) != 2 {
				t.Fatal(view)
			}
			a, err := e.CheckAdmission(ctx, modeltest.Reader(state), tx(61), blockEnv{height: 121})
			if err != nil || a.Deferred || a.Blocked {
				t.Fatal(a, err)
			}
		}
	}
	v, err := e.ReadFees(ctx, modeltest.Reader(initial))
	if err != nil || v.Height != 0 || v.BaseGasPrice != u(1000) {
		t.Fatal("parent changed", v, err)
	}
}

// Capacity reservations protect the block; only the metered portion counts
// toward the next price. Use a low transaction count so gas dominates.
func TestDynamicMeteredGasLoad(t *testing.T) {
	u := asset.Units
	cfg := FeeParameters{Initial: u(1000), Min: u(10), Max: u(2000), MaxTransactions: 4000}
	p, err := NewDynamicFee(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e, err := NewWithPricing(Config{Network: "gas", Signatures: suite.Verifier{}}, PricingDeps{Policy: p})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	state, err := e.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parent := modeltest.Reader(state)
	for _, tc := range []struct{ used, load uint64 }{{0, 2}, {24000000, 8000}, {30000000, 10000}} {
		b := blockBatch{engine: e, gas: 30000000, used: tc.used, receipts: []core.Receipt{{}}, st: viewStore{view.New(parent)}, prices: feeState{Price: cfg.Initial}}
		if err := b.settlePricing(ctx); err != nil || b.prices.Load != tc.load {
			t.Fatal(tc, b.prices, err)
		}
	}
}

func TestDynamicLinearEdges(t *testing.T) {
	u := asset.Units
	p, err := NewDynamicFee(FeeParameters{Initial: u(32000), Min: u(1), Max: u(40000), MaxTransactions: 1})
	if err != nil {
		t.Fatal(err)
	}
	for load, want := range map[uint64]uint64{0: 28000, 3900: 31900, 3999: 31999, 4000: 32000, 6000: 32000, 6001: 32001, 6100: 32100, 10000: 36000} {
		got, rem, err := p.Adjust(u(32000), load, 0)
		if err != nil || got != u(want) || rem != 0 {
			t.Fatalf("load %d: got %v remainder %d, want %d: %v", load, got, rem, want, err)
		}
	}
	for _, load := range []uint64{4000, 5000, 6000} {
		got, rem, err := p.Adjust(u(32000), load, -123)
		if err != nil || got != u(32000) || rem != -123 {
			t.Fatal(load, got, rem, err)
		}
	}
}
