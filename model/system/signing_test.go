package system_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/signing"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
	wk "github.com/lengzhao/WalletKit"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
)

func TestCandidateVerifierReplacement(t *testing.T) {
	ctx := t.Context()
	device := suite.Key[core.ID](ed25519.NewKeyFromSeed(make([]byte, 32)))
	pub, err := device.PublicKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := &system.Candidate{Member: validator.Member{ID: "a", Key: pub}, Proof: []byte("old")}
	tx := system.Invocation{Method: "Register", Args: &system.CandidatePayload{Stake: asset.Units(1), Candidate: c}}
	tx.Nonce = 1
	tx.PublicKey = pub.Bytes
	payload, err := tx.CandidatePayload()
	if err != nil {
		t.Fatal(err)
	}
	reject := signing.VerifyFunc(func(_ context.Context, k signer.PublicKey, d signer.Domain, p, s []byte) error {
		if !bytes.Equal(k.Bytes, pub.Bytes) || d != system.CandidateDomain("chain") || !bytes.Equal(p, payload) {
			t.Fatal("wrong request")
		}
		clear(s)
		return wk.ErrRejected
	})
	if err = tx.SignCandidate(ctx, device, "chain", reject); !errors.Is(err, wk.ErrRejected) || string(c.Proof) != "old" {
		t.Fatal("rejection modified proof", err)
	}
	if err = tx.SignCandidate(ctx, device, "chain", nil); err == nil || string(c.Proof) != "old" {
		t.Fatal("missing verifier accepted")
	}
	if err = tx.SignCandidate(ctx, device, "chain", suite.Verifier[core.ID]{}); err != nil {
		t.Fatal(err)
	}
	want, err := device.Sign(ctx, system.CandidateDomain("chain"), payload)
	if err != nil || !bytes.Equal(want, c.Proof) {
		t.Fatal("candidate proof changed", err)
	}
}
