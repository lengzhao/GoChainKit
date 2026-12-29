// Package keystore binds the WalletKit key provider to GoChainKit domains.
package keystore

import (
	"github.com/lengzhao/GoChainKit/core"
	wk "github.com/lengzhao/WalletKit/keystore/signer"
)

type Config = wk.Config
type Deps = wk.Deps
type Signer = wk.Signer[core.ID]

func New(c Config, d Deps) (*Signer, error) { return wk.New[core.ID](c, d) }
