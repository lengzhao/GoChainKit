package account

import (
	"context"
	"crypto/ed25519"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
)

// testEngine builds an unsharded engine bound to chain "chain/<network>".
func testEngine(t testing.TB, network string, allocations ...assetcap.Allocation) *Engine {
	t.Helper()
	return bound(t, Config{Network: network, Allocations: allocations, Signatures: gcked.Verifier{}})
}

// shardEngine builds shard id of a count-shard platform, bound to its own chain.
func shardEngine(t testing.TB, platform []byte, id, count uint32, allocations ...assetcap.Allocation) *Engine {
	t.Helper()
	return bound(t, Config{Network: ShardNetwork(platform, id), Allocations: allocations, Signatures: gcked.Verifier{}, Shard: &ShardConfig{Platform: platform, ID: id, Count: count}, Verifier: rejectAll{}})
}

func bound(t testing.TB, c Config) *Engine {
	t.Helper()
	e, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.BindChain(core.ID("chain/" + c.Network)); err != nil {
		t.Fatal(err)
	}
	return e
}

// signed signs raw as a transfer for e's chain and sender home shard.
func signed(t testing.TB, e *Engine, key ed25519.PrivateKey, raw Transaction) core.Transaction {
	t.Helper()
	tx, err := sign(e, key, raw)
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

func sign(e *Engine, key ed25519.PrivateKey, raw Transaction) (core.Transaction, error) {
	if raw.Kind == 0 {
		raw.Kind = KindTransfer
	}
	if raw.Shard == nil {
		raw.Shard = ShardID(0)
		if e.shard != nil {
			raw.Shard = ShardID(e.shard.ID)
		}
	}
	if err := raw.Sign(context.Background(), gcked.Key(key), e.Chain()); err != nil {
		return nil, err
	}
	return Wrap(raw, e.Chain())
}

func (t Transaction) withKey(key ed25519.PrivateKey) Transaction {
	t.PublicKey = key.Public().(ed25519.PublicKey)
	return t
}
