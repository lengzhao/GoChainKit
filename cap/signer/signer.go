// Package signer binds WalletKit signing domains to the chain's exact ID type.
package signer

import (
	"github.com/lengzhao/GoChainKit/core"
	wk "github.com/lengzhao/WalletKit/cap/signer"
)

type PublicKey = wk.PublicKey
type Domain = wk.Domain[core.ID]
type Signer = wk.Signer[core.ID]
type Verifier = wk.Verifier[core.ID]
type KeyValidator = wk.KeyValidator
