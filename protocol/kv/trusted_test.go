package kv

import (
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

// badSignatureBlock returns the canonical encoding of a structurally valid
// block whose only transaction carries an invalid signature.
func badSignatureBlock(t *testing.T, chain string) ([]byte, []byte, Block) {
	t.Helper()
	tx := Transaction{ChainID: chain, Nonce: 1, Key: []byte("k"), Value: []byte("v")}
	if err := tx.Sign(t.Context(), signertest.Local(ed25519.NewKeyFromSeed(make([]byte, 32)))); err != nil {
		t.Fatal(err)
	}
	tx.Signature[0] ^= 1
	root, err := TransactionRoot([]Transaction{tx})
	if err != nil {
		t.Fatal(err)
	}
	b := Block{Header: BlockHeader{StateScheme: 1, Version: 1, ChainID: chain, TransactionRoot: root}, Transactions: []Transaction{tx}}
	data, _ := wirecodec.Marshal(b)
	txData, _ := wirecodec.Marshal(tx)
	return data, txData, b
}

// The trusted decoders keep every structural and identity check and skip only
// signature verification; the verifying decoders are unchanged.
func TestTrustedDecodeSkipsOnlySignatures(t *testing.T) {
	pr, _ := New(Config{ChainID: "test"})
	p := pr.(core.TrustedDecoder)
	data, txData, raw := badSignatureBlock(t, "test")
	if _, err := pr.DecodeBlock(data); err == nil {
		t.Fatal("verifying decoder accepted a bad signature")
	}
	if _, err := pr.DecodeTransaction(txData); err == nil {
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
	if tx, err := p.DecodeTrustedTransaction(txData); err != nil || tx.ID() != txs[0].ID() {
		t.Fatal(err)
	}
	// Structure and binding are still checked.
	other, otherTx, _ := badSignatureBlock(t, "other")
	if _, err := p.DecodeTrustedBlock(other); err == nil {
		t.Fatal("trusted decoder accepted a foreign chain")
	}
	if _, err := p.DecodeTrustedTransaction(otherTx); err == nil {
		t.Fatal("trusted decoder accepted a foreign chain")
	}
	if _, err := p.DecodeTrustedBlock(append(data, []byte(" {}")...)); err == nil {
		t.Fatal("trusted decoder accepted trailing data")
	}
	raw.Transactions[0].Value = []byte("w") // breaks the transaction root
	forged, _ := wirecodec.Marshal(raw)
	if _, err := p.DecodeTrustedBlock(forged); err == nil {
		t.Fatal("trusted decoder accepted a transaction outside the root")
	}
}
