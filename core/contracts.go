// Package core defines format-independent blockchain plugin core.
package core

import (
	"context"
	"errors"
	"fmt"
)

// ID is an opaque immutable byte string, not necessarily a 32-byte hash or hex.
// Protocols must produce stable, nonempty IDs; display encodings are API concerns.
type ID string
type Commitment string
type ProtocolDescriptor struct {
	Name    string
	Version string
	Network string
}

func (d ProtocolDescriptor) Validate() error {
	if d.Name == "" || d.Version == "" || d.Network == "" {
		return fmt.Errorf("protocol name, version and network required")
	}
	return nil
}

type ProtocolBound interface{ Protocol() ProtocolDescriptor }

func RequireCompatible(p ProtocolDescriptor, components ...ProtocolBound) error {
	if err := p.Validate(); err != nil {
		return err
	}
	for _, c := range components {
		if c == nil || c.Protocol() != p {
			return fmt.Errorf("incompatible protocol dependency")
		}
	}
	return nil
}

// Transaction and Block are immutable. No header, signature algorithm, account
// model, ancestry topology or transaction layout is mandated here.
type Transaction interface{ ID() ID }
type Block interface{ ID() ID }

// Receipt carries protocol bytes, aggregated to at most one receipt per tx.
// Protocols may omit receipts or use disjoint keys for block-only records
// excluded from transaction indexes. Returned data is caller-owned.
type Receipt struct {
	TransactionID ID
	Data          []byte
}
type ConfirmedTransaction struct {
	Transaction Transaction
	BlockID     ID
	Index       uint64
}
type ExecutionResult struct {
	Parent  ID
	BlockID ID
	Writes  map[string][]byte
	// Deletes removes keys explicitly. A key may not occur in both Writes and Deletes.
	Deletes   []string
	Receipts  []Receipt
	StateRoot Commitment
}

// TransactionCodec is deterministic and returns caller-owned objects and bytes.
// Decode must reject malformed input and preserve IDs on a canonical round trip.
type TransactionCodec interface {
	EncodeTransaction(Transaction) ([]byte, error)
	DecodeTransaction([]byte) (Transaction, error)
}
type TransactionValidator interface {
	ValidateTransaction(context.Context, Transaction) error
}
type BlockEncoder interface{ EncodeBlock(Block) ([]byte, error) }
type BlockDecoder interface{ DecodeBlock([]byte) (Block, error) }
type BlockCodec interface {
	BlockEncoder
	BlockDecoder
	Transactions(Block) ([]Transaction, error)
}

// TrustedDecoder is an optional codec capability for re-reading records a
// ledger fully validated before persisting them. The trusted decoders perform
// every parsing, canonical-encoding, chain-binding and identity check of
// DecodeBlock and DecodeTransaction, and skip only transaction signature
// verification. They are sound only if the returned ID commits to every byte
// a signature covers (for a block, through its transaction root), so a
// corrupted or substituted record is still rejected by the caller's ID check.
// Transactions of a trusted block, and EncodeTransaction of them, must not
// re-verify signatures either. Only storage uses them, for its own records;
// network, mempool and user input must use the verifying decoders.
type TrustedDecoder interface {
	DecodeTrustedBlock([]byte) (Block, error)
	DecodeTrustedTransaction([]byte) (Transaction, error)
}
type BlockFactory interface {
	GenesisProvider
	ProposalFactory
}

// ProposalFactory builds a candidate on an existing parent, without owning genesis.
type ProposalFactory interface {
	Draft(context.Context, Block, []Transaction) (Block, error)
	Finalize(context.Context, Block, ExecutionResult) (Block, error)
}
type BlockValidator interface {
	ValidateBlock(context.Context, ChainStore, Block, Block, ExecutionResult) error
}

// CandidateValidator checks execution-independent candidate binding before state
// execution. A candidate anchored to a different canonical parent returns
// ErrConflict. Malformed candidates and other protocol violations remain their
// own errors. No execution-result commitment is checked here; ValidateBlock
// remains mandatory after execution and storage still atomically rechecks head.
type CandidateValidator interface {
	ValidateCandidate(context.Context, ChainStore, Block, Block) error
}

// StateCommitter derives the commitment of base after applying one change set.
// A nil base is the empty state. Changes follow ApplyStateChanges: deletions are
// explicit, unique and disjoint from writes; neither base nor inputs are
// mutated. The result must equal the commitment of the full resulting state
// regardless of how base is stored, so an implementation may reuse
// authenticated structure from base (incremental) or scan it (reference). Cost
// should be proportional to the change set for production schemes; the
// reference full-scan form is acceptable only for development chains.
type StateCommitter interface {
	CommitState(ctx context.Context, base StateReader, writes map[string][]byte, deletes []string) (Commitment, error)
}

// Consumer-specific capability sets keep pure codecs reusable without exposing
// unrelated construction, validation or execution services to every component.
type TransactionProtocol interface {
	ProtocolBound
	TransactionCodec
	TransactionValidator
}
type BuilderProtocol interface {
	TransactionProtocol
	ProposalFactory
	BlockValidator
}
type ExecutionProtocol interface {
	ProtocolBound
	StateCommitter
}
type CoordinatorProtocol interface {
	CandidateValidator
	ProtocolBound
	BlockCodec
	BlockValidator
}
type GenesisProvider interface {
	Genesis(context.Context) (Block, map[string][]byte, error)
}
type LedgerProtocol interface {
	ProtocolBound
	TransactionCodec
	BlockCodec
	GenesisProvider
	BlockValidator
	StateCommitter
}

// Protocol owns format and semantics for a chain instance. Draft and Finalize
// never persist. ValidateBlock checks ancestry, commitments and binding, using
// ChainStore to resolve extra references when necessary. Implementers can
// compose these smaller interfaces rather than put every method on one object.
// Execute binds BlockID to the draft; Finalize binds execution commitments, and
// the builder rebinds BlockID to its finalized ID. Optional proposal validation
// allows consensus sealing afterward; storage validates the fully sealed block.
type Protocol interface {
	CandidateValidator
	ProtocolBound
	TransactionCodec
	TransactionValidator
	BlockCodec
	BlockFactory
	BlockValidator
	StateCommitter
}

var (
	ErrReplacement         = errors.New("transaction conflicts with a pending transaction")
	ErrFull                = errors.New("capacity exceeded")
	ErrConflict            = errors.New("parent head conflict")
	ErrAlreadyCommitted    = errors.New("already committed")
	ErrClosed              = errors.New("component closed")
	ErrNotFound            = errors.New("not found")
	ErrInvalidTransaction  = errors.New("invalid transaction")
	ErrCommitUnknown       = errors.New("commit outcome unknown; query head")
	ErrLedgerMismatch      = errors.New("ledger instance mismatch")
	ErrNoProposal          = errors.New("no proposal currently available")
	ErrDeferredTransaction = errors.New("transaction temporarily not executable")
)

type TransactionDisposition uint8

const (
	TransactionRejected TransactionDisposition = iota + 1
	TransactionDeferred
)

// TransactionError identifies the exact candidate and its protocol-defined
// disposition. Unknown/internal executor failures must not use this type.
type TransactionError struct {
	TransactionID ID
	Disposition   TransactionDisposition
	Cause         error
}

func (e *TransactionError) Error() string {
	return fmt.Sprintf("transaction disposition %d: %v", e.Disposition, e.Cause)
}
func (e *TransactionError) Unwrap() error { return e.Cause }
func (e *TransactionError) Is(target error) bool {
	return target == ErrInvalidTransaction && e.Disposition == TransactionRejected || target == ErrDeferredTransaction && e.Disposition == TransactionDeferred
}

// CommittedError reports a completed durable commit followed by maintenance
// failure. Retrying the transaction blindly is incorrect; query BlockID instead.
type CommittedError struct {
	BlockID ID
	Cause   error
}

func (e *CommittedError) Error() string {
	return fmt.Sprintf("block committed; maintenance failed: %v", e.Cause)
}
func (e *CommittedError) Unwrap() error { return e.Cause }

type Lifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

// Node owns the runtime. Run blocks, supervises workers and releases resources;
// normal cancellation is a graceful stop, not an unobserved background failure.
type Node interface{ Run(context.Context) error }

// PoolRemoval lets committers clean up transactions without admitting new ones.
type PoolRemoval interface {
	ProtocolBound
	Remove(context.Context, []ID) error
}

// CandidateReader lists pending transactions without modifying the pool.
type CandidateReader interface {
	ProtocolBound
	Candidates(context.Context) ([]Transaction, error)
}

// PendingPool admits and lists transactions for API and synchronization clients.
type PendingPool interface {
	CandidateReader
	Add(context.Context, Transaction) error
}

// CandidatePool supplies non-destructive candidates and permits eviction.
type CandidatePool interface {
	PoolRemoval
	CandidateReader
}

// Mempool owns encoded/decoded copies, is concurrency-safe and non-destructive
// on Candidates. Selection and byte budgeting belong to TransactionSelector.
type Mempool interface {
	PendingPool
	PoolRemoval
}

// MempoolStats is a point-in-time count of pool contents. Deferred counts
// entries whose latest classification was not executable at head; it is zero
// for pools without stateful admission.
type MempoolStats struct {
	Transactions int
	Deferred     int
	Bytes        int
}

// MempoolInspector is an optional read-only Mempool capability. Stats must not
// run admission checks or otherwise do work proportional to state reads, so
// metrics and probes can call it freely.
type MempoolInspector interface {
	Stats() MempoolStats
}

// ExecutableMempool is an optional Mempool capability for propagation. It
// returns the entries whose latest classification is executable at head, in
// the same order and with the same ownership rules as Candidates. Entries not
// yet reclassified after the head moved keep their previous classification.
// Pools without stateful admission return every entry.
type ExecutableMempool interface {
	Executable(context.Context) ([]Transaction, error)
}

// Admission classifies one transaction against the canonical head state for
// pool admission only; it never changes block validity. Deferred means not
// executable on top of head alone (for example a missing nonce predecessor or
// an unavailable input). Sender optionally groups entries for per-sender quotas
// and is opaque to the pool; empty disables the quota for that entry. Gap is
// the number of missing sequence predecessors for sequenced models, else zero.
type Admission struct {
	// Reason is an optional model-specific explanation for deferred transactions.
	Reason string
	// Blocked prevents a pooled predecessor from making this transaction executable.
	Blocked  bool
	Deferred bool
	Sender   string
	Gap      uint64
}

// AdmissionChecker is an optional protocol capability for stateful admission.
// head is the canonical head block, state its isolated snapshot, and history a
// read view for contextual rules. Permanent invalidity at head returns an error
// matching ErrInvalidTransaction; any other error is a local failure. The check
// must not mutate state and should cost far less than block execution: it reads
// what the transaction touches and computes no state commitment.
type AdmissionChecker interface {
	ProtocolBound
	CheckAdmission(ctx context.Context, history ChainStore, head Block, state StateReader, t Transaction) (Admission, error)
}

type TransactionSelector interface {
	ProtocolBound
	Select(context.Context, []Transaction, int) ([]Transaction, error)
}

// StateReader is an immutable isolated snapshot. Get returns ErrNotFound for an
// absent key; a present empty value is distinct. Scan visits entries whose keys
// start with prefix (nil for all) in ascending byte order, passing caller-owned
// copies; an error from the callback stops the scan and is returned unchanged.
// Consumers should read by key or by the narrowest prefix: whole-state scans
// cost O(state) and belong only in reference algorithms and tooling. Root is
// the committed state commitment, or empty for an uncommitted view.
type StateReader interface {
	Get(context.Context, []byte) ([]byte, error)
	Scan(context.Context, []byte, func(key, value []byte) error) error
	Root() Commitment
	Close() error
}
type StateStore interface {
	ProtocolBound
	Snapshot(context.Context, ID) (StateReader, error)
}

// Executor returns isolated changes; invalid candidates never mutate state.
type Executor interface {
	ProtocolBound
	Execute(context.Context, StateReader, Block) (ExecutionResult, error)
}
type Committer interface {
	ProtocolBound
	Commit(context.Context, ID, Block, ExecutionResult) error
}

// BlockReader loads a known block without exposing the canonical cursor or receipts.
type BlockReader interface {
	Block(context.Context, ID) (Block, error)
}

// Head is this backend's canonical cursor, not a prescribed header field.
// Multi-head protocols may add capabilities or use scoped store instances.
type ChainStore interface {
	ProtocolBound
	Head(context.Context) (ID, error)
	BlockReader
	Receipt(context.Context, ID) (Receipt, error)
}
type TransactionStore interface {
	ProtocolBound
	Transaction(context.Context, ID) (ConfirmedTransaction, error)
}

// LedgerIdentity is an in-process owner token, distinct from protocol/network
// identity. Every read view and committer for one backend share this token.
type LedgerIdentity struct{ marker byte }

func NewLedgerIdentity() *LedgerIdentity { return &LedgerIdentity{} }

type LedgerBound interface{ LedgerID() *LedgerIdentity }
type LedgerReader interface {
	ChainStore
	StateStore
	LedgerBound
}

// Ledger keeps the atomic transaction owner whole while consumers use read-only
// views. Protocol equality alone does not imply that two instances share data.
type Ledger interface {
	LedgerReader
	TransactionStore
	Committer
}
type BlockBuilder interface {
	ProtocolBound
	LedgerBound
	Build(context.Context, ID) (Block, ExecutionResult, error)
}
type ConsensusHost interface {
	Propose(context.Context) (Block, error)
	Validate(context.Context, Block) error
	Commit(context.Context, Block) error
}

// Consensus implementations must check extra semantic requirements explicitly.
type Consensus interface {
	Run(context.Context, ConsensusHost) error
}

// PureCancellation excludes mixed failures and typed committed outcomes.
func PureCancellation(err error) bool {
	if err == context.Canceled || err == context.DeadlineExceeded {
		return true
	}
	if _, ok := err.(*CommittedError); ok {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		children := joined.Unwrap()
		if len(children) == 0 {
			return false
		}
		for _, child := range children {
			if !PureCancellation(child) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return PureCancellation(wrapped.Unwrap())
	}
	return false
}
