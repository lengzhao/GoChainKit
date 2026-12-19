package shard

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// NeighborCandidate answers a height query: block IDs the provider has at Height (its
// canonical one first, none above its head) and its head. It only guides
// discovery.
type NeighborCandidate struct {
	Height     uint64
	IDs        []core.ID
	Head       core.ID
	HeadHeight uint64
	Finalized  uint64
}

// LocalChain serves data from a fully executed shard in this process.
type LocalChain interface {
	LocalCandidate(context.Context, uint64) (NeighborCandidate, error)
	Block(context.Context, core.ID) ([]byte, error)
	Outbox(context.Context, core.ID, uint64) ([][]byte, error)
	CheckDraft(context.Context, NeighborHeader, uint64) error
	ExecutedOutput(context.Context, NeighborHeader, uint64) ([][]byte, bool, error)
}

// NeighborHub resolves local chains lazily, avoiding cycles between protocols.
// Register returns an idempotent release for this registration only.
type NeighborHub interface {
	Register(uint64, LocalChain) (release func(), err error)
	Lookup(uint64) (LocalChain, error)
}
