package kv

import (
	"bytes"
	"crypto/ed25519"
	"testing"

	rawsign "github.com/lengzhao/WalletKit/signer/raw"
)

func TestWalletKitLegacyPayload(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	tx := Transaction{ChainID: "test", Key: []byte("a"), Nonce: 1, PublicKey: key[32:]}
	p, err := tx.payload()
	if err != nil {
		t.Fatal(err)
	}
	s, err := rawsign.Local(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.SignWith(t.Context(), s); err != nil || !bytes.Equal(tx.Signature, ed25519.Sign(key, p)) {
		t.Fatal("tx-sign/v1 changed", err)
	}
}
