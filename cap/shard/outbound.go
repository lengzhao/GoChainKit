package shard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/bits"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
)

// Neighbor-reference protocol (docs/sharding/protocol.md D1–D3, cross-shard.md
// D9): every block links to its parent, left and right neighbor chains. Each
// link carries the neighbor block referenced K slots back and the root of the
// complete message list this block sends in that direction.

// ErrUnavailable marks neighbor data that is not (yet) obtainable. A block
// failing with it must be retried later, never rejected permanently.
var ErrUnavailable = fmt.Errorf("neighbor data unavailable: %w", chaincap.ErrDependency)

// Directions of the binary tree, in header order.
const (
	Parent = iota
	Left
	Right
	Directions
)

// TopologyBinaryTree is the only topology rule: parent ⌊(i−1)/2⌋, children
// 2i+1 and 2i+2.
const TopologyBinaryTree = "binary-tree/v1"

// Neighbor returns the shard in direction d of shard id, false when the
// direction has no shard number (the root has no parent). Whether that shard
// exists is a question of activation.
func Neighbor(id uint32, d int) (uint32, bool) {
	var n uint64
	switch d {
	case Parent:
		if id == 0 {
			return 0, false
		}
		n = (uint64(id) - 1) / 2
	case Left:
		n = 2*uint64(id) + 1
	case Right:
		n = 2*uint64(id) + 2
	default:
		return 0, false
	}
	if n > uint64(^uint32(0)) {
		return 0, false
	}
	return uint32(n), true
}

// Layout is the neighbor view of one shard. Platform, Shard, Delay,
// PairMessages and the shard's own activation slot are chain rules bound into
// its genesis (Binding). The activation table of other shards and their
// genesis IDs are not: appending a chain later must leave existing chain
// identities and signing domains unchanged (protocol.md D3 动态建链).
type Layout struct {
	Platform [HashSize]byte
	Shard    uint32
	Delay    uint64 // K, in global slots
	// PairMessages bounds the transfers of one ordered (origin, final
	// destination) pair per slot; it fixes the worst-case list per edge.
	PairMessages uint64
	// Activation[i] is the global slot at which shard i starts (its local
	// height 0); initial shards use 0. Shards beyond the table do not exist.
	Activation []uint64
	// Genesis[i] is the genesis block ID of shard i; required for the
	// neighbors of Shard, whose first references may point at it.
	Genesis []core.ID
}

// Validate checks the layout's shape.
func (l *Layout) Validate() error {
	if l.Delay == 0 || l.PairMessages == 0 {
		return fmt.Errorf("shard layout: delay and pair quota must be positive")
	}
	if uint64(l.Shard) >= uint64(len(l.Activation)) || len(l.Genesis) != len(l.Activation) {
		return fmt.Errorf("shard layout: activation and genesis needed for every shard up to %d", l.Shard)
	}
	for d := range Directions {
		n, ok := l.neighbor(d)
		if ok && len(l.Genesis[n]) != HashSize {
			return fmt.Errorf("shard layout: neighbor %d genesis must be %d bytes", n, HashSize)
		}
	}
	return nil
}

// Binding is the canonical encoding of the consensus part of the layout.
func (l *Layout) Binding() []byte {
	out := []byte("gochainkit/shard/layout/v2\x00" + TopologyBinaryTree + "\x00")
	out = append(out, l.Platform[:]...)
	out = binary.BigEndian.AppendUint32(out, l.Shard)
	out = binary.BigEndian.AppendUint64(out, l.Delay)
	out = binary.BigEndian.AppendUint64(out, l.PairMessages)
	return binary.BigEndian.AppendUint64(out, l.Activation[l.Shard])
}

func (l *Layout) neighbor(d int) (uint32, bool) {
	n, ok := Neighbor(l.Shard, d)
	return n, ok && uint64(n) < uint64(len(l.Activation))
}

// Slot maps a local height of Shard to its global slot.
func (l *Layout) Slot(height uint64) (uint64, error) {
	s, carry := bits.Add64(height, l.Activation[l.Shard], 0)
	if carry != 0 {
		return 0, fmt.Errorf("height %d overflows the global slot", height)
	}
	return s, nil
}

// LinkState is the state of one direction at one slot.
type LinkState uint8

const (
	// Absent: no neighbor in this direction at this slot. Encoded as null.
	Absent LinkState = iota
	// Early: the edge exists and commits outbound messages, but references
	// start only K slots after the edge appeared.
	Early
	// Referencing: the link references the neighbor block at slot−K.
	Referencing
)

// Edge describes direction d of Shard at global slot.
type Edge struct {
	State    LinkState
	Neighbor uint32
	Start    uint64 // slot the edge appeared: max of both activations
	// Target is the referenced neighbor slot (Referencing only). When it is
	// the neighbor's activation slot the reference must be its genesis.
	Target uint64
	// Limit bounds the messages sent over the edge in this slot.
	Limit uint64
}

// Edge returns direction d at global slot; slots before Shard activates have
// no edges.
func (l *Layout) Edge(slot uint64, d int) Edge {
	n, ok := l.neighbor(d)
	self := l.Activation[l.Shard]
	if !ok || slot < self || slot < l.Activation[n] {
		return Edge{}
	}
	e := Edge{State: Early, Neighbor: n, Start: max(self, l.Activation[n])}
	if slot-e.Start >= l.Delay {
		e.State, e.Target = Referencing, slot-l.Delay
	}
	e.Limit = l.limit(slot, d, n)
	return e
}

// active reports whether shard i exists at slot.
func (l *Layout) active(i uint64, slot uint64) bool {
	return i < uint64(len(l.Activation)) && l.Activation[i] <= slot
}

// subtree counts the shards active at slot in the subtree rooted at id.
func (l *Layout) subtree(id uint64, slot uint64) uint64 {
	if !l.active(id, slot) {
		return 0
	}
	return 1 + l.subtree(2*id+1, slot) + l.subtree(2*id+2, slot)
}

// limit is PairMessages for every ordered pair routed over the edge:
// s×(n−s) for a subtree of s of n active shards, either direction.
func (l *Layout) limit(slot uint64, d int, n uint32) uint64 {
	child := uint64(n)
	if d == Parent {
		child = uint64(l.Shard)
	}
	s, total := l.subtree(child, slot), l.subtree(0, slot)
	hi, pairs := bits.Mul64(s, total-s)
	if hi != 0 {
		return ^uint64(0)
	}
	hi, lo := bits.Mul64(pairs, l.PairMessages)
	if hi != 0 {
		return ^uint64(0)
	}
	return lo
}

// ReferenceSource resolves neighbor references after the genesis case
// (S3). Slots are global. A missing answer must wrap ErrUnavailable.
type ReferenceSource interface {
	// Reference returns the canonical block ID of shard at slot.
	Reference(ctx context.Context, shard uint32, slot uint64) (core.ID, error)
	// VerifyReference checks that id is the canonical block of shard at slot
	// and, when prev is not empty, that its parent is prev: references of
	// one chain follow a single neighbor branch (consensus.md 引用连续性).
	VerifyReference(ctx context.Context, shard uint32, slot uint64, id, prev core.ID) error
	// BackReference returns the reference that block id of shard at slot
	// holds toward shard to (protocol.md 双向校验). Callers ask only when that
	// link is in its reference period; id was verified by VerifyReference.
	BackReference(ctx context.Context, shard uint32, slot uint64, id core.ID, to uint32) (core.ID, error)
	// List returns the complete encoded list block id of shard sends to this
	// shard, verified against that block's out root; nil for a genesis block.
	// Callers ask only for a reference VerifyReference accepted.
	List(ctx context.Context, shard uint32, id core.ID) ([][]byte, error)
	// Fork reports whether the verified block id of shard has left the local
	// canonical chain of that shard and, if so, the global slot of its
	// lowest ancestor that is no longer canonical (consensus.md §6.2: blocks
	// of this shard from that slot + K on reference a replaced branch).
	Fork(ctx context.Context, shard uint32, id core.ID) (slot uint64, forked bool, err error)
	// Finalized reports whether block id of shard has verified finality
	// evidence (consensus.md §7). Members vote only for heads whose
	// references all have it (§5.1).
	Finalized(ctx context.Context, shard uint32, id core.ID) (bool, error)
}

// ErrDiverged wraps ErrUnavailable: this shard's chain and the local view of
// a neighbor disagree (a reference left the neighbor's canonical chain, or
// the neighbor's block references another branch of this shard). It is
// transient: the linked rollback of one side resolves it (consensus.md
// §6.2), so producers and timeout votes wait.
var ErrDiverged = fmt.Errorf("%w: neighbor view diverged", ErrUnavailable)

// Revalidator is implemented by sharded protocols for linked rollback
// (consensus.md §5.1, §6.2).
type Revalidator interface {
	// Stale returns the lowest block on the chain ending at head that
	// references a neighbor block the local view no longer selects, or ""
	// when every reference is canonical. Blocks above it are stale too.
	Stale(ctx context.Context, chain core.ChainStore, head core.ID) (core.ID, error)
	// Settled returns nil when every neighbor reference of b is finalized
	// in its shard; otherwise members must not vote for b yet.
	Settled(ctx context.Context, b core.Block) error
}

// Block is the neighbor input of one block of a sharded chain (cross-shard.md
// D11): its layout and global slot, the verified messages it must credit and
// the ones it must forward (NextHop already rewritten), each in execution
// order (ascending neighbor ID, then list order). Builders, validators,
// importers and replay derive it from the same header links.
type Block struct {
	Layout   *Layout
	Height   uint64 // local height of the block
	Slot     uint64
	Credits  []Envelope
	Forwards []Envelope
}

// BlockContext is implemented by execution contexts of sharded blocks. Models
// process every Credits and Forwards entry before the block's own
// transactions, also in blocks without transactions, and route their
// outbound messages with Layout at Slot. The protocol emits the forwards
// itself, ahead of the messages of the block's own transactions.
type BlockContext interface {
	ShardBlock() *Block
}

// Message envelope (cross-shard.md D9).

// EnvelopeVersion is the only envelope version.
const EnvelopeVersion = 1

// Kind selects the envelope payload. Unknown kinds are invalid.
type Kind uint16

// KindTransfer carries a Transfer payload.
const KindTransfer Kind = 1

// MaxPayload bounds the payload of any envelope.
const MaxPayload = 1024

// Envelope is one hop of a cross-shard message. (Platform, Origin, OriginTx)
// identifies the message; forwarding changes only NextHop.
type Envelope struct {
	Version  uint8
	Kind     Kind
	Platform [HashSize]byte
	Origin   uint32         // shard that executed the user transaction
	OriginTx [HashSize]byte // that transaction's ID
	Dst      uint32         // final destination shard
	NextHop  uint32         // neighbor receiving this hop
	Payload  []byte
}

// envelopeHeader is the encoded size without the payload bytes.
const envelopeHeader = 1 + 2 + HashSize + 4 + HashSize + 4 + 4 + 4

// Validate checks version, kind, payload and endpoints.
func (m Envelope) Validate() error {
	if m.Version != EnvelopeVersion {
		return fmt.Errorf("envelope version %d unsupported", m.Version)
	}
	if m.Origin == m.Dst {
		return fmt.Errorf("envelope must leave its origin shard")
	}
	if len(m.Payload) > MaxPayload {
		return fmt.Errorf("envelope payload exceeds %d bytes", MaxPayload)
	}
	switch m.Kind {
	case KindTransfer:
		_, e := DecodeTransfer(m.Payload)
		return e
	default:
		return fmt.Errorf("envelope kind %d unknown", m.Kind)
	}
}

// Encode is the canonical big-endian layout: u8 version ‖ u16 kind ‖
// platform ‖ u32 origin ‖ originTx ‖ u32 dst ‖ u32 nextHop ‖ u32 len ‖ payload.
func (m Envelope) Encode() []byte {
	out := make([]byte, 0, envelopeHeader+len(m.Payload))
	out = append(out, m.Version)
	out = binary.BigEndian.AppendUint16(out, uint16(m.Kind))
	out = append(out, m.Platform[:]...)
	out = binary.BigEndian.AppendUint32(out, m.Origin)
	out = append(out, m.OriginTx[:]...)
	out = binary.BigEndian.AppendUint32(out, m.Dst)
	out = binary.BigEndian.AppendUint32(out, m.NextHop)
	out = binary.BigEndian.AppendUint32(out, uint32(len(m.Payload)))
	return append(out, m.Payload...)
}

// DecodeEnvelope inverts Encode and validates the result.
func DecodeEnvelope(data []byte) (Envelope, error) {
	if len(data) < envelopeHeader {
		return Envelope{}, fmt.Errorf("envelope too short")
	}
	var m Envelope
	m.Version = data[0]
	m.Kind = Kind(binary.BigEndian.Uint16(data[1:]))
	p := data[3:]
	copy(m.Platform[:], p)
	p = p[HashSize:]
	m.Origin = binary.BigEndian.Uint32(p)
	copy(m.OriginTx[:], p[4:])
	p = p[4+HashSize:]
	m.Dst = binary.BigEndian.Uint32(p)
	m.NextHop = binary.BigEndian.Uint32(p[4:])
	n := binary.BigEndian.Uint32(p[8:])
	if uint64(n) != uint64(len(p)-12) {
		return Envelope{}, fmt.Errorf("envelope payload length mismatch")
	}
	m.Payload = bytes.Clone(p[12:])
	return m, m.Validate()
}

// Transfer is the KindTransfer payload: credit Amount to To on Dst.
type Transfer struct {
	From, To [32]byte
	Amount   uint64
}

// TransferSize is the encoded Transfer length.
const TransferSize = 32 + 32 + 8

// Encode is From ‖ To ‖ u64 Amount.
func (t Transfer) Encode() []byte {
	out := make([]byte, 0, TransferSize)
	out = append(out, t.From[:]...)
	out = append(out, t.To[:]...)
	return binary.BigEndian.AppendUint64(out, t.Amount)
}

// DecodeTransfer inverts Encode.
func DecodeTransfer(data []byte) (Transfer, error) {
	if len(data) != TransferSize {
		return Transfer{}, fmt.Errorf("invalid transfer payload")
	}
	var t Transfer
	copy(t.From[:], data)
	copy(t.To[:], data[32:])
	t.Amount = binary.BigEndian.Uint64(data[64:])
	if t.Amount == 0 {
		return Transfer{}, fmt.Errorf("transfer amount must be positive")
	}
	return t, nil
}

// OutRoot commits the complete ordered list a block of source at global slot
// sends to nextHop: sha256("gochainkit/shard/out/v1\0" ‖ platform ‖
// u32 source ‖ u64 slot ‖ u32 nextHop ‖ u32 count ‖ (u32 len ‖ envelope)*).
// The empty list has a root too; the block hash is not an input.
func OutRoot(platform [HashSize]byte, source uint32, slot uint64, nextHop uint32, msgs []Envelope) []byte {
	h := sha256.New()
	h.Write([]byte("gochainkit/shard/out/v1\x00"))
	h.Write(platform[:])
	var n [24]byte
	binary.BigEndian.PutUint32(n[0:], source)
	binary.BigEndian.PutUint64(n[4:], slot)
	binary.BigEndian.PutUint32(n[12:], nextHop)
	binary.BigEndian.PutUint32(n[16:], uint32(len(msgs)))
	h.Write(n[:20])
	for _, m := range msgs {
		enc := m.Encode()
		h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(enc))))
		h.Write(enc)
	}
	return h.Sum(nil)
}

// Outputs sorts the envelopes Shard emits at global slot (originated and
// forwarded) into the three directions, keeping execution order. It rejects
// envelopes of another platform, off their tree route or its activation
// schedule, without a live edge to
// their next hop, above the per-pair quota or above the edge limit.
func (l *Layout) Outputs(slot uint64, msgs []Envelope) ([Directions][]Envelope, error) {
	var out [Directions][]Envelope
	counts := map[pair]uint64{}
	for _, m := range msgs {
		if e := m.Validate(); e != nil {
			return out, e
		}
		if m.Platform != l.Platform {
			return out, fmt.Errorf("envelope of another platform")
		}
		if e := l.checkHop(m, l.Shard, m.NextHop, slot); e != nil {
			return out, e
		}
		if e := countPair(counts, m, l.PairMessages); e != nil {
			return out, e
		}
		d := -1
		for i := range Directions {
			if e := l.Edge(slot, i); e.State != Absent && e.Neighbor == m.NextHop {
				d = i
				if uint64(len(out[i])) == e.Limit {
					return out, fmt.Errorf("messages to shard %d exceed %d per slot", m.NextHop, e.Limit)
				}
			}
		}
		if d < 0 {
			return out, fmt.Errorf("next hop %d is not a live neighbor of shard %d at slot %d", m.NextHop, l.Shard, slot)
		}
		out[d] = append(out[d], m)
	}
	return out, nil
}

// VerifyList checks that msgs are the complete list source sent to dst at
// global slot, against the OutRoot in the source block's link toward dst.
func VerifyList(platform [HashSize]byte, source uint32, slot uint64, dst uint32, root []byte, msgs []Envelope) error {
	for _, m := range msgs {
		if e := m.Validate(); e != nil {
			return e
		}
		if m.Platform != platform || m.NextHop != dst {
			return fmt.Errorf("envelope not addressed to shard %d", dst)
		}
	}
	if !bytes.Equal(OutRoot(platform, source, slot, dst, msgs), root) {
		return fmt.Errorf("message list does not match the source out root")
	}
	return nil
}

// Outbound is implemented by execution models emitting envelopes under the
// neighbor protocol: the hops one block's receipts send, in execution order.
type Outbound interface {
	OutboundEnvelopes(receipts []core.Receipt) ([]Envelope, error)
}
