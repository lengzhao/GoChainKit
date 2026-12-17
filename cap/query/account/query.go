// Package account defines optional active-model query contracts.
package account

import (
	"context"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

type AccountState struct {
	Balance assetcap.Amount
	Nonce   uint64
}

type AccountReader interface {
	ReadAccount(context.Context, core.StateReader, assetcap.Address) (AccountState, error)
}

// CallResult is the minimal result a shard keeps for one consumed
// cross-chain contract call, stored under the message ID.
type CallResult struct {
	Status  string `json:"status"`  // success, failed or outOfGas
	GasUsed uint64 `json:"gasUsed"` // of the call's own budget
	Origin  uint64 `json:"origin"`  // source shard
	Slot    uint64 `json:"slot"`    // global slot of the consuming block
}

// CallReader reads consumed cross-chain calls by message ID.
type CallReader interface {
	ReadCallResult(context.Context, core.StateReader, [32]byte) (CallResult, bool, error)
}
