package consensus

import (
	"context"
	"github.com/lengzhao/GoChainKit/core"
	"math/big"
)

// WorkReader reports independently verifiable block work, e.g. for metrics.
type WorkReader interface {
	Work(core.Block) (*big.Int, error)
}

// WorkProtocol adds parent linkage and independently verifiable proof-of-work.
// Work returns an owned positive integer for valid non-genesis blocks. Genesis
// may have zero work. Seal returns an immutable mined block and honors cancellation.
type WorkProtocol interface {
	core.Protocol
	Parent(core.Block) (core.ID, error)
	WorkReader
	BlockSealer
}

// ProposalValidator checks an execution-bound finalized proposal before consensus
// sealing. Storage always calls ValidateBlock and must reject unsealed proposals.
// Protocols without this optional capability retain finalized-block validation.
type ProposalValidator interface {
	ValidateProposal(context.Context, core.ChainStore, core.Block, core.Block, core.ExecutionResult) error
}

// SealValidator checks a sealed block's execution- and body-independent consensus
// evidence (header linkage, proof-of-work, authority signature, timestamp bounds)
// against its stored parent. Importers call it before fetching bodies or
// executing transactions so an unauthenticated peer cannot make the node do
// that work for a block whose seal is invalid. It is a pre-filter only:
// ValidateBlock remains mandatory after execution. It performs no writes, may
// read history through chain, and is safe for concurrent use.
type SealValidator interface {
	ValidateSeal(ctx context.Context, chain core.ChainStore, parent, b core.Block) error
}

// BlockSealer performs consensus proof production after execution finalization.
type BlockSealer interface {
	Seal(context.Context, core.Block) (core.Block, error)
}

// SealGuard checks the proposal's parent and dependencies immediately
// before signing. Release before import, which must recheck independently.
type SealGuard interface {
	BeginSeal(context.Context, *core.LedgerIdentity, core.ID, core.Block) (func(), error)
}
