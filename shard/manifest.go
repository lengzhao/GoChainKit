// Package shard defines the platform manifest: the single source of every
// shard's identity, membership, genesis and shared parameters
// (docs/sharding/protocol.md D1–D5).
package shard

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	"os"
	"slices"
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

// Version is the only accepted manifest version. Version 3 used a dense
// shardCount and bound every shard into the platform ID; version 4 used
// 64-bit amounts. Version 5 amounts (allocations, fees, stakes) are uint128
// counts of the smallest unit, 10^18 per coin (docs/sharding/asset-amount.md).
const Version = 5

// TopologyBinaryTree: parent floor(i/2), children 2i and 2i+1.
const TopologyBinaryTree = shardcap.TopologyBinaryTree

// MaxShards bounds the number of registered shards so that topology and
// capacity checks stay linear and every product fits in 64 bits. IDs
// themselves are sparse uint64 values.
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
	// DefaultPublicitySeconds is the shard-creation notice period (24 h).
	DefaultPublicitySeconds = 24 * 3600
	// DefaultCreateFee is the amount, in smallest units, burned by a
	// shard-creation request.
	DefaultCreateFee = 1_000_000
)

type Manifest struct {
	Version     int    `yaml:"version" json:"version"`
	Name        string `yaml:"name" json:"name"`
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
	// Election enables candidate vaults and term elections on every shard
	// (validator-election.md); nil keeps member sets as they are.
	Election *Election `yaml:"election,omitempty" json:"election,omitempty"`
	// Management holds the root management contract's rules (分片管理).
	Management Management `yaml:"management,omitempty" json:"management"`
	// Shards is the dynamic topology, ascending by ID: the initial shards
	// plus registrations adopted from the root chain (Register). It is not
	// part of PlatformID, so adding a shard leaves every existing chain's
	// genesis, signing domain and transaction IDs unchanged.
	Shards []Shard `yaml:"shards" json:"shards"`
}

// Management are the creation rules the root management contract enforces.
// They are platform constants, part of PlatformID.
type Management struct {
	// CreateFee is the minimum amount a creation request burns.
	CreateFee assetcap.Amount `yaml:"createFee,omitempty" json:"createFee"`
	// PublicitySlots is the minimum notice between the root block that
	// registers a shard and its activation slot.
	PublicitySlots uint64 `yaml:"publicitySlots,omitempty" json:"publicitySlots"`
	// Fees is the initial fee table entry of every created shard.
	Fees Fees `yaml:"fees,omitempty" json:"fees"`
}

// Governance configures stake voting on every shard. A parent's stakers
// replace the members of a child whose referenced blocks end a streak of
// FaultSlots fault empty blocks; the child switches ActivationDelay slots
// after the deciding vote. RootMinStake is the root shard's stake threshold
// (at least MinStake); the root's own members are never governed.
type Governance struct {
	MinStake        assetcap.Amount `yaml:"minStake" json:"minStake"`
	RootMinStake    assetcap.Amount `yaml:"rootMinStake" json:"rootMinStake"`
	FaultSlots      uint64          `yaml:"faultSlots" json:"faultSlots"`
	ActivationDelay uint64          `yaml:"activationDelay" json:"activationDelay"`
}

// Election configures candidate vaults and term elections on every shard.
// Terms last TermSlots; the next term's Seats members are locked at the
// midpoint. Candidates need MinSelfStake of their own (RootMinSelfStake on
// the root). Reward, duty and penalty values are not final
// (validator-election.md §7); zero values disable them.
type Election struct {
	TermSlots        uint64          `yaml:"termSlots" json:"termSlots"`
	Seats            uint64          `yaml:"seats" json:"seats"`
	MinSelfStake     assetcap.Amount `yaml:"minSelfStake" json:"minSelfStake"`
	RootMinSelfStake assetcap.Amount `yaml:"rootMinSelfStake" json:"rootMinSelfStake"`
	Reward           assetcap.Amount `yaml:"reward,omitempty" json:"reward"`
	// DutyDecay is the factor kept per absence in per mille (950 = 95%);
	// DutyRecover the points of 10,000 regained per normal block.
	DutyDecay   uint64            `yaml:"dutyDecay,omitempty" json:"dutyDecay"`
	DutyRecover uint64            `yaml:"dutyRecover,omitempty" json:"dutyRecover"`
	Penalties   []ElectionPenalty `yaml:"penalties,omitempty" json:"penalties,omitempty"`
}

// ElectionPenalty takes PerMillion parts per million of a vault when an
// absence run reaches Streak.
type ElectionPenalty struct {
	Streak     uint64 `yaml:"streak" json:"streak"`
	PerMillion uint64 `yaml:"perMillion" json:"perMillion"`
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
	ID uint64 `yaml:"id" json:"id"`
	// Activation is the global slot of the shard's genesis (local height
	// 0); initial shards use 0. It is bound into the shard's own genesis.
	Activation  uint64       `yaml:"activation,omitempty" json:"activation"`
	Members     []Member     `yaml:"members" json:"members"`
	Allocations []Allocation `yaml:"allocations,omitempty" json:"allocations"`
	// Fees is the chain's initial fee table entry, effective from height 0.
	// Later entries come from versioned on-chain records (protocol.md D4–D8).
	Fees Fees `yaml:"fees,omitempty" json:"fees"`
}

// Fees are one chain's minimum fees; zero means no minimum.
type Fees struct {
	Transfer      assetcap.Amount `yaml:"transfer,omitempty" json:"transfer"`
	CrossTransfer assetcap.Amount `yaml:"crossTransfer,omitempty" json:"crossTransfer"`
	GasPrice      assetcap.Amount `yaml:"gasPrice,omitempty" json:"gasPrice"`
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
	Address HexAddress      `yaml:"address" json:"address"`
	Amount  assetcap.Amount `yaml:"amount" json:"amount"`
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
	if m.Management.CreateFee.IsZero() {
		m.Management.CreateFee = assetcap.Units(DefaultCreateFee)
	}
	if m.Management.PublicitySlots == 0 && m.SlotSeconds > 0 {
		m.Management.PublicitySlots = uint64(DefaultPublicitySeconds / m.SlotSeconds)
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
	if len(m.Shards) == 0 || len(m.Shards) > MaxShards {
		return fail("need 1..%d shards", MaxShards)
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
	if m.Management.CreateFee.IsZero() || m.Management.PublicitySlots == 0 {
		return fail("management createFee and publicitySlots must be positive")
	}
	for i, s := range m.Shards {
		if i > 0 && s.ID <= m.Shards[i-1].ID {
			return fail("shards must be listed by ascending, unique ID")
		}
	}
	if e := shardcap.ValidateTable(m.table()); e != nil {
		return fail("%v", e)
	}
	if e := m.checkCapacity(); e != nil {
		return e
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
		if g.MinStake.IsZero() || g.RootMinStake.Less(g.MinStake) || g.FaultSlots == 0 || g.ActivationDelay <= k {
			return fail("governance needs positive minStake and faultSlots, rootMinStake >= minStake and activationDelay above K=%d slots", k)
		}
		if n > shardcap.MaxMembers {
			return fail("governed shards have at most %d members", shardcap.MaxMembers)
		}
	}
	if el := m.Election; el != nil {
		k := uint64(m.DelaySeconds / m.SlotSeconds)
		if el.TermSlots/2 <= k || el.Seats == 0 || el.Seats > shardcap.MaxMembers || el.MinSelfStake.IsZero() || el.RootMinSelfStake.Less(el.MinSelfStake) {
			return fail("election needs termSlots/2 above K=%d, 1..%d seats, positive minSelfStake and rootMinSelfStake >= minSelfStake", k, shardcap.MaxMembers)
		}
		if el.DutyDecay > 1000 || el.DutyRecover > 10_000 {
			return fail("election dutyDecay is per mille (<= 1000) and dutyRecover at most 10000")
		}
		for i, p := range el.Penalties {
			if p.Streak == 0 || i > 0 && p.Streak <= el.Penalties[i-1].Streak || p.PerMillion > 1_000_000 || i >= 8 {
				return fail("election penalties need at most 8 increasing streaks and perMillion <= 1000000")
			}
		}
		if n > shardcap.MaxMembers {
			return fail("elected shards have at most %d genesis members", shardcap.MaxMembers)
		}
	}
	if m.Quorum <= 2*n/3 || m.Quorum > n {
		return fail("quorum must be in (2n/3, n] for n=%d", n)
	}
	ids, keys := map[string]bool{}, map[string]bool{}
	var total assetcap.Amount
	for _, s := range m.Shards {
		// Shards activating after slot 0 come from the root management
		// contract: they start empty with the platform's creation fees.
		if s.Activation != 0 && (len(s.Allocations) != 0 || s.Fees != m.Management.Fees) {
			return fail("created shard %d must start without allocations and with the management fees", s.ID)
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
			if a.Amount.IsZero() {
				return fail("zero allocation in shard %d", s.ID)
			}
			if funded[a.Address] {
				return fail("address %x allocated twice in shard %d", a.Address[:], s.ID)
			}
			funded[a.Address] = true
			// The protocol issuance cap is not decided yet; the platform
			// total must at least fit one amount field.
			var e error
			if total, e = total.Add(a.Amount); e != nil {
				return fail("total allocation exceeds 2^128-1 smallest units")
			}
		}
	}
	return nil
}

// PlatformID = sha256("gochainkit/shard/platform/v4\0" ‖ canonical JSON of
// the stable parameters). Every consensus constant (clock, delay, topology,
// capacity, contracts, management) is included; the shard list is not: each
// shard's genesis binds its own members, allocations, fees and activation
// slot, so registering a shard never changes another chain's identity.
func (m *Manifest) PlatformID() [32]byte {
	stable := *m
	stable.Shards = nil
	data, e := json.Marshal(stable)
	if e != nil {
		panic(e) // only plain fields
	}
	return sha256.Sum256(append([]byte("gochainkit/shard/platform/v5\x00"), data...))
}

// Network is the shard's composed network name (D2), also the VM ChainID.
func (m *Manifest) Network(shard uint64) string {
	id := m.PlatformID()
	return "gck-shard/" + hex.EncodeToString(id[:]) + "/" + strconv.FormatUint(shard, 10)
}

// Home is the legacy address-to-shard mapping of protocol v1 over a dense
// 1..N platform. Accounts are per chain now; only test tooling (probe,
// isolation) calls it, never consensus or validation.
func (m *Manifest) Home(a assetcap.Address) uint64 {
	return asset.Home(a, uint64(len(m.Shards)))
}

// Shard returns shard id, or an error when it is not registered.
func (m *Manifest) Shard(id uint64) (*Shard, error) {
	i, ok := slices.BinarySearchFunc(m.Shards, id, func(s Shard, id uint64) int { return cmp.Compare(s.ID, id) })
	if id == 0 || !ok {
		return nil, fmt.Errorf("shard %d not in platform", id)
	}
	return &m.Shards[i], nil
}

// Has reports whether shard id is registered (active or scheduled).
func (m *Manifest) Has(id uint64) bool {
	_, e := m.Shard(id)
	return e == nil
}

// IDs lists the registered shard IDs in ascending order.
func (m *Manifest) IDs() []uint64 {
	out := make([]uint64, len(m.Shards))
	for i, s := range m.Shards {
		out[i] = s.ID
	}
	return out
}

// table is the activation table without genesis IDs.
func (m *Manifest) table() map[uint64]shardcap.Chain {
	t := make(map[uint64]shardcap.Chain, len(m.Shards))
	for _, s := range m.Shards {
		t[s.ID] = shardcap.Chain{Activation: s.Activation}
	}
	return t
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

// ChainGenesisTime is the genesis timestamp of shard s: the start of its
// activation slot, so local height h is global slot Activation+h.
func (m *Manifest) ChainGenesisTime(s *Shard) (int64, error) {
	return m.SlotTime(s.Activation)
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
// tree: every registered shard, active or scheduled.
func (m *Manifest) Neighbors(id uint64) []uint64 {
	if !m.Has(id) {
		return nil
	}
	var out []uint64
	for d := range shardcap.Directions {
		if n, ok := shardcap.Neighbor(id, d); ok && m.Has(n) {
			out = append(out, n)
		}
	}
	return out
}

// EdgeLimit is the worst-case transfers per block on the edge from to to
// (neighbors) once every registered shard is active: PairMessages for every
// (origin, destination) pair routed over it. Saturates at MaxUint64.
func (m *Manifest) EdgeLimit(from, to uint64) uint64 {
	t := m.table()
	for k := range t {
		t[k] = shardcap.Chain{}
	}
	l := &shardcap.Layout{Shard: from, Delay: 1, PairMessages: uint64(m.Limits.PairMessages), Chains: t}
	for d := range shardcap.Directions {
		if e := l.Edge(0, d); e.State != shardcap.Absent && e.Neighbor == to {
			return e.Limit
		}
	}
	return 0
}

func (m *Manifest) inbound(id uint64) uint64 {
	return shardcap.WorstInbound(m.table(), uint64(m.Limits.PairMessages), id)
}

// checkCapacity rejects topologies whose worst-case inbound load exceeds
// maxInboundMessages on any shard.
func (m *Manifest) checkCapacity() error {
	t := m.table()
	for _, s := range m.Shards {
		if load := shardcap.WorstInbound(t, uint64(m.Limits.PairMessages), s.ID); load > uint64(m.Limits.MaxInboundMessages) {
			return fmt.Errorf("platform manifest: shard %d worst-case inbound %d transfers per block exceeds maxInboundMessages %d", s.ID, load, m.Limits.MaxInboundMessages)
		}
	}
	return nil
}

// Layout is the neighbor layout of shard id for protocol/composed: the full
// activation table. The caller fills the genesis IDs of the shards.
func (m *Manifest) Layout(id uint64) (*shardcap.Layout, error) {
	if _, e := m.Shard(id); e != nil {
		return nil, e
	}
	return &shardcap.Layout{Platform: m.PlatformID(), Shard: id, Delay: m.Delay(), PairMessages: uint64(m.Limits.PairMessages), Chains: m.table()}, nil
}

// Initial reports whether s is part of the platform genesis (slot 0) rather
// than created later by the root management contract.
func (s *Shard) Initial() bool { return s.Activation == 0 }

// Register returns a copy of m with shard s, created by the root management
// contract, adopted into the topology. Adopting the same registration again
// is a no-op; a conflicting one is an error. Existing shards, and so their
// genesis, signing domains and transaction IDs, are untouched.
func (m *Manifest) Register(s Shard) (*Manifest, error) {
	if old, e := m.Shard(s.ID); e == nil {
		if old.Activation != s.Activation || !slices.EqualFunc(old.Members, s.Members, func(a, b Member) bool {
			return a.ID == b.ID && a.Key.Algorithm == b.Key.Algorithm && bytes.Equal(a.Key.Bytes, b.Key.Bytes)
		}) {
			return nil, fmt.Errorf("platform manifest: shard %d already registered differently", s.ID)
		}
		return m, nil
	}
	if s.Activation == 0 {
		return nil, fmt.Errorf("platform manifest: created shard %d must activate after slot 0", s.ID)
	}
	out := *m
	s.Allocations, s.Fees = []Allocation{}, m.Management.Fees
	out.Shards = slices.Clone(m.Shards)
	i, _ := slices.BinarySearchFunc(out.Shards, s.ID, func(x Shard, id uint64) int { return cmp.Compare(x.ID, id) })
	out.Shards = slices.Insert(out.Shards, i, s)
	if e := out.Validate(); e != nil {
		return nil, e
	}
	return &out, nil
}
