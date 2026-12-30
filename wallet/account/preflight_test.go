package accountwallet_test

import (
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	wallet "github.com/lengzhao/GoChainKit/wallet/account"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
)

type countedKey struct {
	signer.Signer
	calls int
}

func (k *countedKey) Sign(ctx context.Context, d signer.Domain, b []byte) ([]byte, error) {
	k.calls++
	return k.Signer.Sign(ctx, d, b)
}

func TestPreflightBeforeBothDevices(t *testing.T) {
	ctx := t.Context()
	device := &countedKey{Signer: suite.Key[core.ID](ed25519.NewKeyFromSeed(make([]byte, 32)))}
	member := &countedKey{Signer: device.Signer}
	w, err := wallet.New(ctx, device)
	if err != nil {
		t.Fatal(err)
	}
	m := &wallet.CandidateSigner{Signer: member, Verifier: suite.Verifier[core.ID]{}}
	pub, _ := member.PublicKey(ctx)
	p := &query.Platform{ShardCount: 3, Shards: []query.PlatformShard{{ID: 1, Chain: "01"}, {ID: 2, Chain: "02"}, {ID: 4, Chain: "04"}}}
	candidate := func(dst uint64, stake uint64) account.Transaction {
		a := asset.Units(stake)
		return account.Transaction{Nonce: 1, Allowance: a, Call: system.Election.MustCall("Register", system.CandidatePayload{ToShard: &dst, Stake: a, Candidate: &system.Candidate{Member: validator.Member{ID: "a", Key: pub}}})}
	}
	amount := asset.Units(1)
	dst := uint64(4)
	zero := asset.Units(0)
	for _, v := range []struct {
		name   string
		tx     account.Transaction
		fee    *asset.Amount
		member *wallet.CandidateSigner
	}{
		{"non-neighbor candidate", candidate(4, 1), nil, m},
		{"unknown destination", candidate(3, 1), nil, m},
		{"empty stake", candidate(2, 0), nil, m},
		{"fee", candidate(2, 1), &zero, m},
		{"delegate", account.Transaction{Nonce: 1, Allowance: amount, Call: system.Election.MustCall("Delegate", system.DelegatePayload{Candidate: asset.Address{1}, Amount: amount, ToShard: &dst})}, nil, nil},
		{"transfer", w.Transfer(asset.Address{1}, amount, amount, 1, &dst), nil, nil},
	} {
		if _, err := w.QuoteAndSign(ctx, p, 1, v.tx, v.fee, v.member); err == nil || device.calls != 0 || member.calls != 0 {
			t.Fatalf("%s: err=%v calls=%d/%d", v.name, err, device.calls, member.calls)
		}
	}
	out, err := w.QuoteAndSign(ctx, p, 1, candidate(2, 1), nil, m)
	if err != nil || out.Operation != "candidate" || device.calls != 1 || member.calls != 1 {
		t.Fatalf("valid registration: %v calls=%d/%d", err, device.calls, member.calls)
	}
	tx, err := wallet.DecodeSigned(out)
	if err != nil {
		t.Fatal(err)
	}
	again, err := wallet.EncodeSigned(tx, p.ChainID(1))
	if err != nil || again.ID != out.ID || again.Data != out.Data || again.Operation != out.Operation {
		t.Fatal("inconsistent encoding", err)
	}
}
