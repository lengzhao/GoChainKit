package transactions

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/kv"
	"github.com/lengzhao/GoChainKit/protocol/powkv"
	"github.com/lengzhao/GoChainKit/storage/backend"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestKVEmptyEncoding(t *testing.T) {
	const chain = "empty"
	plain, err := kv.New(kv.Config{ChainID: chain})
	if err != nil {
		t.Fatal(err)
	}
	pow, err := powkv.New(powkv.Config{ChainID: chain})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []core.Protocol{plain, pow} {
		t.Run(p.Protocol().Name, func(t *testing.T) {
			ctx := context.Background()
			trusted := p.(core.TrustedDecoder)
			a, err := New(Config{MaxTransactions: 1}, Deps{Protocol: p, Backend: backend.NewMemory()})
			if err != nil {
				t.Fatal(err)
			}
			if err = a.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer a.Stop(ctx)
			v := kv.Transaction{ChainID: chain, Nonce: 1, Key: []byte("k")}
			key := ed25519.NewKeyFromSeed(make([]byte, 32))
			if err = v.Sign(t.Context(), signertest.Local(key)); err != nil {
				t.Fatal(err)
			}
			marshal := func(x any) []byte {
				t.Helper()
				data, e := wirecodec.Marshal(x)
				if e != nil {
					t.Fatal(e)
				}
				return data
			}
			nullValue := marshal(v)
			empty := v
			empty.Value = []byte{}
			canonical := marshal(empty)
			foreign := empty
			foreign.ChainID = "other"
			if err := foreign.Sign(t.Context(), signertest.Local(key)); err != nil {
				t.Fatal(err)
			}
			for _, input := range []kv.Transaction{v, empty} {
				tx, e := kv.WrapTransaction(input)
				if e != nil {
					t.Fatal(e)
				}
				raw, e := p.EncodeTransaction(tx)
				if e != nil || !bytes.Equal(raw, canonical) {
					t.Errorf("noncanonical value for nil=%t: %v", input.Value == nil, e)
				}
				if e = a.Put(ctx, tx); e != nil {
					t.Error(e)
				}
			}
			for _, decode := range []func([]byte) (core.Transaction, error){p.DecodeTransaction, trusted.DecodeTrustedTransaction} {
				if _, e := decode(marshal(foreign)); e == nil {
					t.Error("accepted valid transaction from another chain")
				}
				if _, e := decode(nullValue); e == nil {
					t.Error("accepted null value")
				}
				tx, e := decode(canonical)
				if e != nil {
					t.Fatal(e)
				}
				raw, e := p.EncodeTransaction(tx)
				if e != nil || !bytes.Equal(raw, canonical) {
					t.Error("transaction round trip", e)
				}
			}
			block := func(txs []kv.Transaction) []byte {
				root, e := kv.TransactionRoot(txs)
				if e != nil {
					t.Fatal(e)
				}
				h := kv.BlockHeader{StateScheme: 2, Version: 1, ChainID: chain, TransactionRoot: root}
				if p == pow {
					return marshal(powkv.Block{Header: h, Transactions: txs, Nonce: 7})
				}
				return marshal(kv.Block{Header: h, Transactions: txs})
			}
			for _, decode := range []func([]byte) (core.Block, error){p.DecodeBlock, trusted.DecodeTrustedBlock} {
				for _, bad := range [][]kv.Transaction{nil, {v}} {
					if _, e := decode(block(bad)); e == nil {
						t.Errorf("accepted null in block with %d transactions", len(bad))
					}
				}
				for _, good := range [][]kv.Transaction{{}, {empty}} {
					raw := block(good)
					b, e := decode(raw)
					if e != nil {
						t.Fatal(e)
					}
					again, e := p.EncodeBlock(b)
					if e != nil || !bytes.Equal(raw, again) {
						t.Error("block round trip", e)
					}
				}
			}
		})
	}
}
