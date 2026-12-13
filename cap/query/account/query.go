// Package account defines optional active-model query contracts.
package account

import (
	"context"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

type AccountState struct{ Balance, Nonce uint64 }

type AccountReader interface {
	ReadAccount(context.Context, core.StateReader, assetcap.Address) (AccountState, error)
}
