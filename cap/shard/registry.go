package shard

import (
	"context"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
)

// RegistryReader reads all registrations from a finalized root state.
type RegistryReader func(context.Context, core.StateReader) ([]Registration, error)

// ShardMember is one member of a created shard.
type ShardMember struct {
	ID  string
	Key []byte // 32-byte ed25519/gck-domain-v1 public key
}

// Registration is a shard the root management contract registered.
type Registration struct {
	ID, Parent uint64
	Activation uint64
	Members    []ShardMember
	Requester  assetcap.Address
	Burned     assetcap.Amount
	// Slot is the root slot of the registering block; Tx its transaction.
	Slot uint64
	Tx   []byte
	// ParentBlock is resolved by full nodes after registration, never by the applicant.
	ParentBlock []byte `json:",omitempty" cbor:",omitempty"`
}
