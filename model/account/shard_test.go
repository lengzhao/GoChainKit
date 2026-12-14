package account

import (
	"context"
	"crypto/ed25519"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/modeltest"
)

type rejectAll struct{}

func (rejectAll) VerifySource(context.Context, uint32, []byte) (shardcap.Source, error) {
	return shardcap.Source{}, context.Canceled
}

func TestShardConfigBinding(t *testing.T) {
	platform := make([]byte, 32)
	ok := Config{Network: ShardNetwork(platform, 1), Shard: &ShardConfig{Platform: platform, ID: 1, Count: 2}, Verifier: rejectAll{}}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
	bad := []Config{
		{Network: "x", Verifier: rejectAll{}},
		{Network: "x", Shard: ok.Shard, Verifier: rejectAll{}},
		{Network: ok.Network, Shard: ok.Shard},
		{Network: ShardNetwork(platform, 2), Shard: &ShardConfig{Platform: platform, ID: 2, Count: 2}, Verifier: rejectAll{}},
		{Network: ok.Network, Shard: ok.Shard, Verifier: rejectAll{}, Allocations: []assetcap.Allocation{{Address: assetcap.Address{}, Amount: 1}}},
	}
	for i, c := range bad {
		if _, err := New(c); err == nil {
			t.Fatalf("config %d accepted", i)
		}
	}
}

func TestUnshardedChainRejectsCrossShardKinds(t *testing.T) {
	ctx := context.Background()
	e, _ := New(Config{Network: "plain"})
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	raw := Transaction{Network: "plain", Kind: KindXTransfer, Nonce: 1, To: assetcap.Address{1}, Amount: 1}
	if err := raw.Sign(key); err != nil {
		t.Fatal(err)
	}
	tx, err := Wrap(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ValidateTransaction(ctx, tx); err == nil || !strings.Contains(err.Error(), "unsharded") {
		t.Fatal(err)
	}
	claim, err := ClaimTransaction("plain", shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 1, Dst: 0, Seq: 1, Amount: 1, TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(ctx, modeltest.Reader(map[string][]byte{}), []core.Transaction{claim}); err == nil {
		t.Fatal("claim executed on an unsharded chain")
	}
	// Signed claims and unknown kinds are malformed.
	for _, bad := range []Transaction{
		{Network: "plain", Kind: KindClaim, PublicKey: key[32:], Claim: &shardcap.Claim{Proof: []byte{1}, Total: 1}},
		{Network: "plain", Kind: 9, Nonce: 1, Amount: 1, PublicKey: key[32:]},
	} {
		if _, err := Wrap(bad); err == nil {
			t.Fatalf("malformed transaction wrapped: %+v", bad)
		}
	}
}

func TestClaimSizeLimit(t *testing.T) {
	platform := make([]byte, 32)
	e, _ := New(Config{Network: ShardNetwork(platform, 0), Shard: &ShardConfig{Platform: platform, ID: 0, Count: 2}, Verifier: rejectAll{}})
	big := make([]byte, MaxTransactionBytes*2)
	var to assetcap.Address
	to[7] = 2 // home 0 of 2
	claim, err := ClaimTransaction(ShardNetwork(platform, 0), shardcap.Claim{Proof: big, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 1, Dst: 0, Seq: 1, To: to, Amount: 1, TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := e.EncodeTransaction(claim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.DecodeTransaction(raw); err != nil {
		t.Fatalf("claim above the transfer limit rejected: %v", err)
	}
}
