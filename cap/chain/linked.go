package chain

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// ReferenceChecker verifies an exact dependency before using or restoring
// a linked branch. A missing proof wraps ErrDependency.
type ReferenceChecker interface {
	CheckReference(context.Context, BranchReference) error
}

// BranchReference names an exact dependency. Height is relative to the
// referenced ledger's genesis, even when the two activations differ.
type BranchReference struct {
	Shard, Height uint64
	ID            core.ID
}

type LinkedProtocol interface {
	BranchShard() uint64
	BranchReferences(core.Block) ([]BranchReference, error)
}

type Rewind struct {
	Shard       uint64
	Old, Target core.ID
}

// PublishStored applies a previously verified candidate only after the group
// has checked every newly attached block against the projected neighbor heads.
type PublishStored func(BranchChange, func([]Rewind) error) error

// LinkedLedger is lent only to the coordinator. A rewind may only remove
// an unfinalized suffix. CheckRewind performs the same checks without writing.
type LinkedLedger interface {
	core.LedgerBound
	core.ChainStore
	AncestorIndex
	LinkedProtocol
	CheckRewind(context.Context, Rewind) error
	Rewind(context.Context, Rewind) error
	SideIDs(context.Context) ([]core.ID, error)
	Reconsider(context.Context, core.ID, PublishStored) error
	PendingRewinds(context.Context) ([]Rewind, error)
	ClearRewinds(context.Context) error
}

// BranchGroup serializes imports and pruning. Publish calls write exactly
// once on acceptance; write commits the source head and intent atomically.
type BranchGroup interface {
	RecoveryContext(context.Context) context.Context
	CheckPreferredSide(context.Context, uint64, core.Block) error
	Join(context.Context, LinkedLedger) (func(), error)
	BeginWrite() (func(), error)
	BeginRead(context.Context) (func(), error)
	Publish(context.Context, uint64, BranchChange, func([]Rewind) error) error
}

// HeadCheckScheduler lets a BranchGroup coordinate validation of recovered
// decision heads after all members have verified their local certificates.
// It is carried by RecoveryContext so wrappers need only forward BranchGroup.
type HeadCheckScheduler interface {
	DeferHeadCheck(context.Context, func(context.Context) error) error
}

type headCheckKey struct{}

// WithHeadCheckScheduler binds the scheduler for a single recovery round.
func WithHeadCheckScheduler(ctx context.Context, group HeadCheckScheduler) context.Context {
	return context.WithValue(ctx, headCheckKey{}, group)
}

// HeadCheckSchedulerFrom returns nil for groups that validate immediately.
func HeadCheckSchedulerFrom(ctx context.Context) HeadCheckScheduler {
	group, _ := ctx.Value(headCheckKey{}).(HeadCheckScheduler)
	return group
}
