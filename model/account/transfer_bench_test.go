package account

import (
	"crypto/ed25519"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

// BenchmarkTransferBatch measures execution with warm verification caches.
// Each iteration starts with the same state and a sequence of 256 signed calls.
func BenchmarkTransferBatch(b *testing.B) {
	ctx := b.Context()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	sender := asset.AddressOf(key.Public().(ed25519.PublicKey))
	e := testEngine(b, "batch", assetcap.Allocation{Address: sender, Amount: assetcap.Units(1000)})
	state, err := e.Genesis(ctx)
	if err != nil {
		b.Fatal(err)
	}
	txs := make([]core.Transaction, 256)
	for i := range txs {
		recipient := assetcap.Address{1, byte(i)}
		txs[i] = signed(b, e, key, Transaction{Nonce: uint64(i + 1), MaxFee: assetcap.Units(1), Call: TransferCall(recipient, assetcap.Units(1))})
	}
	run := func() {
		if _, err := e.Execute(ctx, modeltest.Reader(state), txs); err != nil {
			b.Fatal(err)
		}
	}
	run()
	b.ReportAllocs()
	for b.Loop() {
		run()
	}
	b.ReportMetric(float64(len(txs))*float64(b.N)/b.Elapsed().Seconds(), "tx/s")
}
