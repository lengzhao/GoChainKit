// Package ed25519 exposes WalletKit's gck-domain-v1 implementation.
package ed25519

import (
	cap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	wk "github.com/lengzhao/WalletKit/keystore/ed25519"
)

const Algorithm = wk.Algorithm

type Verifier = wk.Verifier[core.ID]
type Key = wk.Key[core.ID]

func PublicKey(k []byte) (cap.PublicKey, error)             { return wk.PublicKey(k) }
func Sign(k []byte, d cap.Domain, p []byte) ([]byte, error) { return wk.Sign(k, d, p) }
