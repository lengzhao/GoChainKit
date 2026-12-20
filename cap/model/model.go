// Package model defines transaction/state semantics independently of consensus.
// Models need not have accounts, balances, nonces, spendable outputs or staking.
package model

import (
	"context"
	"github.com/lengzhao/GoChainKit/core"
)

// Effect carries model-defined output for optional adapters. Generic execution
// never interprets its schema as a balance, fee, stake or consensus vote.
type Effect struct {
	Kind string
	Data []byte
}
type Transition struct {
	Writes   map[string][]byte
	Deletes  []string
	Receipts []core.Receipt
	Effects  []Effect
}

// Engine executes one complete ordered block batch, including empty batches.
// Calling Execute repeatedly on fragments is not equivalent: block-scoped
// inputs and limits may be consumed once. Independent models may each run
// once on their ordered subsequence with isolated state and merged receipts.
// Engine returns isolated transaction changes. Model identity/configuration must
// be included in the composed protocol's genesis binding by the assembler.
type Engine interface {
	core.TransactionProtocol
	Genesis(context.Context) (map[string][]byte, error)
	Execute(context.Context, core.StateReader, []core.Transaction) (Transition, error)
}

// ChainBinder receives the final chain identity after genesis is computed,
// before any transactions are decoded. Wrappers must propagate it to every
// child that binds signatures to this chain, failing construction on error.
type ChainBinder interface{ BindChain(core.ID) error }

// Factory constructs a fresh immutable engine for a protocol's network. The
// protocol owns the network setting; reusable model configuration does not.
// Calls must be safe concurrently and must not mutate earlier engines.
type Factory func(network string) (Engine, error)

// BlockHashContext exposes only the preceding 256 ancestors of the candidate.
// Current/future/older heights return an empty ID; history faults remain errors.
type BlockHashContext interface {
	BlockHash(context.Context, uint64) (core.ID, error)
}

// MedianTimeContext returns the median timestamp of up to 11 blocks ending at
// the execution parent, independently of candidate time and local wall clocks.
type MedianTimeContext interface {
	MedianTimePast(context.Context) (int64, error)
}

// QueryContextProvider constructs read-only execution context at a stored block,
// using that block's height/time rather than the next proposal's environment.
type QueryContextProvider interface {
	QueryContext(context.Context, BlockHistory, core.ID) (ExecutionContext, error)
}

// ExecutionContext exposes block/history context without prescribing height,
// balance, validator, fee or parent topology fields on every model. Parent is
// the execution baseline; additional ancestry remains protocol-defined.
// Applications may supply additional typed capabilities on the concrete value.
// BlockHistory excludes canonical transaction/receipt indices, which are not
// stable execution inputs when replaying a side branch. Implementations scope
// blocks to the execution baseline's deterministic ancestry.
type BlockHistory interface {
	core.ProtocolBound
	Head(context.Context) (core.ID, error)
	core.BlockReader
}

type ExecutionContext interface {
	Parent() core.Block
	Candidate() core.Block
	History() BlockHistory
}

// ContextualEngine is optional for time locks, maturity or historical rules.
// Generic assemblers preserve Engine compatibility and use this when available.
type ContextualEngine interface {
	Engine
	ExecuteInContext(context.Context, core.StateReader, []core.Transaction, ExecutionContext) (Transition, error)
}

// ContextRequirement lets an engine keep its context-free configuration without
// adding history reads when none of its selected rules require them.
type ContextRequirement interface{ RequiresExecutionContext() bool }

// Contextual selects the execution entry point for a block and for admission.
// A parent supplying mandatory inputs (e.g. shard messages) must set forced.
// A wrapper can use this same decision for each child without knowing its type.
func Contextual(engine Engine, forced bool) (ContextualEngine, bool) {
	contextual, ok := engine.(ContextualEngine)
	if !ok {
		return nil, false
	}
	if requirement, optional := engine.(ContextRequirement); optional && !forced && !requirement.RequiresExecutionContext() {
		return nil, false
	}
	return contextual, true
}

// HeightContext optionally exposes the execution candidate's protocol height.
// Height is not required by every model or protocol family.
type HeightContext interface{ Height() uint64 }

// BlockHeights is an optional protocol query capability for height-based models.
type BlockHeights interface {
	core.BlockDecoder
	BlockHeight(core.Block) (uint64, error)
}

// TimestampContext optionally exposes the candidate's agreed timestamp, not a
// fresh local clock reading. Units and validity belong to the protocol family.
type TimestampContext interface{ Timestamp() int64 }

// StateCommitmentContext computes commitments using the active protocol's
// deterministic state encoding. It must not mutate the supplied state.
type StateCommitmentContext interface {
	CommitState(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (core.Commitment, error)
}

// Provider optionally exposes the active execution engine to model-specific adapters.
// Generic execution and transports do not require this capability.
type Provider interface {
	core.ProtocolBound
	ExecutionModel() Engine
}

// Admitter optionally classifies one transaction for pool admission against
// head state, cheaper than execution. execution describes the next block on top
// of head and is nil for engines that execute without context. Permanent
// invalidity returns an error matching core.ErrInvalidTransaction. Composed
// protocols trial-execute the single transaction when an engine lacks this.
type Admitter interface {
	CheckAdmission(ctx context.Context, state core.StateReader, t core.Transaction, execution ExecutionContext) (core.Admission, error)
}
