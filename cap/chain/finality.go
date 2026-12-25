package chain

import (
	"context"

	"github.com/lengzhao/GoChainKit/core"
)

// Point is a ledger height and the exact block there.
type Point struct {
	Height uint64
	ID     core.ID
}

// Decision advances an independent finality cursor. Proof is opaque to storage.
type Decision struct {
	From, To Point
	Proof    []byte
}

// DecisionVerifier is bound by the protocol. Recovery re-verifies the proof
// chain from genesis. Publication additionally checks the executed segment.
type DecisionVerifier interface {
	VerifyDecision(context.Context, core.Block, Decision) error
	VerifySegment(context.Context, core.LedgerReader, Decision) error
}

type DecisionLedger interface {
	// Until acknowledged, retrying the same decision returns the pool delta
	// even after a crash. Neither retry nor acknowledgement moves the head.
	PublishDecision(context.Context, Decision) (BranchChange, error)
	AcknowledgeDecision(context.Context, Point) error
}

// CandidateVerifier checks a branch without admitting it to fork choice.
type CandidateVerifier interface {
	VerifyCandidate(context.Context, Point, []core.Block) error

	CheckCandidateSpace(context.Context, int) error
}

// DecisionPreparer stages a decided branch under local admission limits.
type DecisionPreparer interface {
	PrepareDecision(context.Context, Decision, []core.Block) error
}

// DecisionArchive reads installed decisions by checkpoint height.
type DecisionArchive interface {
	DecisionAt(context.Context, uint64) (Decision, error)
}
