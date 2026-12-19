package account

import (
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/internal/wirecodec"
)

// Measure decoding and preparation without the verified cache or signature check.
func BenchmarkWireAccount(b *testing.B) {
	for _, tc := range []struct {
		name string
		tx   Transaction
	}{
		{"Transfer", Transaction{Kind: KindTransfer, Payload: &TransferPayload{Amount: asset.Units(1)}}},
		{"Deploy64KiB", Transaction{Kind: KindDeploy, Fee: asset.Units(1), Payload: &DeployPayload{Code: make([]byte, 64<<10), GasLimit: 1}}},
	} {
		tx := tc.tx
		tx.Nonce = 1
		tx.PublicKey = make([]byte, 32)
		tx.Signature = make([]byte, 64)
		raw, err := wirecodec.Marshal(tx)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tc.name+"/Decode", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for b.Loop() {
				var out Transaction
				if err := wirecodec.Unmarshal(raw, &out); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tc.name+"/Prepare", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(raw)))
			for b.Loop() {
				v, err := decodeBinaryBody(raw)
				if err != nil {
					b.Fatal(err)
				}
				if _, err = prepare(v, "chain", raw); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
