// Package transferapi defines the transfer tracking HTTP response.
package transferapi

// Gateway statuses of a tracked transfer.
const (
	TransferUnknown    = "unknown"    // the origin has no send record (not included, or rolled back)
	TransferInFlight   = "in_flight"  // a verified prefix of hops, the rest not processed yet
	TransferIncomplete = "incomplete" // a hop unreadable or conflicting (e.g. another branch)
	TransferCredited   = "credited"   // every hop verified on its shard's canonical chain
)

// TransferHop is one shard of a tracked transfer. Slot is the scheduled
// slot (origin slot + i×K); Block/Height/ActualSlot are the block that
// processed the message on that shard; At is the snapshot (head) the shard
// answered from. Block and At differ: a hop can be processed in block B and
// read at a later head H, and a reorg can replace B while H moves on.
type TransferHop struct {
	Shard      uint64 `json:"shard"`
	Slot       uint64 `json:"slot,string"`
	Verified   bool   `json:"verified"`
	Found      bool   `json:"found"`
	Role       string `json:"role,omitempty"`
	ActualSlot uint64 `json:"actualSlot,string,omitempty"`
	Height     uint64 `json:"height,string,omitempty"`
	Block      string `json:"block,omitempty"`
	Final      bool   `json:"final"`
	At         string `json:"at,omitempty"`
	Conflict   string `json:"conflict,omitempty"`
	Error      string `json:"error,omitempty"`
}

// TransferStatus is the gateway's view of one cross-shard transfer.
type TransferStatus struct {
	Origin uint64        `json:"origin"`
	Tx     string        `json:"tx"`
	Dst    uint64        `json:"dst"`
	Amount uint64        `json:"amount,string"`
	Status string        `json:"status"`
	Final  bool          `json:"final"`
	Hops   []TransferHop `json:"hops"`
}
