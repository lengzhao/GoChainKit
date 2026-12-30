package passkey

import (
	"context"

	gck "github.com/lengzhao/GoChainKit/wallet/account"
	"github.com/lengzhao/GoChainKit/wallet/account/keystore"
	walletkit "github.com/lengzhao/WalletKit"
	"github.com/lengzhao/WalletKit/passkey"
)

// ContractIntent requires a snapshot for writes and nil for publication.
func ContractIntent(ad gck.Adapter, a gck.Account, t gck.Tx, c *gck.Contract) (passkey.Intent, error) {
	review, b, err := ad.Review(a, t, c)
	if err != nil {
		return passkey.Intent{}, err
	}
	return passkey.Intent{ChainID: a.ChainID, Account: a.Address, Summary: review, Payload: b}, nil
}

type authorized struct {
	keystore.Signer
	auth *passkey.Authorization
}

func (k authorized) Sign(ctx context.Context, b []byte) ([]byte, error) {
	return passkey.Guard[[]byte](k.Signer, k.auth).Sign(ctx, b)
}

// SignReviewed signs a contract only with an ordinary, single-use approval.
func SignReviewed(ctx context.Context, ad gck.Adapter, a gck.Account, t gck.Tx, c *gck.Contract, k keystore.Signer, auth *passkey.Authorization) (gck.Signed, error) {
	if auth == nil || auth.SPC {
		return gck.Signed{}, walletkit.ErrUnauthorized
	}
	return keystore.SignContract(ctx, ad, a, &t, c, authorized{k, auth}, func(context.Context, string) error {
		// The ceremony already displayed the review. Guard consumes the grant only
		// after the account matches and the envelope has been reconstructed.
		if auth.ChainID != a.ChainID || auth.Account != a.Address {
			return walletkit.ErrUnauthorized
		}
		return nil
	})
}
