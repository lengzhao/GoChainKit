package signing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/capability"
	wk "github.com/lengzhao/WalletKit"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
)

// Raw binds a trusted public key to a WalletKit signer for protocols that
// already frame their own messages. It must never add a second domain prefix.
type Raw struct {
	PublicKey ed25519.PublicKey
	Signer    wk.Signer[[]byte]
}

type local func([]byte) ([]byte, error)

func (l local) Sign(ctx context.Context, p []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return l(p)
}

// Local borrows the private key for the lifetime of the returned signer.
func Local(key ed25519.PrivateKey) (Raw, error) {
	pub, err := suite.PublicKey(key)
	if err != nil {
		return Raw{}, err
	}
	sign := local(func(p []byte) ([]byte, error) {
		// A borrowed key may have been cleared since the signer was opened.
		if _, err := suite.PublicKey(key); err != nil {
			return nil, err
		}
		return ed25519.Sign(key, p), nil
	})
	return Raw{pub.Bytes, sign}, nil
}

type framed struct{}

func (framed) SigningBytes(a wk.Account[ed25519.PublicKey], p []byte) ([]byte, error) {
	if a.ChainID == "" || len(a.Key) != ed25519.PublicKeySize {
		return nil, errors.New("invalid signing account")
	}
	return p, nil
}
func (framed) Verify(a wk.Account[ed25519.PublicKey], p, s []byte) error {
	if !ed25519.Verify(a.Key, p, s) {
		return errors.New("invalid Ed25519 signature")
	}
	return nil
}

// Sign verifies the exact framed bytes against the expected public key.
func (r Raw) Sign(ctx context.Context, chain string, p []byte) ([]byte, error) {
	if capability.IsNil(r.Signer) {
		return nil, errors.New("missing signer")
	}
	a := wk.Account[ed25519.PublicKey]{ChainID: chain, Key: bytes.Clone(r.PublicKey)}
	sig, err := wk.Sign(ctx, framed{}, a, p, r.Signer)
	if err != nil {
		return nil, err
	}
	return bytes.Clone(sig), nil
}
