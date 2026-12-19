package storage_test

import (
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
)

// accountTx signs raw as a transfer for m's bound chain.
func accountTx(t testing.TB, m *account.Engine, key ed25519.PrivateKey, raw account.Transaction) core.Transaction {
	t.Helper()
	raw.Kind = account.KindTransfer
	if e := raw.Sign(context.Background(), gcked.Key(key), m.Chain()); e != nil {
		t.Fatal(e)
	}
	tx, e := account.Wrap(raw, m.Chain())
	if e != nil {
		t.Fatal(e)
	}
	return tx
}
