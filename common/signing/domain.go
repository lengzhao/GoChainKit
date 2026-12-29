// Package signing binds WalletKit requests to keys selected by GoChainKit.
package signing

import (
	"bytes"
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/capability"
	cap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
	"github.com/lengzhao/WalletKit/signer/domain"
)

type VerifyFunc func(context.Context, cap.PublicKey, cap.Domain, []byte, []byte) error

func (f VerifyFunc) Verify(ctx context.Context, k cap.PublicKey, d cap.Domain, p, s []byte) error {
	return f(ctx, k, d, p, s)
}

// Member checks the selected member before asking the device to sign.
func Member(ctx context.Context, s cap.Signer, v cap.Verifier, k cap.PublicKey, d cap.Domain, p []byte) ([]byte, error) {
	if capability.IsNil(s) || capability.IsNil(v) {
		return nil, errors.New("member signer and verifier required")
	}
	expected := bytes.Clone(k.Bytes)
	_, proof, err := domain.Sign(ctx, s, v, d, k.Algorithm, func(pub []byte) ([]byte, error) {
		if !bytes.Equal(pub, expected) {
			return nil, errors.New("signer does not match selected member")
		}
		return bytes.Clone(p), nil
	})
	return proof, err
}

// Compatible preserves older callers that supply only a signer. Custom suites
// without a local verifier still require independent protocol verification.
func Compatible(ctx context.Context, s cap.Signer, k cap.PublicKey, d cap.Domain, p []byte) ([]byte, error) {
	if capability.IsNil(s) || k.Algorithm == "" {
		return nil, errors.New("member signer and algorithm required")
	}
	if k.Algorithm == suite.Algorithm {
		return Member(ctx, s, suite.Verifier[core.ID]{}, k, d, p)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pub, err := s.PublicKey(ctx)
	if err != nil {
		return nil, err
	}
	if pub.Algorithm != k.Algorithm || len(k.Bytes) == 0 || !bytes.Equal(pub.Bytes, k.Bytes) {
		return nil, errors.New("signer does not match selected member")
	}
	proof, err := s.Sign(ctx, d, bytes.Clone(p))
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return bytes.Clone(proof), nil
}
