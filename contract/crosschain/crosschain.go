// Package crosschain is the cross-chain base library of GoChainKit contracts.
// A contract imports it like any package; compiler.Compile links it into the
// contract source. Each function is answered by the chain runtime from the
// trusted context of the current call (see contract/crosschain.go), so the
// library needs no shard topology of its own and works on any chain: off a
// sharded chain ShardID is 0, IsNeighbor is false and Send fails.
//
// Send reaches only the contract with the caller's own address on a live
// neighbor shard. Contract addresses come from code alone, so that is the same
// code, though it may not be deployed there and its state is that shard's own.
// The target call runs when the target shard consumes the message, with gas
// as its budget and Sender "crosschain/<source>". It may fail without
// affecting the sender; there is no callback or receipt transaction.
package crosschain

import "github.com/lengzhao/vm/contractapi"

// ShardID returns the shard executing this call.
func ShardID() uint64 {
	v, _ := contractapi.CallAs[uint64]("crosschain", "ShardID")
	return v
}

// IsNeighbor reports whether target is a live neighbor of this shard.
func IsNeighbor(target uint64) bool {
	v, _ := contractapi.CallAs[bool]("crosschain", "IsNeighbor", target)
	return v
}

// IsCrossChain reports whether a cross-chain message called this contract.
func IsCrossChain() bool {
	v, _ := contractapi.CallAs[bool]("crosschain", "IsCrossChain")
	return v
}

// SourceContract returns the authenticated sending contract for inbound calls.
func SourceContract() string {
	v, _ := contractapi.CallAs[string]("crosschain", "SourceContract")
	return v
}

// SourceShard returns the shard that sent the current message, else 0.
func SourceShard() uint64 {
	v, _ := contractapi.CallAs[uint64]("crosschain", "SourceShard")
	return v
}

// MessageID returns the hex ID of the current message, else "".
func MessageID() string {
	v, _ := contractapi.CallAs[string]("crosschain", "MessageID")
	return v
}

// Send queues a call and returns the hex MessageID. An empty contract
// selects the sending contract on the destination shard.
func Send(target uint64, contract string, gas uint64, function string, args ...any) (string, error) {
	return contractapi.CallAs[string]("crosschain", "Send", append([]any{target, contract, gas, function}, args...)...)
}
