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
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

type rejectAll struct{}

func (rejectAll) VerifySource(context.Context, uint64, []byte) (shardcap.Source, error) {
	return shardcap.Source{}, context.Canceled
}

func TestShardConfigBinding(t *testing.T) {
	platform := make([]byte, 32)
	ok := Config{Network: ShardNetwork(platform, 1), Signatures: gcked.Verifier{}, Shard: &ShardConfig{Platform: platform, ID: 1}, Verifier: rejectAll{}}
	if _, err := New(ok); err != nil {
		t.Fatal(err)
	}
	// Without a claim verifier the engine follows the neighbor protocol.
	neighbor := ok
	neighbor.Verifier = nil
	if _, err := New(neighbor); err != nil {
		t.Fatal(err)
	}
	bad := []Config{
		{Network: "x", Verifier: rejectAll{}},
		{Network: "x", Shard: ok.Shard, Verifier: rejectAll{}},
		{Network: ok.Network, Shard: ok.Shard, Fees: FeeTable{{From: 1}}},
		{Network: ShardNetwork(platform, 0), Shard: &ShardConfig{Platform: platform, ID: 0}, Verifier: rejectAll{}},
		{Network: ok.Network, Shard: ok.Shard, Verifier: rejectAll{}, Allocations: []assetcap.Allocation{{Address: assetcap.Address{}, Amount: assetcap.Units(0)}}},
		{Network: ok.Network, Shard: ok.Shard, Verifier: rejectAll{}, Signatures: nil},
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
	tx := signed(t, e, key, Transaction{Kind: KindXTransfer, Shard: ShardID(0), DstShard: ShardID(1), Nonce: 1, To: assetcap.Address{1}, Amount: assetcap.Units(1)})
	if err := e.ValidateTransaction(ctx, tx); err == nil || !strings.Contains(err.Error(), "unsharded") {
		t.Fatal(err)
	}
	claim, err := ClaimTransaction(e.Chain(), shardcap.Claim{Proof: []byte{1}, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 2, Dst: 1, Seq: 1, Amount: assetcap.Units(1), TxID: make([]byte, 32)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Execute(ctx, modeltest.Reader(map[string][]byte{}), []core.Transaction{claim}); err == nil {
		t.Fatal("claim executed on an unsharded chain")
	}
	// Signed claims and unknown kinds are malformed.
	for _, bad := range []Transaction{
		{Kind: KindClaim, PublicKey: key[32:], Claim: &shardcap.Claim{Proof: []byte{1}, Total: 1}},
		{Kind: 9, Nonce: 1, Amount: assetcap.Units(1), PublicKey: key[32:]},
	} {
		if _, err := Wrap(bad, e.Chain()); err == nil {
			t.Fatalf("malformed transaction wrapped: %+v", bad)
		}
	}
}

func TestClaimSizeLimit(t *testing.T) {
	platform := make([]byte, 32)
	e := shardEngine(t, platform, 1, 2)
	big := make([]byte, MaxTransactionBytes*2)
	var to assetcap.Address
	to[7] = 2 // home 0 of 2
	claim, err := ClaimTransaction(e.Chain(), shardcap.Claim{Proof: big, Total: 1, Messages: []shardcap.ClaimedMessage{{Message: shardcap.Message{Src: 2, Dst: 1, Seq: 1, To: to, Amount: assetcap.Units(1), TxID: make([]byte, 32)}}}})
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
