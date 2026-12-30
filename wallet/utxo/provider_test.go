package wallet_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"testing"

	"github.com/lengzhao/GoChainKit/model/utxo"
	"github.com/lengzhao/GoChainKit/tests/signertest"
	wallet "github.com/lengzhao/GoChainKit/wallet/utxo"
	"github.com/lengzhao/WalletKit/keystore"
)

func TestStoreSignerCompatibility(t *testing.T) {
	ctx := t.Context()
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	store := keystore.NewMemory()
	if err := store.Create(ctx, "wallet", key); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(utxo.Transaction{Network: "dev", Inputs: []utxo.Input{{}}, Outputs: []utxo.Output{{Amount: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	want, err := wallet.SignEncoded(t.Context(), signertest.Local(key), raw)
	if err != nil {
		t.Fatal(err)
	}
	s, closeKey, err := wallet.Open(ctx, store, "wallet")
	if err != nil {
		t.Fatal(err)
	}
	got, err := wallet.SignEncoded(ctx, s, raw)
	closeKey()
	if err != nil || got.ID != want.ID || !bytes.Equal(got.Data, want.Data) {
		t.Fatal("offline transaction changed", err)
	}
	if _, err = wallet.SignEncoded(ctx, s, raw); err == nil {
		t.Fatal("used closed key")
	}
}
