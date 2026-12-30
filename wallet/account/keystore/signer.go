package keystore

import (
	"context"
	"errors"
	"fmt"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	gck "github.com/lengzhao/GoChainKit/wallet/account"
	walletkit "github.com/lengzhao/WalletKit"
)

// Signer adapts a GoChainKit signer (keystore/signer over an
// encrypted keystore, or any signcap.Signer) to walletkit.Signer. It signs
// only account v1 transaction envelopes produced by Adapter; the private key
// stays inside the GoChainKit signer.
type Signer struct{ S signcap.Signer }

func (k Signer) Sign(ctx context.Context, envelope []byte) ([]byte, error) {
	if k.S == nil {
		return nil, errors.New("gochainkit: nil signer")
	}
	d, payload, err := gck.DecodeEnvelope(envelope)
	if err != nil {
		return nil, err
	}
	want := account.Domain(d.Chain)
	if d.Chain == "" || d.Purpose != want.Purpose || d.Version != want.Version {
		return nil, fmt.Errorf("gochainkit: refusing to sign domain %s/%s", d.Purpose, d.Version)
	}
	return k.S.Sign(ctx, d, payload)
}

// Account returns the platform account of a GoChainKit signer.
func Account(ctx context.Context, p *gck.Platform, s signcap.Signer) (gck.Account, error) {
	if p == nil || s == nil {
		return gck.Account{}, walletkit.ErrUnauthorized
	}
	pub, err := s.PublicKey(ctx)
	if err != nil {
		return gck.Account{}, err
	}
	if pub.Algorithm != account.KeyAlgorithm {
		return gck.Account{}, fmt.Errorf("gochainkit: account keys use %s, not %s", account.KeyAlgorithm, pub.Algorithm)
	}
	return p.NewAccount(pub.Bytes)
}
