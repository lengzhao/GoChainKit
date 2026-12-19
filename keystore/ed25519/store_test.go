package ed25519

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/keystore"
)

func TestWalletKeysExclusiveAndValidated(t *testing.T) {
	ctx := context.Background()
	store := keystore.NewMemory()
	address, err := CreateAddress(ctx, store, "wallet")
	if err != nil {
		t.Fatal(err)
	}
	key, err := Load(ctx, store, "wallet")
	if err != nil || address != asset.AddressOf(key[32:]) {
		t.Fatal(address, err)
	}
	if _, err = CreateAddress(ctx, store, "wallet"); err == nil {
		t.Fatal("overwrote wallet")
	}
	if err = store.Create(ctx, "bad", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(ctx, store, "bad"); err == nil {
		t.Fatal("malformed key accepted")
	}
}
