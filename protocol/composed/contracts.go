// Package composed implements one optional envelope family assembled from a
// transaction/state engine and independent consensus and chain-choice rules.
package composed

import (
	"context"
	"github.com/lengzhao/GoChainKit/core"
	"math/big"
)

type Header struct {
	Version                                   uint32
	Binding                                   []byte
	Parent                                    []byte
	Height                                    uint64
	Timestamp                                 int64
	TransactionsRoot, StateRoot, ReceiptsRoot []byte
	Producer                                  []byte
	Consensus                                 []byte
	// Finality is owned by a FinalityChoice: an encoded, header-derivable
	// justification/finality state plus an optional certificate for Parent.
	// It stays empty under choices without finality, keeping their IDs stable.
	Finality []byte `json:",omitempty"`
	// Outbox is the Merkle root of the cross-shard messages emitted by this
	// block (cap/shard), derived from its receipts. Empty without messages,
	// keeping IDs of unsharded chains stable. Under a shard layout it commits
	// every neighbor bucket, empty ones included (shard.Layout.OutboxRoot).
	Outbox []byte `json:",omitempty"`
	// Links are the neighbor links under a shard layout, always three in
	// parent, left, right order (cap/shard). A nil entry is a direction without
	// a neighbor at this slot; Ref is empty before the reference period; Out
	// commits the complete list sent that way, empty lists included.
	Links []*Link `json:",omitempty"`
	// View and Timeout belong to rules implementing ViewRule (consensus.md
	// §2): the view number and an encoded timeout certificate authorizing a
	// fill block. They stay zero under other rules, keeping IDs stable.
	View    uint64 `json:",omitempty"`
	Timeout []byte `json:",omitempty"`
}

// Link is one direction of a block under a shard layout.
type Link struct {
	Ref []byte `json:",omitempty"`
	Out []byte
}

type Envelope struct {
	Header       Header
	Transactions [][]byte
	References   [][]byte `json:",omitempty"`
	Proof        []byte
}

// Rules bind their complete semantic configuration into ID. Draft does not
// produce a consensus proof. Draft must be deterministic from its parent and
// next header: no local signer, producer substitution or fresh clock reads may
// change its output, because execution views reconstruct it during replay.
// Validate(false) checks a proposal; Validate(true)
// additionally checks its proof. History only contains already stored ancestors.
// The builder validates a proposal after Finalize binds execution commitments.
// A sealing runtime must validate the sealed block again before import; storage
// performs full validation and must not accept an unsealed proposal. Validation
// is read-only. Future state-aware capabilities must bind inputs to the execution
// parent and apply identically to production and replay.
type Rule interface {
	ID() string
	Genesis(Header) ([]byte, error)
	Draft(context.Context, Envelope, Header) ([]byte, error)
	Validate(context.Context, core.ChainStore, Envelope, Envelope, bool) error
}

// Choice owns score encoding and comparison. Generic callers must not interpret
// or lexicographically sort score bytes; Prefer is the comparison entry point.
// A work-based implementation may derive its own score from WorkRule.Work.
type Choice interface {
	ID() string
	Score(context.Context, core.ChainStore, Envelope, []byte) ([]byte, error)
	Prefer(context.Context, core.ChainStore, Envelope, Envelope, []byte, []byte) (bool, error)
	Finalized(context.Context, core.ChainStore, Envelope) (core.ID, error)
}

// HeadChooser is an optional Choice selecting the head from all candidate
// tips (cap/chain.HeadChooser); ok=false defers to Prefer.
type HeadChooser interface {
	ChoosesHead() bool
	ChooseHead(ctx context.Context, h core.ChainStore, tips []Envelope) (core.ID, bool, error)
}

// FinalityChoice is an optional Choice whose justification and finality are
// committed in Header.Finality, so that Score and Finalized stay pure functions
// of headers. Certificate returns the bytes a proposer places in the next
// header (local, may vary between proposers); ValidateFinality checks them
// against the parent header only and must reject anything else.
type FinalityChoice interface {
	Choice
	Certificate(ctx context.Context, parent Envelope) ([]byte, error)
	ValidateFinality(ctx context.Context, parent, b Envelope) error
}

// ViewRule is an optional Rule owning Header.Timestamp, Header.View and
// Header.Timeout (consensus.md §2–§3); any other rule requires View and
// Timeout empty so the fields never carry unchecked bytes. Position fills the
// three fields of the next header on parent: the timestamp follows from the
// height, View and Timeout from a locally known timeout certificate (local
// like FinalityChoice.Certificate; it may differ between proposers). A header
// with a Timeout is a fill block and carries no transactions: Draft drops
// them. Validate checks the fields like every other header field.
type ViewRule interface {
	Rule
	Position(ctx context.Context, parent Envelope, h *Header) error
}
type SealingRule interface {
	Rule
	Seal(context.Context, Envelope) (Envelope, error)
}
type WorkRule interface {
	SealingRule
	Work(Envelope) (*big.Int, error)
}

// Economics is optional and entirely separate from generic state execution.
// A Rule supplies reward amounts as consensus semantics; Protocol applies them
// through the model's optional cap/asset.Currency capability. Fee burn/distribution
// policies are separate extension concerns, not implicit additions to Reward.
// Enabled distinguishes a no-reward/no-fee chain from a currency-based chain.
// Capability activation is resolved once during protocol construction.
type Economics interface {
	Enabled() bool
	Reward(uint64) (uint64, error)
}

// CandidateRule rejects consensus-invalid scheduling fields before execution.
type CandidateRule interface {
	ValidateCandidate(context.Context, core.ChainStore, Envelope, Envelope) error
}
