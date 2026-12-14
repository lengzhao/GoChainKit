package composed_test

import (
	"context"
	"crypto/ed25519"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
)

func accountEngine(t testing.TB, network string, allocations ...assetcap.Allocation) *account.Engine {
	t.Helper()
	m, e := account.New(account.Config{Signatures: gcked.Verifier{}, Network: network, Allocations: allocations})
	if e != nil {
		t.Fatal(e)
	}
	return m
}

// accountTx signs raw as a transfer for m's bound chain.
func accountTx(t testing.TB, m *account.Engine, key ed25519.PrivateKey, raw account.Transaction) core.Transaction {
	t.Helper()
	raw.Kind = account.KindTransfer
	raw.Shard = account.ShardID(0) // unsharded chain
	if e := raw.Sign(context.Background(), gcked.Key(key), m.Chain()); e != nil {
		t.Fatal(e)
	}
	tx, e := account.Wrap(raw, m.Chain())
	if e != nil {
		t.Fatal(e)
	}
	return tx
}
