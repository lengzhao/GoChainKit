package utxo_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"reflect"
	"testing"

	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/utxo"
	wk "github.com/lengzhao/WalletKit"
	rawsign "github.com/lengzhao/WalletKit/signer/raw"
)

type plugin func(context.Context, []byte) ([]byte, error)

func (f plugin) Sign(ctx context.Context, p []byte) ([]byte, error) { return f(ctx, p) }

func TestExternalInputs(t *testing.T) {
	keys := []ed25519.PrivateKey{ed25519.NewKeyFromSeed(make([]byte, 32)), ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, 32))}
	blank := func() utxo.Transaction {
		return utxo.Transaction{Network: "dev", Inputs: []utxo.Input{{}, {Previous: utxo.Outpoint{Index: 1}}}, Outputs: []utxo.Output{{Amount: 1}}}
	}
	want := blank()
	var providers []rawsign.Key
	for i, k := range keys {
		pub := k.Public().(ed25519.PublicKey)
		want.Inputs[i].PublicKey = pub
		providers = append(providers, rawsign.Key{PublicKey: pub, Signer: plugin(func(_ context.Context, p []byte) ([]byte, error) {
			sig := ed25519.Sign(k, p)
			clear(p)
			return sig, nil
		})})
	}
	wire, err := wirecodec.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	payload := append([]byte("gochainkit/utxo/sign/v1\x00"), wire...)
	for i, k := range keys {
		want.Inputs[i].Signature = ed25519.Sign(k, payload)
	}
	got := blank()
	if err = got.SignWith(t.Context(), providers...); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal("wire compatibility", err)
	}
	legacy := blank()
	if err = legacy.Sign(keys...); err != nil || !reflect.DeepEqual(got, legacy) {
		t.Fatal("legacy mismatch", err)
	}
	for _, failure := range []error{wk.ErrRejected, wk.ErrInvalidProof, context.Canceled} {
		ctx, cancel := context.WithCancel(t.Context())
		providers[1].Signer = plugin(func(_ context.Context, p []byte) ([]byte, error) {
			switch failure {
			case wk.ErrInvalidProof:
				return ed25519.Sign(keys[0], p), nil
			case context.Canceled:
				cancel()
				return ed25519.Sign(keys[1], p), nil
			}
			return nil, failure
		})
		tx := blank()
		err = tx.SignWith(ctx, providers...)
		cancel()
		if !errors.Is(err, failure) || !reflect.DeepEqual(tx, blank()) {
			t.Fatalf("expected atomic failure %v, got %v", failure, err)
		}
	}
}
