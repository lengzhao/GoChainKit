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
	"os"
	"strconv"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"gopkg.in/yaml.v3"
)

// KeyAlgorithm is the only member key algorithm (keystore/ed25519).
const KeyAlgorithm = "ed25519/gck-domain-v1"

// Defaults applied by Normalize before identity derivation.
const (
	DefaultSlotSeconds     = 2
	DefaultEpochSlots      = 100
	DefaultStateCommitment = "state-tree/v1"
	DefaultMaxBlockTxs     = 4000
	DefaultMaxBlockBytes   = 3 << 20
	DefaultMaxClaimMsgs    = 256
	maxTotalSupply         = uint64(1) << 63
)

type Manifest struct {
	Version         int       `yaml:"version" json:"version"`
	Name            string    `yaml:"name" json:"name"`
	ShardCount      uint32    `yaml:"shardCount" json:"shardCount"`
	GenesisTime     int64     `yaml:"genesisTime" json:"genesisTime"`
	SlotSeconds     int64     `yaml:"slotSeconds" json:"slotSeconds"`
	EpochSlots      uint64    `yaml:"epochSlots" json:"epochSlots"`
	Quorum          int       `yaml:"quorum,omitempty" json:"quorum"`
	StateCommitment string    `yaml:"stateCommitment" json:"stateCommitment"`
	Limits          Limits    `yaml:"limits" json:"limits"`
	Contracts       Contracts `yaml:"contracts,omitempty" json:"contracts"`
	Shards          []Shard   `yaml:"shards" json:"shards"`
}
type Limits struct {
	MaxBlockTransactions int `yaml:"maxBlockTransactions" json:"maxBlockTransactions"`
	MaxBlockBytes        int `yaml:"maxBlockBytes" json:"maxBlockBytes"`
	MaxClaimMessages     int `yaml:"maxClaimMessages" json:"maxClaimMessages"`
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
	ID          uint32       `yaml:"id" json:"id"`
	Members     []Member     `yaml:"members" json:"members"`
	Allocations []Allocation `yaml:"allocations,omitempty" json:"allocations"`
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
	if m.EpochSlots == 0 {
		m.EpochSlots = DefaultEpochSlots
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
	if m.Version != 1 {
		return fail("version must be 1")
	}
	if m.Name == "" || len(m.Name) > 64 {
		return fail("name must be 1..64 bytes")
	}
	if m.ShardCount == 0 || int(m.ShardCount) != len(m.Shards) {
		return fail("shardCount must equal the number of shards (>0)")
	}
	if m.GenesisTime <= 0 || m.SlotSeconds <= 0 || m.SlotSeconds > 3600 || m.EpochSlots == 0 {
		return fail("genesisTime, slotSeconds (1..3600) and epochSlots must be positive")
	}
	if m.Limits.MaxBlockTransactions <= 0 || m.Limits.MaxBlockBytes <= 0 || m.Limits.MaxClaimMessages <= 0 {
		return fail("limits must be positive")
	}
	if r := m.Contracts.Runtime; r != "" && r != ContractRuntime {
		return fail("contracts.runtime must be empty or %q", ContractRuntime)
	}
	n := len(m.Shards[0].Members)
	if n == 0 {
		return fail("shards need members")
	}
	if m.Quorum <= 2*n/3 || m.Quorum > n {
		return fail("quorum must be in (2n/3, n] for n=%d", n)
	}
	ids, keys := map[string]bool{}, map[string]bool{}
	var total uint64
	for i, s := range m.Shards {
		if s.ID != uint32(i) {
			return fail("shard %d listed at position %d; shards must be ordered 0..N-1", s.ID, i)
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
		for _, a := range s.Allocations {
			if a.Amount == 0 {
				return fail("zero allocation in shard %d", s.ID)
			}
			if h := m.Home(assetcap.Address(a.Address)); h != s.ID {
				return fail("allocation %x belongs to shard %d, not %d", a.Address[:], h, s.ID)
			}
			if a.Amount > maxTotalSupply-total {
				return fail("total allocation exceeds 2^63")
			}
			total += a.Amount
		}
	}
	return nil
}

// PlatformID = sha256("gochainkit/shard/platform/v1\0" ‖ canonical JSON).
func (m *Manifest) PlatformID() [32]byte {
	data, e := json.Marshal(m)
	if e != nil {
		panic(e) // only plain fields
	}
	return sha256.Sum256(append([]byte("gochainkit/shard/platform/v1\x00"), data...))
}

// Network is the shard's composed network name (D2), also the VM ChainID.
func (m *Manifest) Network(shard uint32) string {
	id := m.PlatformID()
	return "gck-shard/" + hex.EncodeToString(id[:]) + "/" + strconv.FormatUint(uint64(shard), 10)
}

// Home is the shard owning an account address (D5).
func (m *Manifest) Home(a assetcap.Address) uint32 {
	return asset.Home(a, m.ShardCount)
}

// Shard returns shard id, or an error when it does not exist.
func (m *Manifest) Shard(id uint32) (*Shard, error) {
	if id >= m.ShardCount {
		return nil, fmt.Errorf("shard %d not in platform (%d shards)", id, m.ShardCount)
	}
	return &m.Shards[id], nil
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
