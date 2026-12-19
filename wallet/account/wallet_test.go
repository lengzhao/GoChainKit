package accountwallet_test

import (
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/keystore"
	signer "github.com/lengzhao/GoChainKit/keystore/signer"
	accountwallet "github.com/lengzhao/GoChainKit/wallet/account"
)

func TestOfflineTransferRoundTrip(t *testing.T) {
	ctx := t.Context()
	store := keystore.NewMemory()
	if err := store.Create(ctx, "test", ed25519.NewKeyFromSeed(make([]byte, 32))); err != nil {
		t.Fatal(err)
	}
	s, err := signer.New(signer.Config{KeyID: "test"}, signer.Deps{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	w, err := accountwallet.New(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	p := query.Platform{ShardCount: 2, Shards: []query.PlatformShard{{ID: 1, Network: "root", Chain: "01"}, {ID: 2, Network: "child", Chain: "02"}}}
	dst := uint64(2)
	tx := w.Transfer(asset.Address{1}, asset.Units(8), asset.Units(2), 1, &dst)
	signed, err := w.Sign(ctx, &p, 1, tx)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := accountwallet.DecodeSigned(signed)
	if err != nil || !decoded.CrossTransfer() || decoded.Sender() != w.Addr || *decoded.Destination() != dst || signed.Operation != "xtransfer" {
		t.Fatalf("unexpected signed transfer %+v: %v", signed, err)
	}
	signed.Shard = 2
	if _, err := accountwallet.DecodeSigned(signed); err == nil {
		t.Fatal("accepted mismatched shard")
	}
}
