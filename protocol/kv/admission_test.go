package kv

import (
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/signertest"
)

func TestCheckAdmissionNonceRule(t *testing.T) {
	ctx := context.Background()
	p, err := New(Config{ChainID: "dev"})
	if err != nil {
		t.Fatal(err)
	}
	checker := p.(core.AdmissionChecker)
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	tx := func(nonce uint64) core.Transaction {
		raw := Transaction{ChainID: "dev", Nonce: nonce, Key: []byte("k"), Value: []byte("v")}
		if err := raw.Sign(t.Context(), signertest.Local(key)); err != nil {
			t.Fatal(err)
		}
		w, err := WrapTransaction(raw)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	sender := sha256Sender(key)
	state := core.NewMapState(map[string][]byte{nonceKey(sender): binary.BigEndian.AppendUint64(nil, 4)}, "")
	if _, err := checker.CheckAdmission(ctx, nil, nil, state, tx(4)); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("consumed nonce admitted", err)
	}
	a, err := checker.CheckAdmission(ctx, nil, nil, state, tx(5))
	if err != nil || a.Deferred || a.Gap != 0 || a.Sender != string(sender[:]) {
		t.Fatal("next nonce not executable", a, err)
	}
	a, err = checker.CheckAdmission(ctx, nil, nil, state, tx(9))
	if err != nil || !a.Deferred || a.Gap != 4 {
		t.Fatal("future nonce gap", a, err)
	}
	other, _ := New(Config{ChainID: "other"})
	if _, err := other.(core.AdmissionChecker).CheckAdmission(ctx, nil, nil, state, tx(5)); !errors.Is(err, core.ErrInvalidTransaction) {
		t.Fatal("foreign chain admitted", err)
	}
}

func sha256Sender(key ed25519.PrivateKey) Address {
	return Transaction{PublicKey: key.Public().(ed25519.PublicKey)}.Sender()
}
