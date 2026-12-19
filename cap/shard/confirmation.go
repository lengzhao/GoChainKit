package shard

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// ConfirmationReader tracks the confirmed checkpoint on the exact branch
// ending at head. It reads already validated blocks, never untrusted headers.
type ConfirmationReader func(ctx context.Context, head core.ID) (height uint64, id core.ID, err error)

// ConfirmationProvider allocates independent replay state per consumer.
type ConfirmationProvider interface {
	NewConfirmationReader(core.ChainStore) (ConfirmationReader, error)
}
