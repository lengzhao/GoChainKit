package composed

import (
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
)

func benchmarkWireDecode[T any](b *testing.B, value T) {
	raw, err := wirecodec.Marshal(value)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	for b.Loop() {
		var out T
		if err := wirecodec.Unmarshal(raw, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkWireBlock(b *testing.B) {
	for _, kind := range []BlockType{GenericBlockType, ShardBlockType} {
		name := "Generic"
		hash := make([]byte, 32)
		h := Header{Type: kind, Version: 1, Binding: hash, Parent: hash, Height: 42, TransactionsRoot: hash, StateRoot: hash, ReceiptsRoot: hash, Producer: hash, Consensus: hash}
		if kind == ShardBlockType {
			name = "Shard"
			h.Producer = []byte{0, 1}
		}
		b.Run(name+"/Header", func(b *testing.B) { benchmarkWireDecode(b, h) })
		block := Envelope{Header: h, Proof: make([]byte, 64)}
		b.Run(name+"/Empty", func(b *testing.B) { benchmarkWireDecode(b, block) })
		for range 256 {
			block.Transactions = append(block.Transactions, make([]byte, 256))
		}
		b.Run(name+"/256Tx", func(b *testing.B) { benchmarkWireDecode(b, block) })
	}
}
