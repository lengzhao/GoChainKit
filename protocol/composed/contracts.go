// Package composed implements one optional envelope family assembled from a
// transaction/state engine and independent consensus and chain-choice rules.
package composed

import (
	"context"
	"math/big"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	"github.com/lengzhao/GoChainKit/core"
)

// BlockType selects the header and body format independently of its version.
type BlockType uint8

const (
	GenericBlockType     BlockType = 0
	ShardBlockType       BlockType = 1
	GenericHeaderVersion           = 1
)

type Header struct {
	Type                                      BlockType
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

	// NeighborRefs are parent, left, right. Zero until the reference period.
	NeighborRefs NeighborRefs `json:"-" cbor:"-"`
	// View and Timeout belong to rules implementing ViewRule (consensus.md
	// §2): the view number and an encoded timeout certificate authorizing a
	// fill block. They stay zero under other rules, keeping IDs stable.
	View    uint64 `json:",omitempty"`
	Timeout []byte `json:",omitempty"`
}

type NeighborRefs [3][32]byte

type Envelope struct {
	Header       Header
	Transactions [][]byte
	References   [][]byte `json:",omitempty"`
	Proof        []byte
}

// Rule validates a finalized proposal (sealed=false) or a sealed block.
// ID commits to all semantic parameters. Validate must be read-only, check
// any auxiliary Proof (reject unexpected bytes), and use only stored ancestors.
// A wrapper may pass a child its own Proof without changing Envelope.ID.
// Header fields, including Consensus, always contribute to the real block ID.
type Rule interface {
	ID() string
	Validate(ctx context.Context, history core.ChainStore, parent, block Envelope, sealed bool) error
}

// HeaderRule additionally owns Header.Consensus. Without it the protocol
// requires an empty field. Draft is replayed to reconstruct the execution
// view, so it must not read a fresh clock, local identity or mutable proof.
// The outer rule owns the wire format when multiple checks share one header.
type HeaderRule interface {
	Rule
	Genesis(Header) ([]byte, error)
	Draft(context.Context, Envelope, Header) ([]byte, error)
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
	Reward(uint64) (assetcap.Amount, error)
}

// CandidateRule rejects consensus-invalid scheduling fields before execution.
type CandidateRule interface {
	ValidateCandidate(context.Context, core.ChainStore, Envelope, Envelope) error
}
