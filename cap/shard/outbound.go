package shard

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"maps"
	"math/bits"
	"slices"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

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

// TopologyBinaryTree uses one-based heap numbering. ID zero is single-chain only.
const TopologyBinaryTree = "binary-tree/v1"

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
	// Chains is mutable configuration only. Freeze moves it into a private
	// snapshot for execution. The sparse activation table contains every shard that exists or is
	// scheduled, keyed by its one-based ID. A shard absent here does not
	// exist. Every non-root entry's parent is present and activates no later.
	Chains   map[uint64]Chain
	snapshot *TopologySnapshot
}

// Chain is one entry of the activation table.
type Chain struct {
	// Activation is the global slot at which the shard starts (its local
	// height 0); initial shards use 0.
	Activation uint64
	// Genesis is the shard's genesis block ID; required for the neighbors
	// of Shard, whose first references may point at it.
	Genesis core.ID
	// ParentBlock is the parent chain's canonical block at Activation-K.
	ParentBlock   core.ID
	Authorization core.ID `json:",omitempty" cbor:",omitempty"`
}

// Clone copies mutable configuration and shares only frozen snapshots.
func (l *Layout) Clone() *Layout {
	out := *l
	out.Chains = maps.Clone(l.Chains)
	return &out
}
func (l *Layout) table() map[uint64]Chain {
	if l.snapshot != nil {
		return l.snapshot.chains
	}
	return l.Chains
}

// Freeze detaches the execution layout from its mutable configuration.
func (l *Layout) Freeze() *Layout {
	out := *l
	if out.snapshot == nil {
		out.snapshot = NewTopologySnapshot(l.Chains)
	}
	out.Chains = nil
	return &out
}
func (l *Layout) SameTopology(other *Layout) bool {
	if l.snapshot != nil || other.snapshot != nil {
		return l.snapshot == other.snapshot
	}
	return maps.Equal(l.Chains, other.Chains)
}
func (l *Layout) ParentBlock(id uint64) core.ID { return l.table()[id].ParentBlock }
func (l *Layout) Start(id uint64) uint64        { return l.table()[id].Activation }

// Activation returns the activation slot of shard id.
func (l *Layout) Activation(id uint64) (uint64, bool) {
	c, ok := l.table()[id]
	return c.Activation, ok
}

// Genesis returns the genesis block ID of shard id.
func (l *Layout) Genesis(id uint64) core.ID { return l.table()[id].Genesis }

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
	if _, ok := l.table()[l.Shard]; !ok {
		return fmt.Errorf("shard layout: shard %d missing from the activation table", l.Shard)
	}
	if e := ValidateTable(l.table()); e != nil {
		return e
	}
	for d := range Directions {
		n, ok := l.neighbor(d)
		if ok && len(l.table()[n].Genesis) != HashSize {
			return fmt.Errorf("shard layout: neighbor %d genesis must be %d bytes", n, HashSize)
		}
	}
	return nil
}

// Binding is the canonical encoding of the consensus part of the layout.
func (l *Layout) Binding() []byte {
	out := []byte("gochainkit/shard/layout/v1\x00" + TopologyBinaryTree + "\x00")
	out = append(out, l.Platform[:]...)
	out = binary.BigEndian.AppendUint32(out, HeaderVersion)
	out = binary.BigEndian.AppendUint64(out, l.Shard)
	out = binary.BigEndian.AppendUint64(out, l.Delay)
	out = binary.BigEndian.AppendUint64(out, l.PairMessages)
	self := l.table()[l.Shard]
	out = binary.BigEndian.AppendUint64(out, self.Activation)
	if self.Authorization != "" {
		out = append(out, "/batchbft/r2/"...)
		out = append(out, self.Authorization...)
	}
	return out
}

func (l *Layout) neighbor(d int) (uint64, bool) {
	n, ok := Neighbor(l.Shard, d)
	if !ok {
		return 0, false
	}
	_, ok = l.table()[n]
	return n, ok
}

// Slot maps a local height of Shard to its global slot.
func (l *Layout) Slot(height uint64) (uint64, error) {
	s, carry := bits.Add64(height, l.table()[l.Shard].Activation, 0)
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
	self, other := l.table()[l.Shard].Activation, l.table()[n].Activation
	if !ok || slot < self || slot < other {
		return Edge{}
	}
	e := Edge{State: Early, Neighbor: n, Start: max(self, other)}
	if slot-e.Start >= l.Delay || d == Parent && slot-other >= l.Delay {
		e.State, e.Target = Referencing, slot-l.Delay
	}
	e.Limit = l.limit(slot, d, n)
	return e
}

// FirstReference identifies references without a predecessor on this edge.
func (l *Layout) FirstReference(d int, e Edge) bool {
	return e.Target == e.Start && (d != Parent || l.Start(l.Shard) == 0)
}

func (l *Layout) active(i uint64, slot uint64) bool {
	c, ok := l.table()[i]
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
// PreparedMessage owns the decoded call. Its metadata contains no second
// copy of the wire payload. Only the VM boundary needs a mutable input.
type PreparedMessage struct {
	meta Envelope
	call Call
	id   [HashSize]byte
}

func PrepareMessages(ms []Envelope) ([]PreparedMessage, error) {
	out := make([]PreparedMessage, len(ms))
	for i, m := range ms {
		c, err := DecodeCall(m.Payload)
		if err != nil {
			return nil, err
		}
		m.Payload = nil
		out[i] = PreparedMessage{meta: m, call: c, id: m.ID()}
	}
	return out, nil
}
func (p PreparedMessage) ID() [HashSize]byte       { return p.id }
func (p PreparedMessage) Target() assetcap.Address { return p.call.Contract }
func (p PreparedMessage) Unpack() (Envelope, Call) {
	c := p.call
	c.Input = bytes.Clone(c.Input)
	return p.meta, c
}

type Block struct {
	// Output is private to this execution, never shared by input cache entries.
	Output         *OutputBuilder
	Layout         *Layout
	Slot           uint64
	Inputs         []PreparedMessage
	ParentSnapshot []byte
	ParentRef      core.ID
	// Producer is the member ID that signed the block, nil for a placeholder
	// block (Placeholder) and for drafts that are not built yet; View is the
	// header's view. Elections reward producers and count the slots an
	// placeholder block took from the scheduled member (validator-election.md §5).
	Producer    []byte
	View        uint64
	Placeholder bool `json:"Placeholder"`
}

// BlockContext is implemented by execution contexts of sharded blocks. Models
// credit every Credits entry before the block's own transactions, also in
// blocks without transactions, and route their outbound messages with Layout
// at Slot.
type BlockContext interface {
	ShardBlock() *Block
}

// Message envelope (cross-shard.md D9).

// EnvelopeVersion identifies the execution context, not a wire field.
const EnvelopeVersion = 1

const HeaderVersion = 1

// MaxPayload bounds the payload of any envelope.
const MaxPayload = 1024

// Envelope is one hop of a cross-shard message. (Platform, Origin, OriginTx,
// Seq) identifies the message (ID); forwarding changes only NextHop.
type Envelope struct {
	Version  uint8
	Platform [HashSize]byte
	Origin   uint64         // shard that executed this send
	OriginTx [HashSize]byte // transaction ID or parent message ID
	Seq      uint32         // send position within that transaction or inbound call
	Dst      uint64         // final destination shard
	NextHop  uint64         // neighbor receiving this hop
	Payload  []byte
}

// envelopeHeader is the encoded size without the payload bytes.
const envelopeHeader = 8 + HashSize + 4 + 8 + 4

// ID is the message ID: sha256("gochainkit/shard/msg/v1\0" ‖ platform ‖
// u64 origin ‖ originTx ‖ u32 seq). Derived calls use the parent message as originTx.
func (m Envelope) ID() [HashSize]byte { return MessageID(m.Platform, m.Origin, m.OriginTx, m.Seq) }

// MessageID derives the ID of message seq of transaction or parent tx on shard origin.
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

// Validate checks version, call payload and endpoints.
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
	if m.Seq >= MaxCallsPerTransaction {
		return fmt.Errorf("message sequence exceeds transaction limit")
	}
	return validateCall(m.Payload)
}

// WireMessage is invariant across hops. Layout v1 fixes the codec; platform
// comes from the chain and routing depends on the current sending shard.
type WireMessage struct {
	Origin   uint64
	OriginTx [HashSize]byte
	Seq      uint32
	Dst      uint64
	Payload  []byte
}

func (m Envelope) Encode() []byte {
	return WireMessage{m.Origin, m.OriginTx, m.Seq, m.Dst, m.Payload}.Encode()
}

func (m WireMessage) Encode() []byte {
	out := make([]byte, 0, envelopeHeader+len(m.Payload))

	out = binary.BigEndian.AppendUint64(out, m.Origin)
	out = append(out, m.OriginTx[:]...)
	out = binary.BigEndian.AppendUint32(out, m.Seq)
	out = binary.BigEndian.AppendUint64(out, m.Dst)
	out = binary.BigEndian.AppendUint32(out, uint32(len(m.Payload)))
	return append(out, m.Payload...)
}

// DecodeEnvelope restores the hop context. Receipt readers use the original
// sender (sender=0); neighbor readers supply the actual upstream shard.
func checkEnvelopeLength(data []byte) error {
	if len(data) < envelopeHeader || len(data) > envelopeHeader+MaxPayload || uint64(binary.BigEndian.Uint32(data[52:])) != uint64(len(data)-envelopeHeader) {
		return fmt.Errorf("invalid message length")
	}
	return nil
}

// ValidateRoute checks transport framing and direction without materializing
// an envelope or copying its payload. Execution decodes the ordered input.
func ValidateRoute(data []byte, sender, hop uint64) error {
	if err := checkEnvelopeLength(data); err != nil {
		return err
	}
	dst := binary.BigEndian.Uint64(data[44:])
	origin := binary.BigEndian.Uint64(data)
	if origin == 0 || dst == 0 || origin == dst || hop == 0 || NextHop(sender, dst) != hop || binary.BigEndian.Uint32(data[40:]) >= MaxCallsPerTransaction {
		return fmt.Errorf("invalid message route or sequence")
	}
	return validateCall(data[envelopeHeader:])
}
func DecodeEnvelope(data []byte, platform [HashSize]byte, sender uint64) (Envelope, error) {
	if err := checkEnvelopeLength(data); err != nil {
		return Envelope{}, err
	}
	m := Envelope{Version: EnvelopeVersion, Platform: platform, Origin: binary.BigEndian.Uint64(data), Seq: binary.BigEndian.Uint32(data[40:]), Dst: binary.BigEndian.Uint64(data[44:]), Payload: bytes.Clone(data[envelopeHeader:])}
	copy(m.OriginTx[:], data[8:40])
	if sender == 0 {
		sender = m.Origin
	}
	m.NextHop = NextHop(sender, m.Dst)
	return m, m.Validate()
}

// Transfer is a binary system method argument: credit Amount to To on Dst.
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

// Call is the only message body. From is assigned by the source runtime.
type Call struct {
	From     [32]byte
	Contract [32]byte
	Gas      uint64
	Input    []byte
}

// MaxCallsPerTransaction bounds the calls one transaction sends (Seq).
const MaxCallsPerTransaction = 16

// callHeader is the encoded Call size without the input.
const callHeader = 64 + 8

// MaxCallInput is the space left for encoded arguments and method in a call.
const MaxCallInput = MaxPayload - callHeader

// Encode is From ‖ Contract ‖ u64 Gas ‖ Input.
func (c Call) Encode() []byte {
	out := make([]byte, 0, callHeader+len(c.Input))
	out = append(out, c.From[:]...)
	out = append(out, c.Contract[:]...)
	out = binary.BigEndian.AppendUint64(out, c.Gas)
	return append(out, c.Input...)
}

// DecodeCall inverts Encode.
func validateCall(data []byte) error {
	if len(data) <= callHeader {
		return fmt.Errorf("invalid call payload")
	}
	if [32]byte(data) == ([32]byte{}) || [32]byte(data[32:]) == ([32]byte{}) {
		return fmt.Errorf("call needs source and target contracts")
	}
	return nil
}
func DecodeCall(data []byte) (Call, error) {
	if err := validateCall(data); err != nil {
		return Call{}, err
	}
	var c Call
	copy(c.From[:], data)
	copy(c.Contract[:], data[32:])
	c.Gas = binary.BigEndian.Uint64(data[64:])
	c.Input = bytes.Clone(data[callHeader:])

	return c, nil
}

// OutputBuilder validates each outgoing hop before encoding. The same
// immutable bytes feed the receipt and the direction bucket.
type OutputBuilder struct {
	counts map[pair]uint64
	sizes  [Directions]uint64
	Lists  [Directions][][]byte
}

func (b *OutputBuilder) direction(l *Layout, slot uint64, m Envelope) (int, error) {
	if b.counts == nil {
		b.counts = make(map[pair]uint64)
	}
	if e := m.Validate(); e != nil {
		return 0, e
	}
	if m.Platform != l.Platform {
		return 0, fmt.Errorf("envelope of another platform")
	}
	if e := l.checkHop(m, l.Shard, m.NextHop, slot); e != nil {
		return 0, e
	}
	if e := countPair(b.counts, m, l.PairMessages); e != nil {
		return 0, e
	}
	d := -1
	for i := range Directions {
		if e := l.Edge(slot, i); e.State != Absent && e.Neighbor == m.NextHop {
			d = i
			if b.sizes[i] == e.Limit {
				return 0, fmt.Errorf("messages to shard %d exceed %d per slot", m.NextHop, e.Limit)
			}
		}
	}
	if d < 0 {
		return 0, fmt.Errorf("next hop %d is not a live neighbor of shard %d at slot %d", m.NextHop, l.Shard, slot)
	}
	b.sizes[d]++
	return d, nil
}
func (b *OutputBuilder) Append(l *Layout, slot uint64, m Envelope) ([]byte, error) {
	d, err := b.direction(l, slot, m)
	if err != nil {
		return nil, err
	}
	raw := m.Encode()
	b.Lists[d] = append(b.Lists[d], raw)
	return raw, nil
}

func (l *Layout) Outputs(slot uint64, msgs []Envelope) ([Directions][]Envelope, error) {
	var out [Directions][]Envelope
	var b OutputBuilder
	for _, m := range msgs {
		d, err := b.direction(l, slot, m)
		if err != nil {
			return out, err
		}
		out[d] = append(out[d], m)
	}
	return out, nil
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

func (l *Layout) launchTable() map[uint64]Chain {
	if l.snapshot != nil && l.snapshot.scheduled != nil {
		return l.snapshot.scheduled
	}
	return l.table()
}

// LaunchSlot includes registrations still waiting for their genesis parent.
func (l *Layout) LaunchSlot(id uint64) uint64 { return l.launchTable()[id].Activation }

// Launches returns the ordered creation instructions committed at this
// slot. The finalized registry fixes the route and schedule. Each hop
// consumes the preceding hop's block through its mandatory parent link.
func (l *Layout) Launches(slot uint64) []uint64 {
	var ids []uint64
	for id, c := range l.launchTable() {
		if c.Activation == 0 || slot > c.Activation {
			continue
		}
		at := c.Activation
		for node := id >> 1; node != 0; node >>= 1 {
			if node == l.Shard {
				if slot == at {
					ids = append(ids, id)
				}
				break
			}
			if at < l.Delay || at-slot < l.Delay {
				break
			}
			at -= l.Delay
		}
	}
	slices.Sort(ids)
	return ids
}

func (l *Layout) Authorization(id uint64) core.ID { return l.table()[id].Authorization }
