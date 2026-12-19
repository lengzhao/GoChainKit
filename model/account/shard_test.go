package account

import (
	"context"
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

func TestShardConfigBinding(t *testing.T) {
	platform := make([]byte, 32)
	ok := Config{Network: ShardNetwork(platform, 1), Signatures: gcked.Verifier{}, Shard: &ShardConfig{Platform: platform, ID: 1}}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
	bad := []Config{

		{Network: "x", Shard: ok.Shard},
		{Network: ok.Network, Shard: ok.Shard, Fees: FeeTable{{From: 1}}},
		{Network: ShardNetwork(platform, 0), Shard: &ShardConfig{Platform: platform, ID: 0}},
		{Network: ok.Network, Shard: ok.Shard, Allocations: []assetcap.Allocation{{Address: assetcap.Address{}, Amount: assetcap.Units(0)}}},
		{Network: ok.Network, Shard: ok.Shard, Signatures: nil},
	}
	for i, c := range bad {
		if i < len(bad)-1 {
			c.Signatures = gcked.Verifier{}
		}
		if _, err := New(c); err == nil {
			t.Fatalf("config %d accepted", i)
		}
	}
}

func TestUnshardedChainRejectsCrossShardKinds(t *testing.T) {
	ctx := context.Background()
	e := testEngine(t, "plain")
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	tx := signed(t, e, key, Transaction{Kind: KindCall, Shard: ShardID(0), Nonce: 1, Payload: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: 1, To: assetcap.Address{1}, Amount: assetcap.Units(1)})})
	if err := e.ValidateTransaction(ctx, tx); err == nil || !strings.Contains(err.Error(), "unsharded") {
		t.Fatal(err)
	}
	for _, bad := range []Transaction{
		{Kind: 9, Nonce: 1, PublicKey: key[32:], Payload: &TransferPayload{Amount: assetcap.Units(1)}},
	} {
		if _, err := Wrap(bad, e.Chain()); err == nil {
			t.Fatalf("malformed transaction wrapped: %+v", bad)
		}
	}
}
