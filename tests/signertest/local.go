// Package signertest builds signers for deterministic test fixtures.
package signertest

import (
	"crypto/ed25519"

	"github.com/lengzhao/WalletKit/signer/raw"
)

// Local panics if a test fixture contains an invalid key.
func Local(key ed25519.PrivateKey) raw.Key {
	s, err := raw.Local(key)
	if err != nil {
		panic(err)
	}
	return s
}
