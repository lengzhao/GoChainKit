package powkv

import (
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestTrustedDecodeSkipsOnlySignatures(t *testing.T) {
	pr, _ := New(Config{ChainID: "test"})
	p := pr.(core.TrustedDecoder)
	tx := Transaction{ChainID: "test", Nonce: 1, Key: []byte("k"), Value: []byte("v")}
	if err := tx.Sign(t.Context(), signertest.Local(ed25519.NewKeyFromSeed(make([]byte, 32)))); err != nil {
		t.Fatal(err)
	}
	tx.Signature[0] ^= 1
	root, _ := TransactionRoot([]Transaction{tx})
	raw := Block{Header: BlockHeader{StateScheme: 1, Version: 1, ChainID: "test", TransactionRoot: root}, Transactions: []Transaction{tx}, Nonce: 7}
	data, _ := wirecodec.Marshal(raw)
	txData, _ := wirecodec.Marshal(tx)
	if _, err := pr.DecodeBlock(data); err == nil {
		t.Fatal("verifying decoder accepted a bad signature")
	}
	b, err := p.DecodeTrustedBlock(data)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := raw.ID()
	if b.ID() != core.ID(string(id[:])) {
		t.Fatal("trusted block identity differs")
	}
	txs, err := pr.Transactions(b)
	if err != nil || len(txs) != 1 {
		t.Fatal(txs, err)
	}
	if enc, err := pr.EncodeTransaction(txs[0]); err != nil || string(enc) != string(txData) {
		t.Fatal("trusted transaction encoding", err)
	}
	if got, err := p.DecodeTrustedTransaction(txData); err != nil || got.ID() != txs[0].ID() {
		t.Fatal(err)
	}
	if _, err := pr.DecodeTransaction(txData); err == nil {
		t.Fatal("verifying decoder accepted a bad signature")
	}
	if _, err := p.DecodeTrustedBlock(append(data, ' ')); err == nil {
		t.Fatal("trusted decoder accepted noncanonical bytes")
	}
	raw.Transactions[0].Value = []byte("w")
	forged, _ := wirecodec.Marshal(raw)
	if _, err := p.DecodeTrustedBlock(forged); err == nil {
		t.Fatal("trusted decoder accepted a transaction outside the root")
	}
	raw.Header.ChainID = "other"
	foreign, _ := wirecodec.Marshal(raw)
	if _, err := p.DecodeTrustedBlock(foreign); err == nil {
		t.Fatal("trusted decoder accepted a foreign chain")
	}
}
