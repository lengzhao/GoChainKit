package chain

import (
	"context"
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

// BranchChange describes a canonical switch. Detached is old tip first; Attached
// is ancestor first. Neither includes the common ancestor. Selection and tie behavior belong to BranchPolicy.
type BranchChange struct {
	OldHead, NewHead   core.ID
	Detached, Attached []core.Block
}
type BranchLedger interface {
	core.Ledger
	Import(context.Context, core.ID, core.Block, core.ExecutionResult) (BranchChange, error)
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
