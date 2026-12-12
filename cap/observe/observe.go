// Package observe defines optional, write-only event sinks for operational
// metrics. Components accept these as optional dependencies and call them after
// the observed outcome is known; a nil observer costs one comparison. Observers
// never influence chain behavior: methods must be concurrency-safe, must not
// block, must not call back into the reporting component and must not panic.
// Every string argument is one of the constants below or a value from a
// bounded set documented on the method, so label cardinality stays bounded.
package observe

import (
	"io"
	"time"
)

// Block sources. Produced means built by this node; imported means received
// from a peer.
const (
	SourceProduced = "produced"
	SourceImported = "imported"
)

// Import rejection reasons.
const (
	RejectInvalid       = "invalid"        // validation, seal or execution failed
	RejectUnknownParent = "unknown_parent" // parent not stored locally
	RejectDuplicate     = "duplicate"      // already stored
	RejectConflict      = "conflict"       // head moved during import
	// Side-branch admission (cap/chain.SideBranchError): valid blocks refused
	// by local storage policy.
	RejectForkDepth  = "fork_depth"  // fork point deeper than the reorg window
	RejectWeakBranch = "weak_branch" // branch work far below the canonical chain
	RejectSideLimit  = "side_limit"  // side-block capacity exhausted
	RejectPeerQuota  = "peer_quota"  // delivering peer exceeded its side-block quota
)

// Storage operations.
const (
	StorageRead   = "read"
	StorageCommit = "commit"
)

// Mempool admission rejection reasons.
const (
	MempoolFull    = "full"    // capacity, byte or per-sender quota exceeded
	MempoolInvalid = "invalid" // failed stateless or stateful validation
)

// ChainObserver receives block lifecycle events after the ledger outcome is
// durable (or definitely failed). Local faults and cancellation are not
// reported as rejections.
type ChainObserver interface {
	// BlockCommitted reports one block durably stored, canonical or not.
	BlockCommitted(source string)
	// Reorg reports a canonical switch that detached depth > 0 blocks.
	Reorg(depth int)
	// BlockRejected reports a block refused by import; reason is a Reject* value.
	BlockRejected(reason string)
}

// StorageObserver receives backend failures, excluding not-found results,
// caller callback errors and cancellation. op is StorageRead or StorageCommit.
type StorageObserver interface {
	StorageError(op string)
}

// MempoolObserver receives pool admission rejections; reason is a Mempool* value.
type MempoolObserver interface {
	MempoolRejected(reason string)
}

// HTTPObserver receives one completed request. route is a registered pattern
// without its method ("/v1/blocks/{id}") or "unmatched"; method is normalized
// to a fixed set; status is the final status code.
type HTTPObserver interface {
	HTTPRequest(route, method string, status int, elapsed time.Duration)
}

// Admin listener request classes. Read requests (GET, HEAD, OPTIONS) are
// counted only; mutations (every other method) are written to the audit file
// before they run; unauthenticated requests failed the bearer-token check.
const (
	AdminRead            = "read"
	AdminMutation        = "mutation"
	AdminUnauthenticated = "unauthenticated"
)

// Admin listener request outcomes.
const (
	AdminOK               = "ok"                // status below 400
	AdminDenied           = "denied"            // 401, missing or wrong token
	AdminClientError      = "client_error"      // other 4xx
	AdminServerError      = "server_error"      // 5xx not caused by the audit file
	AdminAuditUnavailable = "audit_unavailable" // refused: audit file full or unwritable
)

// AdminObserver receives admin listener outcomes. class is an Admin{Read,
// Mutation,Unauthenticated} value and status one of the outcomes above.
// AdminAuditBytes reports the active audit file size after it is opened and
// after every write or rotation.
type AdminObserver interface {
	AdminRequest(class, status string)
	AdminAuditBytes(size int64)
}

// SyncObserver receives the sync position after each round: local is the
// canonical height as seen by sync and best the highest height claimed by a
// currently connected peer. known is false when no peer reported a height.
// Peer claims are unauthenticated hints for monitoring only.
type SyncObserver interface {
	SyncStatus(local, best uint64, known bool)
}

// Exporter writes collected metrics in the Prometheus text exposition format
// (version 0.0.4), including HELP and TYPE lines.
type Exporter interface {
	WriteMetrics(io.Writer) error
}

// Optional consensus extensions. Engines and sealers accept these as their own
// optional observer dependency, so the metrics registry never imports a
// consensus package and consensus packages never import the registry.

// AuthorityObserver receives slot outcomes from a local authority (PoA)
// sealer. A slot is reported once, and only when it was assigned to the local
// signer: signed is true when a block was signed for it and false when the slot
// ended without one. Slots the sealer never observed (process stopped) are not
// reported.
type AuthorityObserver interface {
	AuthoritySlot(signed bool)
}

// WorkObserver receives the proof-of-work difficulty of the committed head,
// expressed as the expected number of hashes needed to seal it (its work).
type WorkObserver interface {
	WorkDifficulty(expectedHashes float64)
}

// DataFile is one local file holding node data. Name is a short, stable label
// (the file's base name) and Path its absolute path.
type DataFile struct {
	Name, Path string
}

// DataFileProvider is an optional extension of storage backends that keep data
// in local files; api/http/ops reports their size and filesystem free space.
type DataFileProvider interface {
	DataFiles() []DataFile
}
