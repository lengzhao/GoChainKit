package shard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/core"
)

// Neighbor-reference protocol (docs/sharding/protocol.md D1–D3, cross-shard.md
// D9): every block from height K references each neighbor's canonical block
// at h−K and commits one bucket of outbound transfers per neighbor.

// ErrUnavailable marks neighbor data that is not (yet) obtainable. A block
// failing with it must be retried later, never rejected permanently.
var ErrUnavailable = errors.New("neighbor data unavailable")

// Layout is the neighbor view of one shard, derived from the platform
// manifest. Everything but Genesis is a chain rule bound into the shard's
// genesis.
type Layout struct {
	Platform  [HashSize]byte
	Shard     uint32
	Neighbors []uint32 // strictly ascending, without Shard
	Delay     uint64   // K: references point K heights back
	// BucketLimits[i] bounds the transfers this shard may send to
	// Neighbors[i] in one block (worst-case edge load).
	BucketLimits []uint32
	// Genesis[i] is the genesis block ID of Neighbors[i]; blocks at height K
	// must reference exactly these. Not part of the binding: genesis IDs of
	// neighbors depend on their own bindings.
	Genesis []core.ID
}

// Validate checks the layout's shape.
func (l *Layout) Validate() error {
	if l.Delay == 0 {
		return fmt.Errorf("shard layout: delay must be positive")
	}
	if len(l.BucketLimits) != len(l.Neighbors) || len(l.Genesis) != len(l.Neighbors) {
		return fmt.Errorf("shard layout: one bucket limit and genesis per neighbor")
	}
	for i, n := range l.Neighbors {
		if n == l.Shard || i > 0 && n <= l.Neighbors[i-1] {
			return fmt.Errorf("shard layout: neighbors must be ascending, unique and exclude self")
		}
		if len(l.Genesis[i]) != HashSize {
			return fmt.Errorf("shard layout: neighbor %d genesis must be %d bytes", n, HashSize)
		}
	}
	return nil
}

// Binding is the canonical encoding of the consensus part of the layout.
func (l *Layout) Binding() []byte {
	out := []byte("gochainkit/shard/layout/v2\x00")
	out = append(out, l.Platform[:]...)
	out = binary.BigEndian.AppendUint32(out, l.Shard)
	out = binary.BigEndian.AppendUint64(out, l.Delay)
	out = binary.BigEndian.AppendUint32(out, uint32(len(l.Neighbors)))
	for i, n := range l.Neighbors {
		out = binary.BigEndian.AppendUint32(out, n)
		out = binary.BigEndian.AppendUint32(out, l.BucketLimits[i])
	}
	return out
}

// ReferenceHeight is the neighbor height referenced at height h, false when
// h < K and the block carries no references.
func (l *Layout) ReferenceHeight(h uint64) (uint64, bool) {
	if h < l.Delay {
		return 0, false
	}
	return h - l.Delay, true
}

// Index returns the position of neighbor n, or -1.
func (l *Layout) Index(n uint32) int {
	i, ok := slices.BinarySearch(l.Neighbors, n)
	if !ok {
		return -1
	}
	return i
}

// ReferenceSource resolves neighbor references above the genesis window.
// Implementations verify neighbor headers, signatures and fork choice; a
// missing answer must wrap ErrUnavailable.
type ReferenceSource interface {
	// Reference returns the canonical block ID of shard at height.
	Reference(ctx context.Context, shard uint32, height uint64) (core.ID, error)
	// VerifyReference checks that id is the canonical block of shard at height.
	VerifyReference(ctx context.Context, shard uint32, height uint64, id core.ID) error
}

// Transfer is one hop of a cross-shard transfer. (Origin, OriginTx) is the
// transfer's identity on the platform and never changes while forwarding.
type Transfer struct {
	Origin   uint32
	OriginTx [HashSize]byte
	From, To [32]byte
	Dst      uint32 // final destination shard
	Amount   uint64
	NextHop  uint32 // neighbor receiving this hop
}

// TransferSize is the length of Transfer.Encode.
const TransferSize = 4 + HashSize + 32 + 32 + 4 + 8 + 4

// Validate checks the transfer's shape without platform context.
func (t Transfer) Validate() error {
	if t.Amount == 0 || t.Origin == t.Dst {
		return fmt.Errorf("invalid transfer")
	}
	return nil
}

// Encode is the canonical big-endian fixed layout.
func (t Transfer) Encode() []byte {
	out := make([]byte, 0, TransferSize)
	out = binary.BigEndian.AppendUint32(out, t.Origin)
	out = append(out, t.OriginTx[:]...)
	out = append(out, t.From[:]...)
	out = append(out, t.To[:]...)
	out = binary.BigEndian.AppendUint32(out, t.Dst)
	out = binary.BigEndian.AppendUint64(out, t.Amount)
	return binary.BigEndian.AppendUint32(out, t.NextHop)
}

// DecodeTransfer inverts Encode.
func DecodeTransfer(data []byte) (Transfer, error) {
	if len(data) != TransferSize {
		return Transfer{}, fmt.Errorf("invalid transfer encoding")
	}
	var t Transfer
	t.Origin = binary.BigEndian.Uint32(data)
	copy(t.OriginTx[:], data[4:36])
	copy(t.From[:], data[36:68])
	copy(t.To[:], data[68:100])
	t.Dst = binary.BigEndian.Uint32(data[100:])
	t.Amount = binary.BigEndian.Uint64(data[104:])
	t.NextHop = binary.BigEndian.Uint32(data[112:])
	return t, t.Validate()
}

// ID = sha256("gochainkit/shard/transfer/v2\0" ‖ platform ‖ Encode).
func (t Transfer) ID(platform [HashSize]byte) []byte {
	h := sha256.New()
	h.Write([]byte("gochainkit/shard/transfer/v2\x00"))
	h.Write(platform[:])
	h.Write(t.Encode())
	return h.Sum(nil)
}

// EmptyRoot is the message root of a bucket without transfers.
var EmptyRoot = func() []byte { h := sha256.Sum256([]byte("gochainkit/shard/empty/v2\x00")); return h[:] }()

// Bucket is the complete, ordered list of transfers a block sends to one
// neighbor; empty buckets are committed too.
type Bucket struct {
	NextHop   uint32
	Transfers []Transfer
}

// Root is the Merkle root of the bucket's transfer IDs, EmptyRoot when empty.
func (b Bucket) Root(platform [HashSize]byte) []byte {
	if len(b.Transfers) == 0 {
		return bytes.Clone(EmptyRoot)
	}
	ids := make([][]byte, len(b.Transfers))
	for i, t := range b.Transfers {
		ids[i] = t.ID(platform)
	}
	return MerkleRoot(ids)
}

// BucketHash = sha256("gochainkit/shard/bucket/v2\0" ‖ platform ‖ u32 self ‖
// u64 height ‖ u32 nextHop ‖ u32 count ‖ root). It omits the block hash, so
// the header can commit to it without self-reference.
func BucketHash(platform [HashSize]byte, self uint32, height uint64, nextHop, count uint32, root []byte) []byte {
	h := sha256.New()
	h.Write([]byte("gochainkit/shard/bucket/v2\x00"))
	h.Write(platform[:])
	var n [24]byte
	binary.BigEndian.PutUint32(n[0:], self)
	binary.BigEndian.PutUint64(n[4:], height)
	binary.BigEndian.PutUint32(n[12:], nextHop)
	binary.BigEndian.PutUint32(n[16:], count)
	h.Write(n[:20])
	h.Write(root)
	return h.Sum(nil)
}

// Buckets sorts the transfers of block height into one bucket per neighbor,
// keeping execution order inside each bucket. It rejects transfers whose
// origin hop or next hop is not on this shard's edges, and buckets above
// their limit.
func (l *Layout) Buckets(transfers []Transfer) ([]Bucket, error) {
	out := make([]Bucket, len(l.Neighbors))
	for i, n := range l.Neighbors {
		out[i].NextHop = n
	}
	for _, t := range transfers {
		if e := t.Validate(); e != nil {
			return nil, e
		}
		i := l.Index(t.NextHop)
		if i < 0 {
			return nil, fmt.Errorf("transfer next hop %d is not a neighbor of shard %d", t.NextHop, l.Shard)
		}
		if uint32(len(out[i].Transfers)) == l.BucketLimits[i] {
			return nil, fmt.Errorf("bucket to shard %d exceeds %d transfers", t.NextHop, l.BucketLimits[i])
		}
		out[i].Transfers = append(out[i].Transfers, t)
	}
	return out, nil
}

// BucketHashes returns the leaves of the outbox commitment in neighbor order.
func (l *Layout) BucketHashes(height uint64, buckets []Bucket) ([][]byte, error) {
	if len(buckets) != len(l.Neighbors) {
		return nil, fmt.Errorf("need %d buckets, got %d", len(l.Neighbors), len(buckets))
	}
	out := make([][]byte, len(buckets))
	for i, b := range buckets {
		if b.NextHop != l.Neighbors[i] {
			return nil, fmt.Errorf("bucket %d addressed to %d, want %d", i, b.NextHop, l.Neighbors[i])
		}
		if uint64(len(b.Transfers)) > uint64(l.BucketLimits[i]) {
			return nil, fmt.Errorf("bucket to shard %d exceeds %d transfers", b.NextHop, l.BucketLimits[i])
		}
		out[i] = BucketHash(l.Platform, l.Shard, height, b.NextHop, uint32(len(b.Transfers)), b.Root(l.Platform))
	}
	return out, nil
}

// OutboxRoot commits all buckets of block height: the Merkle root of the
// bucket hashes in neighbor order; nil for a shard without neighbors.
func (l *Layout) OutboxRoot(height uint64, buckets []Bucket) ([]byte, error) {
	hashes, e := l.BucketHashes(height, buckets)
	if e != nil {
		return nil, e
	}
	return MerkleRoot(hashes), nil
}

// BucketProof proves the complete bucket for one neighbor against a source
// header: the receiver recomputes count and root from Transfers.
type BucketProof struct {
	Transfers []Transfer
	Path      [][]byte
}

// VerifyBucket checks that transfers are the complete bucket that source
// shard src, a neighbor of l.Shard, sent to l.Shard at height, against that
// block's outbox commitment. srcNeighbors is src's ascending neighbor list
// (from the manifest), which fixes the bucket position and total.
func VerifyBucket(platform [HashSize]byte, src uint32, srcNeighbors []uint32, height uint64, dst uint32, outbox []byte, p BucketProof) error {
	index, ok := slices.BinarySearch(srcNeighbors, dst)
	if !ok {
		return fmt.Errorf("shard %d is not a neighbor of %d", dst, src)
	}
	for _, t := range p.Transfers {
		if e := t.Validate(); e != nil {
			return e
		}
		if t.NextHop != dst {
			return fmt.Errorf("transfer addressed to %d in bucket for %d", t.NextHop, dst)
		}
	}
	if uint64(len(p.Transfers)) > uint64(^uint32(0)) {
		return fmt.Errorf("bucket too large")
	}
	b := Bucket{NextHop: dst, Transfers: p.Transfers}
	leaf := BucketHash(platform, src, height, dst, uint32(len(p.Transfers)), b.Root(platform))
	if !VerifyMerkle(outbox, leaf, uint32(index), uint32(len(srcNeighbors)), p.Path) {
		return fmt.Errorf("bucket does not match the source outbox")
	}
	return nil
}

// Outbound is implemented by execution models emitting transfers under the
// neighbor protocol: the hops one block's receipts send, in execution order.
type Outbound interface {
	OutboundTransfers(receipts []core.Receipt) ([]Transfer, error)
}
