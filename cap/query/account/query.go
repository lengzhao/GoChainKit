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

// TransferRole is what one shard did with a cross-shard message.
type TransferRole uint8

const (
	// TransferSent: the shard executed the user transaction and debited it.
	TransferSent TransferRole = 1
	// TransferForwarded: passed on unchanged, balances untouched, no fee.
	TransferForwarded TransferRole = 2
	// TransferCredited: the shard is the destination and credited it.
	TransferCredited TransferRole = 3
)

func (r TransferRole) String() string {
	switch r {
	case TransferSent:
		return "sent"
	case TransferForwarded:
		return "forwarded"
	case TransferCredited:
		return "credited"
	}
	return "unknown"
}

// TransferRecord is one shard's record of a cross-shard message.
type TransferRecord struct {
	Role    TransferRole
	Dst     uint32 // final destination shard
	NextHop uint32 // shard the message went to next; the destination has 0
	Slot    uint64 // global slot of the block that processed it
	Height  uint64 // that block's height on this chain
	Amount  uint64
}

// TransferReader reads the per-hop record of message (origin, originTx);
// false when the chain has not processed it on the state's branch.
type TransferReader interface {
	ReadTransfer(ctx context.Context, s core.StateReader, origin uint32, originTx [32]byte) (TransferRecord, bool, error)
}
