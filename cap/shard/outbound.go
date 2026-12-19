package shard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/bits"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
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

// TopologyBinaryTree uses one-based heap numbering. ID zero is single-chain only.
const TopologyBinaryTree = "binary-tree/v2"

// Adjacent reports whether two nonzero IDs share a parent-child edge.
// Active membership is checked separately by the caller.
func Adjacent(a, b uint64) bool {
	return a != 0 && b != 0 && (a>>1 == b || b>>1 == a)
}

// Neighbor computes the adjacent ID if representable, independent of activation.
func Neighbor(id uint64, d int) (uint64, bool) {
	if id == 0 {
		return 0, false
	}
	if d == Parent {
		return id >> 1, id > 1
	}
	if id >= 1<<63 {
		return 0, false
	}
	switch d {
	case Left:
		return id << 1, true
	case Right:
		return id<<1 | 1, true
	}
	return 0, false
}

// Layout is the neighbor view of one shard. Platform, Shard, Delay,
// PairMessages and the shard's own activation slot are chain rules bound into
// its genesis (Binding). The activation table of other shards and their
// genesis IDs are not: appending a chain later must leave existing chain
// identities and signing domains unchanged (protocol.md D3 动态建链).
type Layout struct {
	Platform [HashSize]byte
	Shard    uint64
	Delay    uint64 // K, in global slots
	// PairMessages bounds the transfers of one ordered (origin, final
	// destination) pair per slot; it fixes the worst-case list per edge.
	PairMessages uint64
	// Chains is the sparse activation table: every shard that exists or is
	// scheduled, keyed by its one-based ID. A shard absent here does not
	// exist. Every non-root entry's parent is present and activates no later.
	Chains map[uint64]Chain
}

// Chain is one entry of the activation table.
type Chain struct {
	// Activation is the global slot at which the shard starts (its local
	// height 0); initial shards use 0.
	Activation uint64
	// Genesis is the shard's genesis block ID; required for the neighbors
	// of Shard, whose first references may point at it.
	Genesis core.ID
}

// Clone deep-copies l.
func (l *Layout) Clone() *Layout {
	out := *l
	out.Chains = make(map[uint64]Chain, len(l.Chains))
	for k, v := range l.Chains {
		out.Chains[k] = v
	}
	return &out
}

// Activation returns the activation slot of shard id.
func (l *Layout) Activation(id uint64) (uint64, bool) {
	c, ok := l.Chains[id]
	return c.Activation, ok
}

// Genesis returns the genesis block ID of shard id.
func (l *Layout) Genesis(id uint64) core.ID { return l.Chains[id].Genesis }

// ValidateTable checks the tree shape of an activation table: no shard zero,
// root 1 at slot 0, every other shard's parent present and active no later.
func ValidateTable(t map[uint64]Chain) error {
	root, ok := t[1]
	if !ok || root.Activation != 0 {
		return fmt.Errorf("shard layout: root shard 1 must activate at slot 0")
	}
	for id, c := range t {
		if id == 0 {
			return fmt.Errorf("shard layout: shard 0 is reserved for single chains")
		}
		if id == 1 {
			continue
		}
		p, ok := t[id>>1]
		if !ok || p.Activation > c.Activation {
			return fmt.Errorf("shard layout: shard %d activates before its parent %d", id, id>>1)
		}
	}
	return nil
}

// Validate checks the layout's shape.
func (l *Layout) Validate() error {
	if l.Delay == 0 || l.PairMessages == 0 {
		return fmt.Errorf("shard layout: delay and pair quota must be positive")
	}
	if _, ok := l.Chains[l.Shard]; !ok {
		return fmt.Errorf("shard layout: shard %d missing from the activation table", l.Shard)
	}
	if e := ValidateTable(l.Chains); e != nil {
		return e
	}
	for d := range Directions {
		n, ok := l.neighbor(d)
		if ok && len(l.Chains[n].Genesis) != HashSize {
			return fmt.Errorf("shard layout: neighbor %d genesis must be %d bytes", n, HashSize)
		}
	}
	return nil
}

// Binding is the canonical encoding of the consensus part of the layout.
func (l *Layout) Binding() []byte {
	out := []byte("gochainkit/shard/layout/v3\x00" + TopologyBinaryTree + "\x00")
	out = append(out, l.Platform[:]...)
	out = binary.BigEndian.AppendUint64(out, l.Shard)
	out = binary.BigEndian.AppendUint64(out, l.Delay)
	out = binary.BigEndian.AppendUint64(out, l.PairMessages)
	return binary.BigEndian.AppendUint64(out, l.Chains[l.Shard].Activation)
}

func (l *Layout) neighbor(d int) (uint64, bool) {
	n, ok := Neighbor(l.Shard, d)
	if !ok {
		return 0, false
	}
	_, ok = l.Chains[n]
	return n, ok
}

// Slot maps a local height of Shard to its global slot.
func (l *Layout) Slot(height uint64) (uint64, error) {
	s, carry := bits.Add64(height, l.Chains[l.Shard].Activation, 0)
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
	Neighbor uint64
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
	self, other := l.Chains[l.Shard].Activation, l.Chains[n].Activation
	if !ok || slot < self || slot < other {
		return Edge{}
	}
	e := Edge{State: Early, Neighbor: n, Start: max(self, other)}
	if slot-e.Start >= l.Delay {
		e.State, e.Target = Referencing, slot-l.Delay
	}
	e.Limit = l.limit(slot, d, n)
	return e
}

// active reports whether shard i exists at slot.
func (l *Layout) active(i uint64, slot uint64) bool {
	c, ok := l.Chains[i]
	return ok && i != 0 && c.Activation <= slot
}

// subtree counts the shards active at slot in the subtree rooted at id.
func (l *Layout) subtree(id uint64, slot uint64) uint64 {
	if !l.active(id, slot) {
		return 0
	}
	n := uint64(1)
	for d := Left; d <= Right; d++ {
		if c, ok := Neighbor(id, d); ok {
			n += l.subtree(c, slot)
		}
	}
	return n
}

// limit is PairMessages for every ordered pair routed over the edge:
// s×(n−s) for a subtree of s of n active shards, either direction.
func (l *Layout) limit(slot uint64, d int, n uint64) uint64 {
	child := n
	if d == Parent {
		child = l.Shard
	}
	s, total := l.subtree(child, slot), l.subtree(1, slot)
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
	Reference(ctx context.Context, shard uint64, slot uint64) (core.ID, error)
	// VerifyReference checks that id is the canonical block of shard at slot
	// and, when prev is not empty, that its parent is prev: references of
	// one chain follow a single neighbor branch (consensus.md 引用连续性).
	VerifyReference(ctx context.Context, shard uint64, slot uint64, id, prev core.ID) error
	// BackReference returns the reference that block id of shard at slot
	// holds toward shard to (protocol.md 双向校验). Callers ask only when that
	// link is in its reference period; id was verified by VerifyReference.
	BackReference(ctx context.Context, shard uint64, slot uint64, id core.ID, to uint64) (core.ID, error)
	// List returns the complete encoded list block id of shard sends to this
	// shard, verified against that block's out root; nil for a genesis block.
	// Callers ask only for a reference VerifyReference accepted.
	List(ctx context.Context, shard uint64, id core.ID) ([][]byte, error)
}

// Block is the neighbor input of one block of a sharded chain (cross-shard.md
// D11): its layout and global slot and the verified messages it must credit,
// in execution order (ascending neighbor ID, then list order). Builders,
// validators, importers and replay derive it from the same header links.
type Block struct {
	Layout  *Layout
	Slot    uint64
	Credits []Envelope
	// Faults maps each referenced neighbor onto the fault streak of the
	// referenced block (NeighborHeader.Faults). Neighbors missing here are
	// not referenced or their headers are not available to the builder.
	Faults map[uint64]uint64
	// Producer is the member ID that signed the block, nil for an empty
	// block (Empty) and for drafts that are not built yet; View is the
	// header's view. Elections reward producers and count the slots an
	// empty block took from the scheduled member (validator-election.md §5).
	Producer []byte
	View     uint64
	Empty    bool
}

// BlockContext is implemented by execution contexts of sharded blocks. Models
// credit every Credits entry before the block's own transactions, also in
// blocks without transactions, and route their outbound messages with Layout
// at Slot.
type BlockContext interface {
	ShardBlock() *Block
}

// Message envelope (cross-shard.md D9).

// EnvelopeVersion is the only envelope version.
const EnvelopeVersion = 3

// Kind selects the envelope payload. Unknown kinds are invalid.
type Kind uint16

// Payload kinds: KindTransfer carries a Transfer, KindCall a Call and
// KindStake a Transfer whose To is the candidate whose vault receives Amount
// for voter From (validator-election.md §4). KindCandidate carries a
// Registration: account From registers Member on Dst with bond Amount, so a
// shard that still produces only empty blocks can elect its first members.
const (
	KindTransfer  Kind = 1
	KindCall      Kind = 2
	KindStake     Kind = 4
	KindCandidate Kind = 5
)

// MaxPayload bounds the payload of any envelope.
const MaxPayload = 1024

// Envelope is one hop of a cross-shard message. (Platform, Origin, OriginTx,
// Seq) identifies the message (ID); forwarding changes only NextHop.
type Envelope struct {
	Version  uint8
	Kind     Kind
	Platform [HashSize]byte
	Origin   uint64         // shard that executed the user transaction
	OriginTx [HashSize]byte // that transaction's ID
	Seq      uint32         // position among the messages of that transaction
	Dst      uint64         // final destination shard
	NextHop  uint64         // neighbor receiving this hop
	Payload  []byte
}

// envelopeHeader is the encoded size without the payload bytes.
const envelopeHeader = 1 + 2 + HashSize + 8 + HashSize + 4 + 8 + 8 + 4

// ID is the message ID: sha256("gochainkit/shard/msg/v1\0" ‖ platform ‖
// u64 origin ‖ originTx ‖ u32 seq). Wallets derive it from the source
// transaction alone.
func (m Envelope) ID() [HashSize]byte { return MessageID(m.Platform, m.Origin, m.OriginTx, m.Seq) }

// MessageID derives the ID of message seq of transaction tx on shard origin.
func MessageID(platform [HashSize]byte, origin uint64, tx [HashSize]byte, seq uint32) [HashSize]byte {
	h := sha256.New()
	h.Write([]byte("gochainkit/shard/msg/v1\x00"))
	h.Write(platform[:])
	h.Write(binary.BigEndian.AppendUint64(nil, origin))
	h.Write(tx[:])
	h.Write(binary.BigEndian.AppendUint32(nil, seq))
	var id [HashSize]byte
	h.Sum(id[:0])
	return id
}

// Validate checks version, kind, payload and endpoints.
func (m Envelope) Validate() error {
	if m.Version != EnvelopeVersion {
		return fmt.Errorf("envelope version %d unsupported", m.Version)
	}
	if m.Origin == 0 || m.Dst == 0 || m.NextHop == 0 || m.Origin == m.Dst {
		return fmt.Errorf("envelope must leave its origin shard")
	}
	if len(m.Payload) > MaxPayload {
		return fmt.Errorf("envelope payload exceeds %d bytes", MaxPayload)
	}
	switch m.Kind {
	case KindTransfer, KindStake:
		if m.Seq != 0 {
			return fmt.Errorf("a transfer is the only message of its transaction")
		}
		_, e := DecodeTransfer(m.Payload)
		return e
	case KindCandidate:
		if m.Seq != 0 {
			return fmt.Errorf("a registration is the only message of its transaction")
		}
		_, e := DecodeRegistration(m.Payload)
		return e
	case KindCall:
		_, e := DecodeCall(m.Payload)
		return e
	case KindMembers:
		// Governance travels one parent→child edge only.
		if m.Dst>>1 != m.Origin {
			return fmt.Errorf("member change must go from a parent to its child")
		}
		_, e := DecodeMemberChange(m.Payload)
		return e
	default:
		return fmt.Errorf("envelope kind %d unknown", m.Kind)
	}
}

// Encode is the canonical big-endian layout: u8 version ‖ u16 kind ‖
// platform ‖ u64 origin ‖ originTx ‖ u32 seq ‖ u64 dst ‖ u64 nextHop ‖
// u32 len ‖ payload.
func (m Envelope) Encode() []byte {
	out := make([]byte, 0, envelopeHeader+len(m.Payload))
	out = append(out, m.Version)
	out = binary.BigEndian.AppendUint16(out, uint16(m.Kind))
	out = append(out, m.Platform[:]...)
	out = binary.BigEndian.AppendUint64(out, m.Origin)
	out = append(out, m.OriginTx[:]...)
	out = binary.BigEndian.AppendUint32(out, m.Seq)
	out = binary.BigEndian.AppendUint64(out, m.Dst)
	out = binary.BigEndian.AppendUint64(out, m.NextHop)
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
	m.Origin = binary.BigEndian.Uint64(p)
	copy(m.OriginTx[:], p[8:])
	p = p[8+HashSize:]
	m.Seq = binary.BigEndian.Uint32(p)
	p = p[4:]
	m.Dst = binary.BigEndian.Uint64(p)
	m.NextHop = binary.BigEndian.Uint64(p[8:])
	n := binary.BigEndian.Uint32(p[16:])
	if uint64(n) != uint64(len(p)-20) {
		return Envelope{}, fmt.Errorf("envelope payload length mismatch")
	}
	m.Payload = bytes.Clone(p[20:])
	return m, m.Validate()
}

// Transfer is the KindTransfer payload: credit Amount to To on Dst.
type Transfer struct {
	From, To [32]byte
	Amount   assetcap.Amount
}

// TransferSize is the encoded Transfer length.
const TransferSize = 32 + 32 + assetcap.AmountSize

// Encode is From ‖ To ‖ u128 Amount (16 bytes, big-endian).
func (t Transfer) Encode() []byte {
	out := make([]byte, 0, TransferSize)
	out = append(out, t.From[:]...)
	out = append(out, t.To[:]...)
	return t.Amount.Append(out)
}

// DecodeTransfer inverts Encode.
func DecodeTransfer(data []byte) (Transfer, error) {
	if len(data) != TransferSize {
		return Transfer{}, fmt.Errorf("invalid transfer payload")
	}
	var t Transfer
	copy(t.From[:], data)
	copy(t.To[:], data[32:])
	t.Amount, _ = assetcap.AmountFromBytes(data[64:])
	if t.Amount.IsZero() {
		return Transfer{}, fmt.Errorf("transfer amount must be positive")
	}
	return t, nil
}

// Registration is the KindCandidate payload: account From becomes a
// candidate on Dst, signing blocks as Member once elected, with bond Amount
// taken from From's balance on the origin shard. Nonce is the origin
// transaction's; Proof is the member key's consent, which Dst verifies.
type Registration struct {
	From   [32]byte
	Amount assetcap.Amount
	Nonce  uint64
	Member valcap.Member
	Proof  []byte
}

// MaxRegistrationProof bounds Proof (account.MaxCandidateProof).
const MaxRegistrationProof = 512

// Encode is From ‖ u128 Amount ‖ u64 Nonce ‖ AppendMembers([Member]) ‖
// u16 len ‖ Proof.
func (r Registration) Encode() []byte {
	out := r.Amount.Append(append(make([]byte, 0, 32+assetcap.AmountSize+8+64+2+len(r.Proof)), r.From[:]...))
	out = binary.BigEndian.AppendUint64(out, r.Nonce)
	out = AppendMembers(out, []valcap.Member{r.Member})
	out = binary.BigEndian.AppendUint16(out, uint16(len(r.Proof)))
	return append(out, r.Proof...)
}

// DecodeRegistration inverts Encode.
func DecodeRegistration(data []byte) (Registration, error) {
	const head = 32 + assetcap.AmountSize + 8
	if len(data) < head {
		return Registration{}, fmt.Errorf("invalid registration payload")
	}
	var r Registration
	copy(r.From[:], data)
	r.Amount, _ = assetcap.AmountFromBytes(data[32 : 32+assetcap.AmountSize])
	r.Nonce = binary.BigEndian.Uint64(data[32+assetcap.AmountSize:])
	ms, rest, err := ReadMembers(data[head:])
	if err != nil || len(ms) != 1 || len(rest) < 2 {
		return Registration{}, fmt.Errorf("invalid registration payload")
	}
	n := int(binary.BigEndian.Uint16(rest))
	if n == 0 || n > MaxRegistrationProof || len(rest) != 2+n {
		return Registration{}, fmt.Errorf("registration needs the member key's proof (1..%d bytes)", MaxRegistrationProof)
	}
	if r.Amount.IsZero() || r.Nonce == 0 {
		return Registration{}, fmt.Errorf("registration needs a positive bond and nonce")
	}
	r.Member, r.Proof = ms[0], bytes.Clone(rest[2:])
	return r, nil
}

// Call is the KindCall payload: call Input (a contract EncodeCall value) on
// the contract with address Contract on Dst, with Gas as its budget. The
// source runtime fills Contract with the sending contract's own address and
// has charged Gas to the sending transaction.
type Call struct {
	Contract [32]byte
	Gas      uint64
	Input    []byte
}

// MaxCallsPerTransaction bounds the calls one transaction sends (Seq).
const MaxCallsPerTransaction = 16

// callHeader is the encoded Call size without the input.
const callHeader = 32 + 8

// Encode is Contract ‖ u64 Gas ‖ Input.
func (c Call) Encode() []byte {
	out := make([]byte, 0, callHeader+len(c.Input))
	out = append(out, c.Contract[:]...)
	out = binary.BigEndian.AppendUint64(out, c.Gas)
	return append(out, c.Input...)
}

// DecodeCall inverts Encode.
func DecodeCall(data []byte) (Call, error) {
	if len(data) <= callHeader {
		return Call{}, fmt.Errorf("invalid call payload")
	}
	var c Call
	copy(c.Contract[:], data)
	c.Gas = binary.BigEndian.Uint64(data[32:])
	c.Input = bytes.Clone(data[callHeader:])
	if c.Gas == 0 {
		return Call{}, fmt.Errorf("call gas must be positive")
	}
	return c, nil
}

// OutRoot commits the complete ordered list a block of source at global slot
// sends to nextHop: sha256("gochainkit/shard/out/v2\0" ‖ platform ‖
// u64 source ‖ u64 slot ‖ u64 nextHop ‖ u32 count ‖ (u32 len ‖ envelope)*).
// The empty list has a root too; the block hash is not an input.
func OutRoot(platform [HashSize]byte, source uint64, slot uint64, nextHop uint64, msgs []Envelope) []byte {
	h := sha256.New()
	h.Write([]byte("gochainkit/shard/out/v2\x00"))
	h.Write(platform[:])
	var n [28]byte
	binary.BigEndian.PutUint64(n[0:], source)
	binary.BigEndian.PutUint64(n[8:], slot)
	binary.BigEndian.PutUint64(n[16:], nextHop)
	binary.BigEndian.PutUint32(n[24:], uint32(len(msgs)))
	h.Write(n[:])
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
func VerifyList(platform [HashSize]byte, source uint64, slot uint64, dst uint64, root []byte, msgs []Envelope) error {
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

// Table builds a dense activation table for shards 1..len(activation):
// shard i+1 activates at activation[i] with genesis[i] (genesis may be nil).
func Table(activation []uint64, genesis []core.ID) map[uint64]Chain {
	out := make(map[uint64]Chain, len(activation))
	for i, a := range activation {
		c := Chain{Activation: a}
		if i < len(genesis) {
			c.Genesis = genesis[i]
		}
		out[uint64(i+1)] = c
	}
	return out
}

// WorstInbound is the worst-case number of transfers shard id must consume
// per slot once every shard of t is active: the sum of its edge limits.
// Saturates at MaxUint64.
func WorstInbound(t map[uint64]Chain, pairs uint64, id uint64) uint64 {
	all := make(map[uint64]Chain, len(t))
	for k := range t {
		all[k] = Chain{}
	}
	l := &Layout{Shard: id, Delay: 1, PairMessages: pairs, Chains: all}
	var total uint64
	for d := range Directions {
		if e := l.Edge(0, d); e.State != Absent {
			s, c := bits.Add64(total, e.Limit, 0)
			if c != 0 {
				return ^uint64(0)
			}
			total = s
		}
	}
	return total
}
