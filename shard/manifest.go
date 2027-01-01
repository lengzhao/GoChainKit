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
	"fmt"
	"math/bits"
	"os"
	"slices"
	"strconv"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"gopkg.in/yaml.v3"
)

// KeyAlgorithm is the only member key algorithm (keystore/ed25519).
const KeyAlgorithm = "ed25519/gck-domain-v1"

// Version is the only accepted manifest version. Version 3 used a dense
// shardCount and bound every shard into the platform ID; version 4 used
// 64-bit amounts. Version 5 amounts (allocations, fees, stakes) are uint128
// counts of the smallest unit, 10^18 per coin (docs/sharding/asset-amount.md).
const Version = 1

// TopologyBinaryTree: parent floor(i/2), children 2i and 2i+1.
const TopologyBinaryTree = shardcap.TopologyBinaryTree

// MaxShards bounds the number of registered shards so that topology and
// capacity checks stay linear and every product fits in 64 bits. IDs
// themselves are sparse uint64 values.
const MaxShards = 1 << 16

// Defaults applied by Normalize before identity derivation.
const (
	DefaultSlotSeconds  = 2
	DefaultDelaySeconds = 60

	DefaultPairMessages    = 16
	DefaultMaxInbound      = 4000
	DefaultStateCommitment = "state-tree/v1"
	DefaultMaxBlockTxs     = 4000
	DefaultMaxBlockBytes   = 3 << 20
	// DefaultPublicitySeconds is the shard-creation notice period (24 h).
	DefaultPublicitySeconds = 24 * 3600
	// DefaultCreateFee is the amount, in smallest units, burned by a
	// shard-creation request.
	DefaultCreateFee = 1_000_000
)

type Manifest struct {
	// Profile selects the assembly plugin shared by offline and running shards.
	Profile     string `yaml:"profile,omitempty" json:"profile,omitempty" cbor:",omitempty"`
	Version     int    `yaml:"version" json:"version"`
	Name        string `yaml:"name" json:"name"`
	GenesisTime int64  `yaml:"genesisTime" json:"genesisTime"`
	SlotSeconds int64  `yaml:"slotSeconds" json:"slotSeconds"`
	// DelaySeconds (D) is the neighbor reference delay; K = D / SlotSeconds.
	DelaySeconds    int64     `yaml:"delaySeconds" json:"delaySeconds"`
	CheckpointSlots uint64    `yaml:"checkpointSlots,omitempty" json:"checkpointSlots,omitempty" cbor:",omitempty"`
	Topology        string    `yaml:"topology" json:"topology"`
	Quorum          int       `yaml:"quorum,omitempty" json:"quorum"`
	StateCommitment string    `yaml:"stateCommitment" json:"stateCommitment"`
	Limits          Limits    `yaml:"limits" json:"limits"`
	Contracts       Contracts `yaml:"contracts,omitempty" json:"contracts"`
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
	// Governor is opt-in. A zero address disables parameter writes.
	Governor HexAddress `yaml:"governor,omitempty" json:"governor,omitzero"`
	// CreateFee is the minimum amount a creation request burns.
	CreateFee assetcap.Amount `yaml:"createFee,omitempty" json:"createFee"`
	// PublicitySlots is the minimum notice between the root block that
	// registers a shard and its activation slot.
	PublicitySlots uint64 `yaml:"publicitySlots,omitempty" json:"publicitySlots"`
	// Fees is the initial fee table entry of every created shard.
	Fees Fees `yaml:"fees,omitempty" json:"fees"`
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
	AbsencePPM       uint64          `yaml:"absencePPM" json:"absencePPM"`
}

type Limits struct {
	MaxBlockTransactions int `yaml:"maxBlockTransactions" json:"maxBlockTransactions"`
	MaxBlockBytes        int `yaml:"maxBlockBytes" json:"maxBlockBytes"`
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
	CrossByteGas      uint64 `yaml:"crossByteGas,omitempty" json:"crossByteGas,omitempty" cbor:",omitempty"`
	CrossMaxInput     uint64 `yaml:"crossMaxInput,omitempty" json:"crossMaxInput,omitempty" cbor:",omitempty"`
	CrossSendGas      uint64 `yaml:"crossSendGas,omitempty" json:"crossSendGas,omitempty" cbor:",omitempty"`
	SourceWindow      uint64 `yaml:"sourceWindow,omitempty" json:"sourceWindow,omitempty" cbor:",omitempty"`
	Runtime           string `yaml:"runtime,omitempty" json:"runtime,omitempty"`
	DeterminismPolicy string `yaml:"determinismPolicy,omitempty" json:"determinismPolicy,omitempty"`
	MaxArtifactBytes  int    `yaml:"maxArtifactBytes,omitempty" json:"maxArtifactBytes,omitempty"`
}
type Shard struct {
	SPCTransfers  bool   `yaml:"spcTransfers,omitempty" json:"spcTransfers,omitempty" cbor:",omitempty"`
	SPCContracts  bool   `yaml:"spcContracts,omitempty" json:"spcContracts,omitempty" cbor:",omitempty"`
	Authorization Bytes  `yaml:"authorization,omitempty" json:"authorization,omitempty" cbor:",omitempty"`
	ID            uint64 `yaml:"id" json:"id"`
	// Activation is the global slot of the shard's genesis (local height
	// 0); initial shards use 0. It is bound into the shard's own genesis.
	Activation  uint64       `yaml:"activation,omitempty" json:"activation"`
	ParentBlock Bytes        `yaml:"parentBlock,omitempty" json:"parentBlock,omitempty"`
	Members     []Member     `yaml:"members" json:"members"`
	Allocations []Allocation `yaml:"allocations,omitempty" json:"allocations"`
	// Dynamic sets local load-based pricing bounds. The initial price is Fees.GasPrice.
	Dynamic *FeeBounds `yaml:"dynamicFee,omitempty" json:"dynamicFee,omitempty" cbor:",omitempty"`
	// Fees is the chain's initial fee table entry, effective from height 0.
	// Later entries come from versioned on-chain records (protocol.md D4–D8).
	Fees Fees `yaml:"fees,omitempty" json:"fees"`
}

type FeeBounds struct {
	Min assetcap.Amount `yaml:"min" json:"min"`
	Max assetcap.Amount `yaml:"max" json:"max"`
}

// Fees are the shard gas price; zero selects the model default.
type Fees struct {
	GasPrice assetcap.Amount `yaml:"gasPrice,omitempty" json:"gasPrice"`
}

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
	m, err := decodeManifest(data)
	if err != nil {
		return nil, err
	}
	if err = m.NormalizeAndValidate(); err != nil {
		return nil, err
	}
	return m, nil
}

func decodeManifest(data []byte) (*Manifest, error) {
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
	return &m, nil
}

// Marshal writes the manifest as YAML.
func (m *Manifest) Marshal() ([]byte, error) { return yaml.Marshal(m) }

// Normalize fills documented defaults, so equal platforms derive equal IDs
// whether or not defaults were written out.
func (m *Manifest) Normalize() error {
	rules, err := m.manifestRules()
	if err != nil {
		return err
	}
	rules.normalize(m)
	return nil
}

// NormalizeAndValidate resolves a non-default profile once for both operations.
func (m *Manifest) NormalizeAndValidate() error {
	rules, err := m.manifestRules()
	if err != nil {
		return err
	}
	rules.normalize(m)
	return rules.validate(m)
}

func (rules ManifestRules) normalize(m *Manifest) {
	if m.SlotSeconds == 0 {
		m.SlotSeconds = DefaultSlotSeconds
	}
	if rules.Defaults != nil {
		rules.Defaults(m)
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
		m.Management.PublicitySlots = uint64(1 + (DefaultPublicitySeconds-1)/m.SlotSeconds)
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
	rules, err := m.manifestRules()
	if err != nil {
		return err
	}
	return rules.validate(m)
}

func (rules ManifestRules) validate(m *Manifest) error {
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
	if m.Limits.MaxBlockTransactions <= 0 || m.Limits.MaxBlockBytes <= 0 || m.Limits.PairMessages <= 0 || m.Limits.MaxInboundMessages <= 0 {
		return fail("limits must be positive")
	}
	if m.Management.CreateFee.IsZero() || m.Management.PublicitySlots == 0 {
		return fail("management createFee and publicitySlots must be positive")
	}
	for i, s := range m.Shards {
		if s.SPCTransfers && s.ID <= 1 {
			return fail("spcTransfers requires a child shard")
		}
		if s.SPCContracts && m.Contracts.Runtime != ContractRuntime {
			return fail("spcContracts requires contract runtime")
		}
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
	if m.Contracts.CrossMaxInput > shardcap.MaxCallInput {
		return fail("crossMaxInput exceeds %d bytes", shardcap.MaxCallInput)
	}
	if (m.Contracts.CrossSendGas != 0 || m.Contracts.CrossByteGas != 0 || m.Contracts.CrossMaxInput != 0) && m.Contracts.Runtime != ContractRuntime {
		return fail("cross-chain send parameters require contract/vm")
	}
	if m.Contracts.SourceWindow != 0 && m.Contracts.Runtime != ContractRuntime {
		return fail("sourceWindow requires contract/vm")
	}
	if r := m.Contracts.Runtime; r != "" && r != ContractRuntime {
		return fail("contracts.runtime must be empty or %q", ContractRuntime)
	}
	n := len(m.Shards[0].Members)
	if rules.Validate != nil {
		if err := rules.Validate(m); err != nil {
			return fail("%v", err)
		}
	} else if m.CheckpointSlots != 0 {
		return fail("profile does not accept checkpointSlots")
	}
	if n == 0 || n > 1<<16 {
		return fail("shards need 1..65536 members")
	}
	if m.Election != nil {
		if err := m.Election.Validate(m.Delay(), n); err != nil {
			return fail("%v", err)
		}
	}
	if m.Quorum <= 2*n/3 || m.Quorum > n {
		return fail("quorum must be in (2n/3, n] for n=%d", n)
	}
	ids, keys := map[string]bool{}, map[string]bool{}
	var total assetcap.Amount
	for _, s := range m.Shards {
		if d := s.Dynamic; d != nil {
			if s.Activation != 0 || d.Min.IsZero() || !d.Min.Less(d.Max) || s.Fees.GasPrice.Less(d.Min) || d.Max.Less(s.Fees.GasPrice) {
				return fail("invalid dynamic fee configuration on shard %d", s.ID)
			}
		}
		// Shards activating after slot 0 come from the root management
		// contract: they start empty with the platform's creation fees.
		if s.Activation != 0 && (len(s.Allocations) != 0 || s.Fees != m.Management.Fees) {
			return fail("created shard %d must start without allocations and with the management fees", s.ID)
		}
		if len(s.Members) != n {
			return fail("shard %d has %d members, every shard needs %d", s.ID, len(s.Members), n)
		}
		if s.Initial() && len(s.ParentBlock) > 0 {
			return fail("initial shard %d has a parent reference", s.ID)
		}
		if !s.Initial() {
			if len(s.ParentBlock) != 32 || bytes.Equal(s.ParentBlock, make([]byte, 32)) {
				return fail("shard %d needs a genesis parent block", s.ID)
			}
			parent, err := m.Shard(s.ID >> 1)
			if err != nil || s.Activation-parent.Activation < m.Delay() {
				return fail("shard %d lacks parent history", s.ID)
			}
			if err := rules.Registrations.checkChild(parent, &s); err != nil {
				return fail("%v", err)
			}
			continue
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

// PlatformID = sha256("gochainkit/shard/platform/v1\0" ‖ canonical CBOR of
// the stable parameters). Every consensus constant (clock, delay, topology,
// capacity, contracts, management, profile) is included; the shard list is not: each
// shard's genesis binds its own members, allocations, fees and activation
// slot, so registering a shard never changes another chain's identity.
func (m *Manifest) PlatformID() [32]byte {
	stable := *m
	// Explicit and implicit legacy prices must bind identically.
	if stable.Contracts.CrossMaxInput == capcontract.DefaultCrossMaxInput {
		stable.Contracts.CrossMaxInput = 0
	}
	if stable.Contracts.CrossSendGas == capcontract.DefaultCrossSendGas {
		stable.Contracts.CrossSendGas = 0
	}
	// Old manifests implicitly used 24 slots. Preserve their canonical CBOR.
	if stable.CheckpointSlots == shardcap.LegacyCheckpointSlots {
		stable.CheckpointSlots = 0
	}
	if stable.Profile == DefaultProfile {
		stable.Profile = ""
	}
	stable.Shards = nil
	data, e := wirecodec.Marshal(stable)
	if e != nil {
		panic(e) // only plain fields
	}
	return sha256.Sum256(append([]byte("gochainkit/shard/platform/v1\x00"), data...))
}

// Network is the shard's composed network name (D2), also the VM ChainID.
func (m *Manifest) Network(shard uint64) string {
	id := m.PlatformID()
	return "gck-shard/" + hex.EncodeToString(id[:]) + "/" + strconv.FormatUint(shard, 10)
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
		t[s.ID] = shardcap.Chain{Activation: s.Activation, ParentBlock: core.ID(s.ParentBlock), Authorization: core.ID(s.Authorization)}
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
	rules, err := m.manifestRules()
	if err != nil {
		return nil, err
	}
	return rules.register(m, s)
}

func (rules ManifestRules) register(m *Manifest, s Shard) (*Manifest, error) {
	if old, e := m.Shard(s.ID); e == nil {
		if !bytes.Equal(old.Authorization, s.Authorization) || old.Activation != s.Activation || !bytes.Equal(old.ParentBlock, s.ParentBlock) || !slices.EqualFunc(old.Members, s.Members, func(a, b Member) bool {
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
	if e := rules.validate(&out); e != nil {
		return nil, e
	}
	return &out, nil
}

// Validate checks election rules before generating keys or loading a platform.
func (el Election) Validate(k uint64, n int) error {
	if el.TermSlots/2 <= k || el.Seats == 0 || el.Seats > shardcap.MaxCommitteeMembers || el.MinSelfStake.IsZero() || el.RootMinSelfStake.Less(el.MinSelfStake) {
		return fmt.Errorf("election needs termSlots/2 above K=%d, 1..%d seats, positive minSelfStake and rootMinSelfStake >= minSelfStake", k, shardcap.MaxCommitteeMembers)
	}
	if el.AbsencePPM > 1_000_000 {
		return fmt.Errorf("absencePPM exceeds 1000000")
	}
	if _, err := el.RootMinSelfStake.MulUint64(assetcap.InitialShareRate); err != nil {
		return fmt.Errorf("registration bond exceeds share capacity")
	}
	if (n > shardcap.MaxMembers || el.Seats > shardcap.MaxMembers) && (n != shardcap.MaxCommitteeMembers || el.Seats != shardcap.MaxCommitteeMembers) {
		return fmt.Errorf("large committees require 21 genesis members and 21 seats")
	}

	return nil
}
