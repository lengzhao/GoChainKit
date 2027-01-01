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

// MessageResult is the minimal result a shard keeps for one consumed
// cross-chain contract call, stored under the message ID.
type MessageResult struct {
	Status  string `json:"status"`
	GasUsed uint64 `json:"gasUsed"`
	Output  []byte `json:"output,omitempty"`
}

// MessageLocation is a local, rebuildable pointer into a source receipt.
type MessageLocation struct {
	Derived bool // Tx identifies the parent message for a derived send.
	Block   core.ID
	Tx      core.ID
	Index   uint64
	Seq     uint32
	Origin  uint64
}
type MessageIndexer interface {
	IndexMessages(core.ID, []core.Receipt) (map[[32]byte]MessageLocation, error)
}

// MessageReader reads consumed cross-chain calls by message ID.
type MessageReader interface {
	ReadMessageResult(context.Context, core.StateReader, [32]byte) (MessageResult, bool, error)
}
