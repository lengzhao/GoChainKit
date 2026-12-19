package system

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"slices"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/model/execution"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
)

// Root shard management contract (2026-12-16-architecture.md §4 创建分片).
//
// A "CreateShard" transaction asks the root shard to register a new child
// of an active parent. The root alone executes it: it burns Amount (at least
// CreateFee), checks that the target ID is free and representable, that the
// parent is active at the current slot, that the activation slot leaves at
// least PublicitySlots of notice, that the members are well formed and that
// the grown topology stays within capacity. The registration is written to
// root state; nodes adopt it from there into their topology (shard.Manifest
// Register). The topology never enters a signing domain: existing chains keep
// their genesis, signatures and transaction IDs.

// RootShard is the only shard that executes management transactions.
const RootShard = 1

// MaxShardMembers bounds the member list of a creation request.
const MaxShardMembers = 64

// CreateShard is the payload of "CreateShard".
type CreateShard struct {
	// Parent is the active shard that receives the new child.
	Parent uint64
	// Right selects the right child 2·Parent+1, else the left 2·Parent.
	Right bool `json:",omitempty"`
	// Activation is the global slot of the new shard's genesis.
	Activation uint64
	// Members is the new shard's PoA roster in schedule order.
	Members []ShardMember
}

// ShardMember is one member of a created shard.
type ShardMember struct {
	ID  string
	Key []byte // 32-byte ed25519/gck-domain-v1 public key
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

func (c *CreateShard) clone() *CreateShard {
	if c == nil {
		return nil
	}
	out := *c
	out.Members = make([]ShardMember, len(c.Members))
	for i, m := range c.Members {
		out.Members[i] = ShardMember{ID: m.ID, Key: bytes.Clone(m.Key)}
	}
	return &out
}

// checkShape is the stateless part: membership format and a representable
// child. Platform rules (member count, key reuse) are checked on execution.
func (c *CreateShard) checkShape() error {
	if c == nil {
		return fmt.Errorf("shard creation payload required")
	}
	if _, err := c.Child(); err != nil {
		return err
	}
	if c.Activation == 0 {
		return fmt.Errorf("created shards activate after slot 0")
	}
	if len(c.Members) == 0 || len(c.Members) > MaxShardMembers {
		return fmt.Errorf("shard creation needs 1..%d members", MaxShardMembers)
	}
	ids, keys := map[string]bool{}, map[string]bool{}
	for _, m := range c.Members {
		if m.ID == "" || len(m.ID) > 64 || ids[m.ID] {
			return fmt.Errorf("member ID %q empty, too long or duplicated", m.ID)
		}
		if len(m.Key) != 32 || keys[string(m.Key)] {
			return fmt.Errorf("member %s needs a unique 32-byte key", m.ID)
		}
		ids[m.ID], keys[string(m.Key)] = true, true
	}
	return nil
}

// Management configures the root management contract. It is consensus: the
// binding enters the root genesis. Initial lists the shards of the platform
// genesis (activation slot per ID) and Keys every initial member key, so
// that created shards never reuse one.
type Management struct {
	Governor       assetcap.Address
	CreateFee      assetcap.Amount
	PublicitySlots uint64
	// Members is the required member count of a created shard.
	Members int
	// PairMessages and MaxInbound bound the grown topology like the manifest.
	PairMessages, MaxInbound uint64
	MaxShards                uint64
	Initial                  map[uint64]uint64
	Keys                     [][]byte
}

func (m *Management) Validate() error {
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
}

const (
	registryPrefix = "shard/registry/"
	topologyKey    = "shard/topology"
	memberKeyIndex = "shard/member-key/"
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
	if t.Method != "CreateShard" && t.Method != "SetCreateFee" {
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
	if t.Method == "SetCreateFee" && e.shard.ID == RootShard {
		a := e.shard.Management.Governor
		if a == (assetcap.Address{}) || a != t.Sender() {
			return fmt.Errorf("unauthorized root governance call")
		}
	}
	return nil
}

// createShard executes one creation request on the root at global slot.
func (e *Engine) createShard(ctx context.Context, st store, tx core.Transaction, t Invocation, rule FeeRule, b *shardcap.Block) ([]byte, assetcap.Amount, assetcap.Amount, error) {
	reject := func(d core.TransactionDisposition, f string, a ...any) ([]byte, assetcap.Amount, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf(f, a...)}
	}
	if b == nil {
		return reject(core.TransactionRejected, "shard creation outside a sharded root block")
	}
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := execution.Read(ctx, st, sender)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	if err := t.CheckFee(rule); err != nil {
		return reject(core.TransactionRejected, "%v", err)
	}
	if err := e.checkCreate(ctx, st, t.Amount(), t.Creation(), b.Slot); err != nil {
		return reject(core.TransactionRejected, "%w", err)
	}
	cost, _ := t.Cost()
	left, err := balance.Sub(cost)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	c := t.Creation()
	id, _ := c.Child()
	topo, err := readTopology(ctx, st)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	topo[id] = c.Activation
	r := Registration{ID: id, Parent: c.Parent, Activation: c.Activation, Members: c.clone().Members, Requester: sender, Burned: t.Amount(), Slot: b.Slot, Tx: []byte(tx.ID())}
	data, err := wirecodec.Marshal(r)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	writes := map[string][]byte{execution.Key(sender): execution.EncodeAccount(left, t.Nonce), registryKey(id): data, topologyKey: encodeTopology(topo)}
	for _, mem := range c.Members {
		writes[memberKeyIndex+string(mem.Key)] = binary.BigEndian.AppendUint64(nil, id)
	}
	for _, k := range slices.Sorted(maps.Keys(writes)) {
		if err := st.Set(ctx, k, writes[k]); err != nil {
			return nil, assetcap.Amount{}, assetcap.Amount{}, err
		}
	}
	// Fee and creation amount are both burned.
	return binary.BigEndian.AppendUint64(nil, id), t.Fee, t.Amount(), nil
}

// ErrShardExists reports a creation request for a registered ID.
var ErrShardExists = errors.New("shard already exists or is scheduled")

// checkCreate applies the stateful creation rules at global slot.
func (e *Engine) checkCreate(ctx context.Context, g getter, amount assetcap.Amount, c *CreateShard, slot uint64) error {
	m := e.shard.Management
	if c == nil {
		return fmt.Errorf("shard creation payload required")
	}
	fee, err := m.createFee(ctx, g)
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
	if a, ok := activation(c.Parent); !ok || a > slot {
		return fmt.Errorf("parent shard %d is not active at slot %d", c.Parent, slot)
	}
	if _, ok := activation(id); ok {
		return fmt.Errorf("shard %d: %w", id, ErrShardExists)
	}
	least, carry := bits.Add64(slot, m.PublicitySlots, 0)
	if carry != 0 || c.Activation < least {
		return fmt.Errorf("activation slot %d inside the publicity period (earliest %d)", c.Activation, least)
	}
	if uint64(len(m.Initial)+len(topo)) >= m.MaxShards {
		return fmt.Errorf("platform already has %d shards", m.MaxShards)
	}
	if len(c.Members) != m.Members {
		return fmt.Errorf("created shards need %d members, got %d", m.Members, len(c.Members))
	}
	for _, mem := range c.Members {
		if slices.ContainsFunc(m.Keys, func(k []byte) bool { return bytes.Equal(k, mem.Key) }) {
			return fmt.Errorf("member %s key already used on the platform", mem.ID)
		}
		if _, used, err := g.Get(ctx, memberKeyIndex+string(mem.Key)); err != nil {
			return err
		} else if used {
			return fmt.Errorf("member %s key already used on the platform", mem.ID)
		}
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
// registered in state s, ascending by ID.
func ReadRegistrations(ctx context.Context, s core.StateReader) ([]Registration, error) {
	data, err := s.Get(ctx, []byte(topologyKey))
	if errors.Is(err, core.ErrNotFound) {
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
	out := make([]Registration, 0, len(ids))
	for _, id := range ids {
		raw, err := s.Get(ctx, []byte(registryKey(id)))
		if err != nil {
			return nil, fmt.Errorf("registration of shard %d: %w", id, err)
		}
		var r Registration
		if err := wirecodec.Unmarshal(raw, &r); err != nil || r.ID != id || r.Activation != topo[id] {
			return nil, fmt.Errorf("corrupt registration of shard %d", id)
		}
		out = append(out, r)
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
func (e *Engine) ShardRegistry(ctx context.Context, s core.StateReader) (any, error) {
	if e.shard == nil || e.shard.Management == nil {
		return nil, core.ErrNotFound
	}
	r, err := ReadRegistrations(ctx, s)
	if r == nil {
		r = []Registration{}
	}
	return r, err
}
