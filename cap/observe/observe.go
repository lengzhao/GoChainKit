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
