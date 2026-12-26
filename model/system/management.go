package system

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"slices"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
)

// Root shard management contract (2026-12-16-architecture.md §4 创建分片).
//
// The root reserves an ID and schedules a launch after notice and relay.
// Only the parent supplies the live roster, via its verified header.

// RootShard is the only shard that executes management transactions.
const RootShard = 1

// MaxShardMembers bounds the member list of a creation request.
const MaxShardMembers = 64

// CreateShard is the payload of "CreateShard".
type CreateShard struct {
	// Parent is the eligible shard that receives the new child.
	Parent uint64
	// Right selects the right child 2·Parent+1, else the left 2·Parent.
	Right bool `json:",omitempty"`
	// Activation is the global slot of the new shard's genesis.
	Activation uint64
	// Members must be empty. Reject legacy requests with explicit keys.
	Members []shardcap.ShardMember
}

// Child returns the ID the request creates, or an error when Parent is zero
// or its children are not representable (Parent ≥ 2^63, depth 63).
func (c CreateShard) Child() (uint64, error) {
	if c.Parent == 0 {
		return 0, fmt.Errorf("shard 0 has no children")
	}
	d := shardcap.Left
	if c.Right {
		d = shardcap.Right
	}
	id, ok := shardcap.Neighbor(c.Parent, d)
	if !ok {
		return 0, fmt.Errorf("shard %d is at the maximum depth: its children overflow uint64", c.Parent)
	}
	return id, nil
}

func (c *CreateShard) checkShape() error {
	if c == nil {
		return fmt.Errorf("shard creation payload required")
	}
	if _, err := c.Child(); err != nil {
		return err
	}
	if len(c.Members) != 0 {
		return fmt.Errorf("created shards inherit members from their parent")
	}
	return nil
}

// Management configures the root management contract. It is consensus: the
// binding enters the root genesis. Initial lists the shards of the platform
// genesis (activation slot per ID) and Keys binds the original keys.
type Management struct {
	CheckpointSlots uint64 `json:",omitempty"`
	// BatchBFTHandoff selects the r2 registration and startup rules.
	BatchBFTHandoff bool `json:",omitempty"`
	Governor        assetcap.Address
	CreateFee       assetcap.Amount
	PublicitySlots  uint64
	// Members is the required member count of a created shard.
	Members int
	// PairMessages and MaxInbound bound the grown topology like the manifest.
	PairMessages, MaxInbound uint64
	MaxShards                uint64
	// LastSlot is the largest slot representable by the platform clock.
	LastSlot uint64 `json:",string"`
	Initial  map[uint64]uint64
	Keys     [][]byte
}

func (m *Management) checkpoint() uint64 {
	if m.CheckpointSlots == 0 {
		return shardcap.LegacyCheckpointSlots
	}
	return m.CheckpointSlots
}

func (m *Management) Validate() error {
	if m.BatchBFTHandoff && (m.Members != shardcap.MaxCommitteeMembers || m.PublicitySlots < m.checkpoint() || m.checkpoint() < 2 || m.checkpoint() > shardcap.MaxCheckpointSlots) {
		return fmt.Errorf("BatchBFT requires 21 members and a valid checkpoint covered by notice")
	}
	if m.CreateFee.IsZero() || m.PublicitySlots == 0 || m.Members <= 0 || m.Members > MaxShardMembers || m.PairMessages == 0 || m.MaxInbound == 0 || m.MaxShards == 0 {
		return fmt.Errorf("invalid shard management configuration")
	}
	t := map[uint64]shardcap.Chain{}
	for id, a := range m.Initial {
		t[id] = shardcap.Chain{Activation: a}
	}
	return shardcap.ValidateTable(t)
}

func (m *Management) Binding() string {
	ids := make([]uint64, 0, len(m.Initial))
	for id := range m.Initial {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	keys := slices.Clone(m.Keys)
	slices.SortFunc(keys, bytes.Compare)
	h := sha256.New()
	if m.BatchBFTHandoff {
		if m.checkpoint() == shardcap.LegacyCheckpointSlots {
			// Preserve the original domain for the implicit batch size. K is bound by the platform.
			h.Write([]byte("parent-notice/v2/21/24/120\x00"))
		} else {
			fmt.Fprintf(h, "parent-notice/v3/21/%d\x00", m.checkpoint())
		}
	} else {
		h.Write([]byte("parent-notice/v1\x00"))
	}
	h.Write(binary.BigEndian.AppendUint64(nil, m.LastSlot))
	h.Write(m.Governor[:])
	fmt.Fprintf(h, "%s/%d/%d/%d/%d/%d/", m.CreateFee, m.PublicitySlots, m.Members, m.PairMessages, m.MaxInbound, m.MaxShards)
	for _, id := range ids {
		fmt.Fprintf(h, "%d@%d,", id, m.Initial[id])
	}
	for _, k := range keys {
		h.Write(k)
	}
	return hex.EncodeToString(h.Sum(nil))
}

const (
	registryPrefix = "shard/registry/"
	topologyKey    = "shard/topology"
)

func registryKey(id uint64) string {
	return registryPrefix + string(binary.BigEndian.AppendUint64(nil, id))
}

// topology is the registered part of the activation table: (id, activation)
// pairs ascending by ID, kept as one value so execution can check capacity.
func readTopology(ctx context.Context, g getter) (map[uint64]uint64, error) {
	data, ok, err := g.Get(ctx, topologyKey)
	if err != nil || !ok {
		return map[uint64]uint64{}, err
	}
	return decodeTopology(data)
}

func decodeTopology(data []byte) (map[uint64]uint64, error) {
	if len(data)%16 != 0 {
		return nil, fmt.Errorf("corrupt shard topology")
	}
	out := make(map[uint64]uint64, len(data)/16)
	for i := 0; i < len(data); i += 16 {
		out[binary.BigEndian.Uint64(data[i:])] = binary.BigEndian.Uint64(data[i+8:])
	}
	return out, nil
}

func encodeTopology(t map[uint64]uint64) []byte {
	ids := make([]uint64, 0, len(t))
	for id := range t {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]byte, 0, 16*len(ids))
	for _, id := range ids {
		out = binary.BigEndian.AppendUint64(out, id)
		out = binary.BigEndian.AppendUint64(out, t[id])
	}
	return out
}

// checkManagementKind applies the stateless authority rule: only the root
// shard's management contract creates shards.
func (e *Engine) checkManagementKind(t Invocation) error {
	if !t.spec.policy.Has(CreationCheck | GovernorOnly) {
		return nil
	}
	if e.shard == nil {
		return fmt.Errorf("shard creation on an unsharded chain")
	}
	if *t.Shard != RootShard {
		return fmt.Errorf("only the root shard management contract creates shards, not shard %d", *t.Shard)
	}
	if e.shard.ID == RootShard && e.shard.Management == nil {
		return fmt.Errorf("root shard has no management contract")
	}
	if t.spec.policy.Has(GovernorOnly) && e.shard.ID == RootShard {
		a := e.shard.Management.Governor
		if a == (assetcap.Address{}) || a != t.Sender() {
			return fmt.Errorf("unauthorized root governance call")
		}
	}
	return nil
}

// createShard executes one creation request on the root at global slot.
func (e *Engine) createShard(ctx context.Context, st store, tx core.Transaction, t Invocation, b *shardcap.Block) ([]byte, assetcap.Amount, error) {
	reject := func(d core.TransactionDisposition, f string, a ...any) ([]byte, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf(f, a...)}
	}
	if b == nil {
		return reject(core.TransactionRejected, "shard creation outside a sharded root block")
	}
	sender := t.Sender()
	c := t.Creation()
	if err := e.checkCreate(ctx, st, t.Amount(), c, b); err != nil {
		return reject(core.TransactionRejected, "%w", err)
	}
	id, _ := c.Child()
	topo, err := readTopology(ctx, st)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	topo[id] = c.Activation
	r := shardcap.Registration{ID: id, Parent: c.Parent, Activation: c.Activation, Requester: sender, Burned: t.Amount(), Slot: b.Slot, Tx: []byte(tx.ID())}
	if e.shard.Management.BatchBFTHandoff {
		r.Sequence = uint64(len(topo))
	}
	data, err := wirecodec.Marshal(r)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	writes := map[string][]byte{registryKey(id): data, topologyKey: encodeTopology(topo)}
	for _, k := range slices.Sorted(maps.Keys(writes)) {
		if err := st.Set(ctx, k, writes[k]); err != nil {
			return nil, assetcap.Amount{}, err
		}
	}
	// Fee and creation amount are both burned.
	return binary.BigEndian.AppendUint64(nil, id), t.Amount(), nil
}

// ErrShardExists reports a creation request for a registered ID.
var ErrShardExists = errors.New("shard already exists or is scheduled")

// checkCreate applies the stateful creation rules at global slot.
func (e *Engine) checkCreate(ctx context.Context, g getter, amount assetcap.Amount, c *CreateShard, b *shardcap.Block) error {
	if b == nil || b.Layout == nil {
		return fmt.Errorf("root block layout required")
	}
	slot := b.Slot
	m := e.shard.Management
	if c == nil {
		return fmt.Errorf("shard creation payload required")
	}
	frame, ok := g.(scopedStore)
	if !ok || frame.fee == nil {
		return errScope
	}
	fee, err := frame.fee(ctx)
	if err != nil {
		return err
	}
	if amount.Less(fee) {
		return fmt.Errorf("creation amount %s below the platform's %s", amount, fee)
	}
	id, err := c.Child()
	if err != nil {
		return err
	}
	topo, err := readTopology(ctx, g)
	if err != nil {
		return err
	}
	activation := func(s uint64) (uint64, bool) {
		if a, ok := m.Initial[s]; ok {
			return a, true
		}
		a, ok := topo[s]
		return a, ok
	}
	parentSlot, exists := activation(c.Parent)
	if _, initial := m.Initial[c.Parent]; initial {
		exists = parentSlot <= slot
	} else if exists {
		// Registration reserves the ID immediately. Eligibility depends on
		// notice at the root, independently of the scheduled launch.
		raw, found, err := g.Get(ctx, registryKey(c.Parent))
		if err != nil {
			return err
		}
		var parent shardcap.Registration
		if !found || wirecodec.Unmarshal(raw, &parent) != nil || parent.ID != c.Parent || parent.Activation != parentSlot {
			return fmt.Errorf("corrupt registration of shard %d", c.Parent)
		}
		exists = slot >= parent.Slot && slot-parent.Slot >= m.PublicitySlots
	}
	if !exists {
		return fmt.Errorf("parent shard %d is not active at slot %d or still under notice", c.Parent, slot)
	}
	if _, ok := activation(id); ok {
		return fmt.Errorf("shard %d: %w", id, ErrShardExists)
	}
	least, carry := bits.Add64(slot, m.PublicitySlots, 0)
	if carry != 0 || c.Activation != 0 && c.Activation < least {
		return fmt.Errorf("activation slot %d inside the publicity period (earliest %d)", c.Activation, least)
	}
	if uint64(len(m.Initial)+len(topo)) >= m.MaxShards {
		return fmt.Errorf("platform already has %d shards", m.MaxShards)
	}
	// Each hop consumes the preceding shard's block exactly K slots later.
	// A dynamic parent must have installed its own roster before forwarding.
	k := b.Layout.Delay
	if !m.BatchBFTHandoff && m.Members > shardcap.MaxMembers {
		return fmt.Errorf("unsupported snapshot size %d", m.Members)
	}
	if m.BatchBFTHandoff && (m.Members != shardcap.MaxCommitteeMembers || m.PublicitySlots < m.checkpoint() || k < m.checkpoint()) {
		return fmt.Errorf("BatchBFT requires 21 members and a checkpoint covered by both K and notice")
	}
	if k == 0 || k > ^uint64(0)/64 {
		return fmt.Errorf("invalid creation delay")
	}
	if c.Activation != 0 && c.Activation < parentSlot {
		return fmt.Errorf("child activation precedes parent slot %d", parentSlot)
	}
	first, overflow := bits.Add64(least, uint64(bits.Len64(c.Parent)-1)*k, 0)
	if overflow != 0 {
		return fmt.Errorf("creation route overflows")
	}
	if parentSlot != 0 {
		ready, overflow := bits.Add64(parentSlot, 3*k, 0)
		if overflow != 0 {
			return fmt.Errorf("parent startup overflows")
		}
		first = max(first, ready)
	}
	c.Activation = max(first, c.Activation, k)
	if c.Activation >= ^uint64(0)-2*k || m.LastSlot != 0 && c.Activation+2*k >= m.LastSlot {
		return fmt.Errorf("startup slot overflows")
	}
	table := map[uint64]shardcap.Chain{id: {Activation: c.Activation}}
	for s, a := range m.Initial {
		table[s] = shardcap.Chain{Activation: a}
	}
	for s, a := range topo {
		table[s] = shardcap.Chain{Activation: a}
	}
	if err := shardcap.ValidateTable(table); err != nil {
		return err
	}
	for s := range table {
		if load := shardcap.WorstInbound(table, m.PairMessages, s); load > m.MaxInbound {
			return fmt.Errorf("shard %d would exceed the inbound capacity (%d > %d)", s, load, m.MaxInbound)
		}
	}
	return nil
}

// ReadRegistrations returns every shard the root management contract has
// registered in state s, in BatchBFT execution order or legacy ID order.
func ReadRegistrations(ctx context.Context, s core.StateReader) ([]shardcap.Registration, error) {
	data, err := s.Get(ctx, []byte(topologyKey))
	if replication.OnlyMissing(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	topo, err := decodeTopology(data)
	if err != nil {
		return nil, err
	}
	ids := make([]uint64, 0, len(topo))
	for id := range topo {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]shardcap.Registration, 0, len(ids))
	for _, id := range ids {
		raw, err := s.Get(ctx, []byte(registryKey(id)))
		if err != nil {
			return nil, fmt.Errorf("registration of shard %d: %w", id, err)
		}
		var r shardcap.Registration
		if err := wirecodec.Unmarshal(raw, &r); err != nil || r.ID != id || r.Activation != topo[id] {
			return nil, fmt.Errorf("corrupt registration of shard %d", id)
		}
		out = append(out, r)
	}
	if slices.ContainsFunc(out, func(r shardcap.Registration) bool { return r.Sequence != 0 }) {
		slices.SortFunc(out, func(a, b shardcap.Registration) int { return cmp.Compare(a.Sequence, b.Sequence) })
		for i, r := range out {
			if r.Sequence != uint64(i+1) || i > 0 && r.Slot < out[i-1].Slot {
				return nil, fmt.Errorf("invalid root registration sequence")
			}
		}
	}
	return out, nil
}

// CreatedShard returns the ID a creation receipt registered.
func CreatedShard(receipt []byte) (uint64, bool) {
	r, err := execution.DecodeReceipt(receipt)
	if err != nil || r.Status != "success" || r.Contract != fmt.Sprintf("contract_%x", ShardManager.Address()) || len(r.Output) != 8 {
		return 0, false
	}
	return binary.BigEndian.Uint64(r.Output), true
}

// ShardRegistry serves the root registry query (GET /v1/shards/registry):
// the registrations in s, or core.ErrNotFound off the root management chain.
func (e *Engine) ShardRegistry(ctx context.Context, s core.StateReader) ([]shardcap.Registration, error) {
	if e.shard == nil || e.shard.Management == nil {
		return nil, core.ErrNotFound
	}
	r, err := ReadRegistrations(ctx, s)
	if r == nil {
		r = []shardcap.Registration{}
	}
	return r, err
}

var managerMethods = map[string]definition{
	"CreateShard":  define[CreatePayload](4, runManager, CreationCheck),
	"GetCreateFee": define[noArgs](1, runRead, View),
	"GetShard":     define[uint64](2, runRead, View|Traversal|Indexed),
	"ListShards":   define[noArgs](3, runRead, View|Traversal),
}

func runManager(ctx context.Context, e *Engine, c *execution.Context, t Invocation, r execution.Result) (execution.Result, error) {
	var err error
	r.Receipt.Output, r.Burn, err = e.createShard(ctx, c.Store, c.Tx, t, c.Block)
	return r, err
}

// applyLaunches binds each relay to the actual upstream block. No user
// call can originate, redirect or replay these scheduled system inputs.
func (e *Engine) applyLaunches(ctx context.Context, st store, b *shardcap.Block) error {
	for _, id := range b.Layout.Launches(b.Slot) {
		h := b.Layout.LaunchSlot(id)
		var origin []byte
		if b.Layout.Shard == RootShard {
			raw, ok, err := st.Get(ctx, registryKey(id))
			if err != nil {
				return err
			}
			var r shardcap.Registration
			if !ok || wirecodec.Unmarshal(raw, &r) != nil || r.ID != id || r.Activation != h || r.Slot > b.Slot || e.shard.Management == nil || b.Slot-r.Slot < e.shard.Management.PublicitySlots {
				return fmt.Errorf("invalid launch of shard %d", id)
			}
			origin = r.Tx
		} else {
			if len(b.ParentRef) != 32 || b.ParentRef == core.ID(make([]byte, 32)) {
				return shardcap.ErrUnavailable
			}
			origin = []byte(b.ParentRef)
		}
		key := "shard/launch/" + string(binary.BigEndian.AppendUint64(nil, id))
		if err := st.Set(ctx, key, append(binary.BigEndian.AppendUint64(nil, h), origin...)); err != nil {
			return err
		}
	}
	return nil
}
