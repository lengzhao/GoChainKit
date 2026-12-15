package chain

import (
	"context"
	"errors"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
)

// BranchProtocol is the optional single-parent branch capability. General
// Protocols and Blocks remain free to describe other ancestry topologies.
type BranchProtocol interface {
	core.LedgerProtocol
	Parent(core.Block) (core.ID, error)
}

// BranchPolicy supplies deterministic chain ranking and finality. Scores are
// opaque caller-owned bytes; storage never interprets them. Genesis has a nil
// parent score. PolicyID must bind rule version and all semantic configuration.
// Callbacks receive read-only committed history, outside storage transactions.
// Finalized must return an ancestor of b (or empty for no finality). The store
// independently enforces monotonic finality across canonical switches.
type BranchPolicy interface {
	core.ProtocolBound
	PolicyID() string
	Score(context.Context, core.ChainStore, core.Block, []byte) ([]byte, error)
	Prefer(context.Context, core.ChainStore, core.Block, core.Block, []byte, []byte) (bool, error)
	Finalized(context.Context, core.ChainStore, core.Block) (core.ID, error)
}

// HeadChooser is an optional BranchPolicy that picks the canonical head from
// the whole candidate set (every stored leaf plus the block being imported)
// instead of comparing the head with the new block only. The choice must be a
// deterministic function of the set, so that stores holding the same blocks
// select the same head whatever the import order. ok=false leaves the
// pairwise Prefer decision in place. Callbacks get read-only history in
// which the imported block is already visible.
type HeadChooser interface {
	// ChoosesHead reports whether ChooseHead is in effect; when false the
	// store keeps the pairwise path and never lists candidates.
	ChoosesHead() bool
	ChooseHead(ctx context.Context, h core.ChainStore, tips []core.Block) (id core.ID, ok bool, e error)
}

// BranchChange describes a canonical switch. Detached is old tip first; Attached
// is ancestor first. Neither includes the common ancestor. Selection and tie behavior belong to BranchPolicy.
type BranchChange struct {
	OldHead, NewHead   core.ID
	Detached, Attached []core.Block
}

// ErrDependency marks a block check that failed only because external data
// the block depends on is not confirmed locally (yet, or any more), such as
// a sharded block's neighbor reference. It never means corrupt records:
// ledger recovery accepts a stored head failing with it, and the protocol's
// dependency rollback (Rewinder) resolves it.
var ErrDependency = errors.New("block dependency not confirmed")

// ErrBelowFinality is returned by a Rewinder asked to drop a finalized block.
var ErrBelowFinality = errors.New("rewind below the finalized block")

// Rewinder is an optional BranchLedger capability for dependency
// invalidation (docs/sharding/consensus.md §6.2): a block whose external
// dependencies were replaced is invalid although it was valid when stored.
// Rewind makes to, an ancestor of the head or the head itself, the head and
// deletes every stored block descending from it, atomically; the caller has
// proven the first of them invalid. Fork choice therefore cannot return to
// them, also after a restart, and a re-delivered copy is validated again.
// The returned change lists the detached blocks (old tip first) so their
// transactions can return to the pool. Rewinding below the finalized block
// fails with ErrBelowFinality.
type Rewinder interface {
	Rewind(ctx context.Context, to core.ID) (BranchChange, error)
}

type BranchLedger interface {
	core.Ledger
	Import(context.Context, core.ID, core.Block, core.ExecutionResult) (BranchChange, error)
}

// ErrNoHeightIndex is returned by an AncestorIndex whose ledger keeps no
// canonical height index (a linear ledger); callers fall back to walking
// parent links.
var ErrNoHeightIndex = errors.New("ledger has no height index")

// AncestorIndex is an optional BranchLedger capability answering ancestry by
// ledger height: the distance from genesis in parent links (genesis is 0),
// which may differ from a protocol's own height field by a constant offset.
// Answers depend only on the given block, never on the current head; an
// implementation backed by a canonical height index may use it only for the
// part of the ancestry that is canonical in the same consistent read, so a
// canonical anchor costs O(1) reads and a side anchor O(its distance to the
// canonical chain).
type AncestorIndex interface {
	// LedgerHeight returns the ledger height of a stored block; ErrNotFound
	// if the block is unknown.
	LedgerHeight(ctx context.Context, id core.ID) (uint64, error)
	// AncestorAt returns the ancestor of anchor at ledger height h (anchor
	// itself at its own height); ErrNotFound if anchor is unknown or h is
	// above it.
	AncestorAt(ctx context.Context, anchor core.ID, h uint64) (core.ID, error)
}

// SideBranchPruning is a promise by the protocol and the branch policy that
// their future callbacks do not require records from side branches which
// diverged before finality and lie wholly outside the retention window. The
// protocol also promises that all references from its retained block, result,
// transaction and receipt records to other block records are Parent links;
// protocols with uncle, proof, or other cross-branch references must not opt in.
// Storage removes such branches only if both components make this promise.
// It never authorizes deletion from a shared transaction archive. The same
// promise covers branches that side-branch admission can no longer extend
// because they forked deeper than its reorg window; storage evicts those only
// under this promise.
type SideBranchPruning interface{ AllowsSideBranchPruning() bool }

// SideBranchAdmission is an optional BranchLedger capability bounding stored
// non-canonical blocks. AdmitBranch checks, before any body fetch or execution,
// whether a block whose parent is parent would be admitted at the current head.
// It performs no writes. Import re-applies the same rules atomically, so the
// pre-check is an optimization, never the only enforcement. Admission is local
// storage policy: it never changes block validity or the BranchPolicy.
type SideBranchAdmission interface {
	AdmitBranch(ctx context.Context, parent core.ID, b core.Block) error
}

// Side-branch rejection reasons; the set is closed so metric labels stay bounded.
const (
	SideForkDepth  = observe.RejectForkDepth
	SideWeakBranch = observe.RejectWeakBranch
	SideLimit      = observe.RejectSideLimit
	SidePeerQuota  = observe.RejectPeerQuota
)

// SideBranchError rejects a valid block by local side-branch admission policy.
// Reason is one of the Side* constants.
type SideBranchError struct{ Reason string }

func (e *SideBranchError) Error() string { return "side branch rejected: " + e.Reason }
