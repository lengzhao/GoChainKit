package keystore

import (
	"bytes"
	"context"

	gck "github.com/lengzhao/GoChainKit/wallet/account"
	walletkit "github.com/lengzhao/WalletKit"
)

// ContractSigner exposes the account bound to the signing key.
type ContractSigner interface {
	walletkit.Signer[[]byte]
	Owner(context.Context, *gck.Platform) (gck.Account, error)
}

func (k Signer) Owner(ctx context.Context, p *gck.Platform) (gck.Account, error) {
	return Account(ctx, p, k.S)
}

// ContractPrompt must display the whole immutable review and obtain fresh consent.
type ContractPrompt func(context.Context, string) error

// SignContract requires a trusted active gateway snapshot for Write and nil for Publish.
// Callers must serialize edits with signing. No approval is cached.
func SignContract(ctx context.Context, ad gck.Adapter, a gck.Account, t *gck.Tx, c *gck.Contract, k ContractSigner, prompt ContractPrompt) (gck.Signed, error) {
	if err := ctx.Err(); err != nil {
		return gck.Signed{}, err
	}
	if t == nil || prompt == nil || k == nil || ad.P == nil {
		return gck.Signed{}, walletkit.ErrUnauthorized
	}
	owner, err := k.Owner(ctx, ad.P)
	if err != nil || owner.Address != a.Address || !bytes.Equal(owner.Key, a.Key) {
		return gck.Signed{}, walletkit.ErrUnauthorized
	}
	review, envelope, err := ad.Review(a, *t, c)
	if err != nil {
		return gck.Signed{}, err
	}
	if err = prompt(ctx, review); err != nil {
		return gck.Signed{}, err
	}
	current, b, err := ad.Review(a, *t, c)
	if err != nil || current != review || !bytes.Equal(b, envelope) {
		return gck.Signed{}, walletkit.ErrUnauthorized
	}
	if err = ctx.Err(); err != nil {
		return gck.Signed{}, err
	}
	sig, err := k.Sign(ctx, envelope)
	if err != nil {
		return gck.Signed{}, err
	}
	if err = ctx.Err(); err != nil {
		return gck.Signed{}, err
	}
	return ad.Seal(a, *t, sig)
}
