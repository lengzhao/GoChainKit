// Package transferapi defines the transfer tracking HTTP response.
package transferapi

import (
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
)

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
	Finality   *Finality `json:"finality,omitempty"`
	Shard      uint64    `json:"shard"`
	Slot       uint64    `json:"slot,string"`
	Verified   bool      `json:"verified"`
	Found      bool      `json:"found"`
	Role       string    `json:"role,omitempty"`
	ActualSlot uint64    `json:"actualSlot,string,omitempty"`
	Height     uint64    `json:"height,string,omitempty"`
	Block      string    `json:"block,omitempty"`
	Final      bool      `json:"final"`
	At         string    `json:"at,omitempty"`
	Conflict   string    `json:"conflict,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// TransferStatus is the gateway's view of one cross-shard transfer.
type TransferStatus struct {
	MessageID string          `json:"messageID,omitempty"`
	Origin    uint64          `json:"origin"`
	Tx        string          `json:"tx"`
	Dst       uint64          `json:"dst"`
	Amount    assetcap.Amount `json:"amount"`
	Status    string          `json:"status"`
	Final     bool            `json:"final"`
	Hops      []TransferHop   `json:"hops"`
}

// Gateway statuses of a tracked cross-chain contract call. Execution and
// finality are separate: Final reports both ends final.
const (
	MessageUnknown    = "unknown"    // the origin has no such message (not included, or rolled back)
	MessagePending    = "pending"    // sent; the target has not reached its slot
	MessageSuccess    = "success"    // the target executed the call
	MessageFailed     = "failed"     // the target consumed the call, which failed
	MessageIncomplete = "incomplete" // a shard unreadable or on another branch
)

// MessageStatus is the gateway's view of one cross-chain contract call:
// message Seq of transaction Tx on Origin, identified by ID. Result is the
// target's record at the consuming block (status success, failed or
// outOfGas).
type MessageStatus struct {
	// For a derived send Tx is the parent message ID, not a signed transaction.
	ParentMessage string         `json:"parentMessage,omitempty"`
	Origin        uint64         `json:"origin"`
	Tx            string         `json:"tx"`
	Seq           uint32         `json:"seq"`
	ID            string         `json:"id,omitempty"`
	Dst           uint64         `json:"dst,omitempty"`
	Contract      string         `json:"contract,omitempty"`
	Status        string         `json:"status"`
	Final         bool           `json:"final"`
	Result        *MessageResult `json:"result,omitempty"`
	Hops          []TransferHop  `json:"hops"`
}

// MessageResult is a target shard's record of a consumed call.
type MessageResult = query.MessageResult
