// Package shard defines the cross-shard message contract shared by execution
// models, composed protocols and relays (docs/sharding/protocol.md D9–D12):
// messages and their IDs, the outbox Merkle commitment, claims, and the two
// capabilities that connect a model to its protocol.
package shard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	"github.com/lengzhao/GoChainKit/core"
)

// HashSize is the size of message IDs, Merkle nodes and platform IDs.
const HashSize = 32

// MaxClaimMessages bounds one claim (protocol.md D10).
const MaxClaimMessages = 256

// Message is one cross-shard transfer emitted by a source shard. Seq is
// strictly consecutive from 1 within (Src, Dst).
type Message struct {
	Src, Dst uint64
	Seq      uint64
	From, To [32]byte
	Amount   assetcap.Amount
	TxID     []byte
}

// Validate checks the shape of a message without platform context.
func (m Message) Validate() error {
	if m.Src == 0 || m.Dst == 0 || m.Src == m.Dst || m.Seq == 0 || m.Amount.IsZero() || len(m.TxID) != HashSize {
		return fmt.Errorf("invalid cross-shard message")
	}
	return nil
}

// messageSize is Src ‖ Dst ‖ Seq ‖ From ‖ To ‖ u128 Amount ‖ TxID.
const messageSize = 8 + 8 + 8 + 32 + 32 + assetcap.AmountSize + HashSize

// Encode is the canonical, fixed-layout message encoding.
func (m Message) Encode() []byte {
	out := make([]byte, 0, messageSize)
	out = binary.BigEndian.AppendUint64(out, m.Src)
	out = binary.BigEndian.AppendUint64(out, m.Dst)
	out = binary.BigEndian.AppendUint64(out, m.Seq)
	out = append(out, m.From[:]...)
	out = append(out, m.To[:]...)
	out = m.Amount.Append(out)
	return append(out, m.TxID...)
}

// DecodeMessage inverts Encode.
func DecodeMessage(data []byte) (Message, error) {
	if len(data) != messageSize {
		return Message{}, fmt.Errorf("invalid cross-shard message encoding")
	}
	var m Message
	m.Src = binary.BigEndian.Uint64(data)
	m.Dst = binary.BigEndian.Uint64(data[8:])
	m.Seq = binary.BigEndian.Uint64(data[16:])
	copy(m.From[:], data[24:56])
	copy(m.To[:], data[56:88])
	m.Amount, _ = assetcap.AmountFromBytes(data[88:104])
	m.TxID = bytes.Clone(data[104:])
	return m, m.Validate()
}

// ID = sha256("gochainkit/shard/msg/v2\0" ‖ PlatformID ‖ Encode). Binding the
// platform keeps leaves of different platforms disjoint.
func (m Message) ID(platform []byte) []byte {
	h := sha256.New()
	h.Write([]byte("gochainkit/shard/msg/v2\x00"))
	h.Write(platform)
	h.Write(m.Encode())
	return h.Sum(nil)
}

func leafHash(id []byte) []byte {
	h := sha256.Sum256(append([]byte{0}, id...))
	return h[:]
}
func nodeHash(l, r []byte) []byte {
	h := sha256.New()
	h.Write([]byte{1})
	h.Write(l)
	h.Write(r)
	return h.Sum(nil)
}

// MerkleRoot commits message IDs in execution order: leaves sha256(0x00‖id),
// nodes sha256(0x01‖L‖R), an odd last node is promoted unchanged. No leaves
// commit to nil, which keeps headers without messages unchanged.
func MerkleRoot(ids [][]byte) []byte {
	if len(ids) == 0 {
		return nil
	}
	level := make([][]byte, len(ids))
	for i, id := range ids {
		level[i] = leafHash(id)
	}
	for len(level) > 1 {
		next := make([][]byte, 0, (len(level)+1)/2)
		for i := 0; i < len(level); i += 2 {
			if i+1 == len(level) {
				next = append(next, level[i])
			} else {
				next = append(next, nodeHash(level[i], level[i+1]))
			}
		}
		level = next
	}
	return level[0]
}

// MerkleProof returns the sibling path of leaf index among ids, bottom up;
// promoted levels contribute no sibling.
func MerkleProof(ids [][]byte, index int) ([][]byte, error) {
	if index < 0 || index >= len(ids) {
		return nil, fmt.Errorf("merkle index out of range")
	}
	level := make([][]byte, len(ids))
	for i, id := range ids {
		level[i] = leafHash(id)
	}
	var path [][]byte
	for len(level) > 1 {
		if sibling := index ^ 1; sibling < len(level) {
			path = append(path, level[sibling])
		}
		next := make([][]byte, 0, (len(level)+1)/2)
		for i := 0; i < len(level); i += 2 {
			if i+1 == len(level) {
				next = append(next, level[i])
			} else {
				next = append(next, nodeHash(level[i], level[i+1]))
			}
		}
		level, index = next, index/2
	}
	return path, nil
}

// VerifyMerkle checks that id is leaf index of a tree of total leaves with root.
func VerifyMerkle(root, id []byte, index, total uint32, path [][]byte) bool {
	if total == 0 || index >= total || len(root) != HashSize {
		return false
	}
	h := leafHash(id)
	width, used := total, 0
	for width > 1 {
		if sibling := index ^ 1; sibling < width {
			if used == len(path) || len(path[used]) != HashSize {
				return false
			}
			if index&1 == 0 {
				h = nodeHash(h, path[used])
			} else {
				h = nodeHash(path[used], h)
			}
			used++
		}
		width, index = (width+1)/2, index/2
	}
	return used == len(path) && bytes.Equal(h, root)
}

// ClaimedMessage is a message with its inclusion path in the source outbox.
type ClaimedMessage struct {
	Message
	Index uint32
	Path  [][]byte
}

// Claim delivers consecutive messages of one finalized source block to their
// destination (D10). Proof is opaque to models: the source protocol's
// finality evidence, checked by a SourceVerifier. Total is the number of
// outbox leaves in the source block.
type Claim struct {
	Proof    []byte
	Total    uint32
	Messages []ClaimedMessage
}

// Source is the outbox commitment of a finalized source block.
type Source struct {
	Shard  uint64
	Height uint64
	Block  core.ID
	Outbox []byte
}

// SourceVerifier checks that proof finalizes a block of shard src on this
// platform and returns that block's outbox commitment. It must be
// self-contained: only the platform manifest, no source-shard state.
type SourceVerifier interface {
	VerifySource(ctx context.Context, src uint64, proof []byte) (Source, error)
}

// Outbox is implemented by execution models that emit cross-shard messages:
// it returns the message IDs committed by one block's receipts, in order.
type Outbox interface {
	OutboxMessages(receipts []core.Receipt) ([]Message, error)
	PlatformID() []byte
}

// Status is the delivery state of one cross-shard message (D13).
type Status string

const (
	// StatusUnknown: the source has not emitted this sequence number.
	StatusUnknown Status = "unknown"
	// StatusSent: emitted on the source's canonical chain, not yet finalized.
	StatusSent Status = "sent"
	// StatusFinalized: the source block is final; the message can be claimed.
	StatusFinalized Status = "source-finalized"
	// StatusIncluded: credited on the destination's canonical chain.
	StatusIncluded Status = "included"
	// StatusDelivered: credited in a finalized destination block.
	StatusDelivered Status = "delivered"
)
