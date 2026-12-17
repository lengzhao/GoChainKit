// Package shard defines the platform manifest: the single source of every
// shard's identity, membership, genesis and shared parameters
// (docs/sharding/protocol.md D1–D5).
package shard

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	"os"
	"strconv"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"gopkg.in/yaml.v3"
)

// KeyAlgorithm is the only member key algorithm (keystore/ed25519).
const KeyAlgorithm = "ed25519/gck-domain-v1"

// Version is the only accepted manifest version. Older manifests used zero-based IDs.
const Version = 3

// TopologyBinaryTree: parent floor(i/2), children 2i and 2i+1.
const TopologyBinaryTree = shardcap.TopologyBinaryTree

// MaxShards bounds ShardCount so that topology and capacity checks stay
// linear and every product fits in 64 bits.
const MaxShards = 1 << 16

// Defaults applied by Normalize before identity derivation.
const (
	DefaultSlotSeconds     = 2
	DefaultDelaySeconds    = 60
	DefaultPairMessages    = 16
	DefaultMaxInbound      = 4000
	DefaultStateCommitment = "state-tree/v1"
	DefaultMaxBlockTxs     = 4000
	DefaultMaxBlockBytes   = 3 << 20
	DefaultMaxClaimMsgs    = 256
	maxTotalSupply         = uint64(1) << 63
)

type Manifest struct {
	Version     int    `yaml:"version" json:"version"`
	Name        string `yaml:"name" json:"name"`
	ShardCount  uint64 `yaml:"shardCount" json:"shardCount"`
	GenesisTime int64  `yaml:"genesisTime" json:"genesisTime"`
	SlotSeconds int64  `yaml:"slotSeconds" json:"slotSeconds"`
	// DelaySeconds (D) is the neighbor reference delay; K = D / SlotSeconds.
	DelaySeconds    int64     `yaml:"delaySeconds" json:"delaySeconds"`
	Topology        string    `yaml:"topology" json:"topology"`
	Quorum          int       `yaml:"quorum,omitempty" json:"quorum"`
	StateCommitment string    `yaml:"stateCommitment" json:"stateCommitment"`
	Limits          Limits    `yaml:"limits" json:"limits"`
	Contracts       Contracts `yaml:"contracts,omitempty" json:"contracts"`
	// Governance enables stake voting over children and member recovery
	// (2026-12-16-architecture.md §4); nil keeps static member sets.
	Governance *Governance `yaml:"governance,omitempty" json:"governance,omitempty"`
	Shards     []Shard     `yaml:"shards" json:"shards"`
}

// Governance configures stake voting on every shard. A parent's stakers
// replace the members of a child whose referenced blocks end a streak of
// FaultSlots fault empty blocks; the child switches ActivationDelay slots
// after the deciding vote. RootMinStake is the root shard's stake threshold
// (at least MinStake); the root's own members are never governed.
type Governance struct {
	MinStake        uint64 `yaml:"minStake" json:"minStake"`
	RootMinStake    uint64 `yaml:"rootMinStake" json:"rootMinStake"`
	FaultSlots      uint64 `yaml:"faultSlots" json:"faultSlots"`
	ActivationDelay uint64 `yaml:"activationDelay" json:"activationDelay"`
}
type Limits struct {
	MaxBlockTransactions int `yaml:"maxBlockTransactions" json:"maxBlockTransactions"`
	MaxBlockBytes        int `yaml:"maxBlockBytes" json:"maxBlockBytes"`
	MaxClaimMessages     int `yaml:"maxClaimMessages" json:"maxClaimMessages"`
	// PairMessages is the per-slot transfer quota of each ordered
	// (origin, final destination) shard pair; with static routing it fixes
	// the worst-case bucket on every edge.
	PairMessages int `yaml:"pairMessages" json:"pairMessages"`
	// MaxInboundMessages bounds the worst-case transfers one block must
	// consume from all neighbors; manifests exceeding it are rejected.
	MaxInboundMessages int `yaml:"maxInboundMessages" json:"maxInboundMessages"`
}

// ContractRuntime is the only contract runtime a manifest may name.
const ContractRuntime = "contract/vm"

// Contracts enables contract transactions on every shard when Runtime is
// ContractRuntime; empty leaves contracts off. It is part of the platform
// identity, so all shards agree.
type Contracts struct {
	Runtime           string `yaml:"runtime,omitempty" json:"runtime,omitempty"`
	DeterminismPolicy string `yaml:"determinismPolicy,omitempty" json:"determinismPolicy,omitempty"`
	MaxArtifactBytes  int    `yaml:"maxArtifactBytes,omitempty" json:"maxArtifactBytes,omitempty"`
}
type Shard struct {
	ID          uint64       `yaml:"id" json:"id"`
	Members     []Member     `yaml:"members" json:"members"`
	Allocations []Allocation `yaml:"allocations,omitempty" json:"allocations"`
	// Fees is the chain's initial fee table entry, effective from height 0.
	// Later entries come from versioned on-chain records (protocol.md D4–D8).
	Fees Fees `yaml:"fees,omitempty" json:"fees"`
}

// Fees are one chain's minimum fees; zero means no minimum.
type Fees struct {
	Transfer      uint64 `yaml:"transfer,omitempty" json:"transfer"`
	CrossTransfer uint64 `yaml:"crossTransfer,omitempty" json:"crossTransfer"`
	GasPrice      uint64 `yaml:"gasPrice,omitempty" json:"gasPrice"`
}

// FeeRule is one fee table version, effective from local height From.
type FeeRule struct {
	From uint64
	Fees Fees
}

// FeeTable is a chain's fee schedule ordered by From, starting at 0.
type FeeTable []FeeRule

// At returns the fees in force at height; replay uses the original height.
func (t FeeTable) At(height uint64) Fees {
	var f Fees
	for _, r := range t {
		if r.From > height {
			break
		}
		f = r.Fees
	}
	return f
}

// FeeTable is the chain's schedule as defined by the manifest.
func (s *Shard) FeeTable() FeeTable { return FeeTable{{From: 0, Fees: s.Fees}} }

type Member struct {
	ID  string `yaml:"id" json:"id"`
	Key Key    `yaml:"key" json:"key"`
}
type Key struct {
	Algorithm string `yaml:"algorithm" json:"algorithm"`
	Bytes     Bytes  `yaml:"bytes" json:"bytes"`
}

// Bytes is written as standard base64 in YAML and JSON.
type Bytes []byte

func (b Bytes) MarshalText() ([]byte, error) {
	return []byte(base64.StdEncoding.EncodeToString(b)), nil
}
func (b *Bytes) UnmarshalText(t []byte) error {
	v, e := base64.StdEncoding.DecodeString(string(t))
	*b = v
	return e
}

type Allocation struct {
	Address HexAddress `yaml:"address" json:"address"`
	Amount  uint64     `yaml:"amount" json:"amount"`
}

// HexAddress is a 32-byte account address written as 64 hex digits.
type HexAddress assetcap.Address

func (a HexAddress) MarshalText() ([]byte, error) { return []byte(hex.EncodeToString(a[:])), nil }
func (a *HexAddress) UnmarshalText(b []byte) error {
	if len(b) != 64 {
		return fmt.Errorf("address must be 64 hex digits")
	}
	_, e := hex.Decode(a[:], b)
	return e
}

// Load strictly decodes, normalizes and validates a manifest file.
func Load(path string) (*Manifest, error) {
	data, e := os.ReadFile(path)
	if e != nil {
		return nil, e
	}
	return Parse(data)
}

// Parse rejects unknown fields and trailing documents.
func Parse(data []byte) (*Manifest, error) {
	var m Manifest
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if e := d.Decode(&m); e != nil {
		return nil, fmt.Errorf("platform manifest: %w", e)
	}
	var extra any
	if d.Decode(&extra) == nil {
		return nil, fmt.Errorf("platform manifest: multiple documents")
	}
	m.Normalize()
	if e := m.Validate(); e != nil {
		return nil, e
	}
	return &m, nil
}

// Marshal writes the manifest as YAML.
func (m *Manifest) Marshal() ([]byte, error) { return yaml.Marshal(m) }

// Normalize fills documented defaults, so equal platforms derive equal IDs
// whether or not defaults were written out.
func (m *Manifest) Normalize() {
	if m.SlotSeconds == 0 {
		m.SlotSeconds = DefaultSlotSeconds
	}
	if m.DelaySeconds == 0 {
		m.DelaySeconds = DefaultDelaySeconds
	}
	if m.Topology == "" {
		m.Topology = TopologyBinaryTree
	}
	if m.StateCommitment == "" {
		m.StateCommitment = DefaultStateCommitment
	}
	if m.Limits.MaxBlockTransactions == 0 {
		m.Limits.MaxBlockTransactions = DefaultMaxBlockTxs
	}
	if m.Limits.MaxBlockBytes == 0 {
		m.Limits.MaxBlockBytes = DefaultMaxBlockBytes
	}
	if m.Limits.MaxClaimMessages == 0 {
		m.Limits.MaxClaimMessages = DefaultMaxClaimMsgs
	}
	if m.Limits.PairMessages == 0 {
		m.Limits.PairMessages = DefaultPairMessages
	}
	if m.Limits.MaxInboundMessages == 0 {
		m.Limits.MaxInboundMessages = DefaultMaxInbound
	}
	if m.Quorum == 0 && len(m.Shards) > 0 {
		m.Quorum = 2*len(m.Shards[0].Members)/3 + 1
	}
	for i := range m.Shards {
		if m.Shards[i].Members == nil {
			m.Shards[i].Members = []Member{}
		}
		if m.Shards[i].Allocations == nil {
			m.Shards[i].Allocations = []Allocation{}
		}
	}
}

// Validate checks the manifest rules of protocol.md §10.1.
func (m *Manifest) Validate() error {
	fail := func(f string, a ...any) error { return fmt.Errorf("platform manifest: "+f, a...) }
	if m.Version != Version {
		return fail("version %d unsupported, need %d (neighbor references); regenerate the platform", m.Version, Version)
	}
	if m.Name == "" || len(m.Name) > 64 {
		return fail("name must be 1..64 bytes")
	}
	if m.ShardCount == 0 || m.ShardCount > MaxShards || int(m.ShardCount) != len(m.Shards) {
		return fail("shardCount must equal the number of shards (1..%d)", MaxShards)
	}
	if m.GenesisTime <= 0 || m.SlotSeconds <= 0 || m.SlotSeconds > 3600 {
		return fail("genesisTime and slotSeconds (1..3600) must be positive")
	}
	if m.DelaySeconds <= 0 || m.DelaySeconds > 86400 || m.DelaySeconds%m.SlotSeconds != 0 {
		return fail("delaySeconds must be a positive multiple of slotSeconds up to 86400")
	}
	if m.Topology != TopologyBinaryTree {
		return fail("topology %q unsupported", m.Topology)
	}
	if m.Limits.MaxBlockTransactions <= 0 || m.Limits.MaxBlockBytes <= 0 || m.Limits.MaxClaimMessages <= 0 || m.Limits.PairMessages <= 0 || m.Limits.MaxInboundMessages <= 0 {
		return fail("limits must be positive")
	}
	for id := uint64(1); id <= m.ShardCount; id++ {
		if load := m.inbound(id); load > uint64(m.Limits.MaxInboundMessages) {
			return fail("shard %d worst-case inbound %d transfers per block exceeds maxInboundMessages %d", id, load, m.Limits.MaxInboundMessages)
		}
	}
	if r := m.Contracts.Runtime; r != "" && r != ContractRuntime {
		return fail("contracts.runtime must be empty or %q", ContractRuntime)
	}
	n := len(m.Shards[0].Members)
	if n == 0 {
		return fail("shards need members")
	}
	if g := m.Governance; g != nil {
		k := uint64(m.DelaySeconds / m.SlotSeconds)
		if g.MinStake == 0 || g.RootMinStake < g.MinStake || g.FaultSlots == 0 || g.ActivationDelay <= k {
			return fail("governance needs positive minStake and faultSlots, rootMinStake >= minStake and activationDelay above K=%d slots", k)
		}
		if n > shardcap.MaxMembers {
			return fail("governed shards have at most %d members", shardcap.MaxMembers)
		}
	}
	if m.Quorum <= 2*n/3 || m.Quorum > n {
		return fail("quorum must be in (2n/3, n] for n=%d", n)
	}
	ids, keys := map[string]bool{}, map[string]bool{}
	var total uint64
	for i, s := range m.Shards {
		if s.ID != uint64(i+1) {
			return fail("shard %d listed at position %d; shards must be ordered 1..N", s.ID, i)
		}
		if len(s.Members) != n {
			return fail("shard %d has %d members, every shard needs %d", s.ID, len(s.Members), n)
		}
		for _, v := range s.Members {
			if v.ID == "" || len(v.ID) > 64 || ids[v.ID] {
				return fail("member ID %q empty, too long or duplicated", v.ID)
			}
			if v.Key.Algorithm != KeyAlgorithm || len(v.Key.Bytes) != 32 {
				return fail("member %s needs a 32-byte %s key", v.ID, KeyAlgorithm)
			}
			if keys[string(v.Key.Bytes)] {
				return fail("member %s key is not unique on the platform", v.ID)
			}
			ids[v.ID], keys[string(v.Key.Bytes)] = true, true
		}
		// Accounts are per chain: one address may be funded on several
		// chains, once per chain; every allocation counts toward the supply.
		funded := map[HexAddress]bool{}
		for _, a := range s.Allocations {
			if a.Amount == 0 {
				return fail("zero allocation in shard %d", s.ID)
			}
			if funded[a.Address] {
				return fail("address %x allocated twice in shard %d", a.Address[:], s.ID)
			}
			funded[a.Address] = true
			if a.Amount > maxTotalSupply-total {
				return fail("total allocation exceeds 2^63")
			}
			total += a.Amount
		}
	}
	return nil
}

// PlatformID = sha256("gochainkit/shard/platform/v3\0" ‖ canonical JSON).
// Every consensus parameter, including delay, topology and capacity, is a
// manifest field and so changes the platform and every shard binding.
func (m *Manifest) PlatformID() [32]byte {
	data, e := json.Marshal(m)
	if e != nil {
		panic(e) // only plain fields
	}
	return sha256.Sum256(append([]byte("gochainkit/shard/platform/v3\x00"), data...))
}

// Network is the shard's composed network name (D2), also the VM ChainID.
func (m *Manifest) Network(shard uint64) string {
	id := m.PlatformID()
	return "gck-shard/" + hex.EncodeToString(id[:]) + "/" + strconv.FormatUint(shard, 10)
}

// Home is the legacy address-to-shard mapping of protocol v1. Accounts are
// per chain now; only tooling still being migrated (gateway account queries,
// probe, isolation; S3/S7) calls it, never consensus or validation.
func (m *Manifest) Home(a assetcap.Address) uint64 {
	return asset.Home(a, m.ShardCount)
}

// Shard returns shard id, or an error when it does not exist.
func (m *Manifest) Shard(id uint64) (*Shard, error) {
	if id == 0 || id > m.ShardCount {
		return nil, fmt.Errorf("shard %d not in platform (%d shards)", id, m.ShardCount)
	}
	return &m.Shards[id-1], nil
}

// Validators converts members to the PoA roster, preserving order: the
// producer of slot s is Validators()[(s-1) % n].
func (s *Shard) Validators() []valcap.Member {
	out := make([]valcap.Member, len(s.Members))
	for i, v := range s.Members {
		out[i] = valcap.Member{ID: core.ID(v.ID), Key: signcap.PublicKey{Algorithm: v.Key.Algorithm, Bytes: bytes.Clone(v.Key.Bytes)}}
	}
	return out
}

// Member returns the position of member id in the shard.
func (s *Shard) Member(id string) (int, error) {
	for i, v := range s.Members {
		if v.ID == id {
			return i, nil
		}
	}
	return 0, fmt.Errorf("member %q not in shard %d", id, s.ID)
}

// AssetAllocations converts allocations for model/account.
func (s *Shard) AssetAllocations() []assetcap.Allocation {
	out := make([]assetcap.Allocation, len(s.Allocations))
	for i, a := range s.Allocations {
		out[i] = assetcap.Allocation{Address: assetcap.Address(a.Address), Amount: a.Amount}
	}
	return out
}

// Expected returns the member scheduled for slot (slot ≥ 1).
func (s *Shard) Expected(slot uint64) Member {
	return s.Members[(slot-1)%uint64(len(s.Members))]
}

// Slot maps a timestamp to its slot number and slot start time.
func (m *Manifest) Slot(ts int64) (uint64, int64) {
	if ts < m.GenesisTime {
		return 0, m.GenesisTime
	}
	slot := (ts - m.GenesisTime) / m.SlotSeconds
	return uint64(slot), m.GenesisTime + slot*m.SlotSeconds
}

// Delay is K, the height distance of neighbor references.
func (m *Manifest) Delay() uint64 { return uint64(m.DelaySeconds / m.SlotSeconds) }

// SlotTime is the exact timestamp of height h: GenesisTime + h×SlotSeconds.
func (m *Manifest) SlotTime(h uint64) (int64, error) {
	hi, lo := bits.Mul64(h, uint64(m.SlotSeconds))
	if hi != 0 || lo > uint64(1<<63-1-m.GenesisTime) {
		return 0, fmt.Errorf("height %d overflows the slot clock", h)
	}
	return m.GenesisTime + int64(lo), nil
}

// ReferenceHeight is the neighbor height referenced at h; false below K.
func (m *Manifest) ReferenceHeight(h uint64) (uint64, bool) {
	k := m.Delay()
	if h < k {
		return 0, false
	}
	return h - k, true
}

// Neighbors returns the ascending neighbor IDs of shard id in the binary
// tree. Only active shards in this manifest are returned.
func (m *Manifest) Neighbors(id uint64) []uint64 {
	if id == 0 || id > m.ShardCount {
		return nil
	}
	var out []uint64
	for d := range shardcap.Directions {
		if n, ok := shardcap.Neighbor(id, d); ok && n <= m.ShardCount {
			out = append(out, n)
		}
	}
	return out
}

// subtree is the number of shards in the binary subtree rooted at id.
func (m *Manifest) subtree(id uint64) uint64 {
	n, size := m.ShardCount, uint64(0)
	for lo, hi := id, id; lo != 0 && lo <= n; lo, hi = 2*lo, 2*hi+1 {
		size += min(hi, n) - lo + 1
	}
	return size
}

// EdgeLimit is the worst-case transfers per block on the edge from to to
// (neighbors): PairMessages for every (origin, destination) pair routed over
// it. Saturates at MaxUint64.
func (m *Manifest) EdgeLimit(from, to uint64) uint64 {
	n := m.ShardCount
	var pairs uint64
	if to > from { // down the tree: origins outside to's subtree
		s := m.subtree(to)
		pairs = (n - s) * s
	} else {
		s := m.subtree(from)
		pairs = s * (n - s)
	}
	hi, lo := bits.Mul64(pairs, uint64(m.Limits.PairMessages))
	if hi != 0 {
		return ^uint64(0)
	}
	return lo
}

func (m *Manifest) inbound(id uint64) uint64 {
	var total uint64
	for _, n := range m.Neighbors(id) {
		l := m.EdgeLimit(n, id)
		if total+l < total {
			return ^uint64(0)
		}
		total += l
	}
	return total
}

// Layout is the neighbor layout of shard id for protocol/composed: every
// manifest shard activates at slot 0. The caller fills Genesis with the
// shards' genesis block IDs.
func (m *Manifest) Layout(id uint64) (*shardcap.Layout, error) {
	if _, e := m.Shard(id); e != nil {
		return nil, e
	}
	return &shardcap.Layout{Platform: m.PlatformID(), Shard: id, Delay: m.Delay(), PairMessages: uint64(m.Limits.PairMessages),
		Activation: make([]uint64, m.ShardCount), Genesis: make([]core.ID, m.ShardCount)}, nil
}
