package accountwallet_test

import (
	"bytes"
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	legacy "github.com/lengzhao/GoChainKit/keystore/ed25519"
	gochainkit "github.com/lengzhao/GoChainKit/wallet/account"
	adapter "github.com/lengzhao/GoChainKit/wallet/account/keystore"
	"github.com/lengzhao/WalletKit/keystore"
	custody "github.com/lengzhao/WalletKit/keystore/signer"
)

func TestReplaceChainSignerWithWalletKit(t *testing.T) {
	ctx := t.Context()
	n := newNet(t)
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{17}, 32))
	defer clear(key)
	store := keystore.NewMemory()
	if err := store.Create(ctx, "alice", key); err != nil {
		t.Fatal(err)
	}
	signer, err := custody.New[core.ID](custody.Config{KeyID: "alice"}, custody.Deps{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	replacement := adapter.Signer{S: signer}
	account, err := replacement.Owner(ctx, n.p)
	if err != nil {
		t.Fatal(err)
	}
	tx := transfer(1, 1, 2)
	first, err := gochainkit.Sign(ctx, n.p, account, tx, adapter.Signer{S: legacy.Key(key)})
	if err != nil {
		t.Fatal(err)
	}
	second, err := gochainkit.Sign(ctx, n.p, account, tx, replacement)
	if err != nil || first.Data != second.Data || first.ID != second.ID {
		t.Fatal("signer changed transaction", err)
	}
	if _, err = n.admit(1, rawData(t, second)); err != nil {
		t.Fatal(err)
	}
}
