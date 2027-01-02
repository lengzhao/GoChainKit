// Neighbor header verification (consensus.md §7): a shard checks the headers
// of each neighbor against that neighbor's manifest identity only (binding,
// members, rule parameters, layout), never its state.
package poa

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/bits"
	"sync"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// NeighborShard is one neighbor's identity as derived from the manifest.
type NeighborShard struct {
	// Layout is the neighbor's own layout; it fixes its slots, edges and
	// out-root domain.
	Layout  *shardcap.Layout `json:"layout"`
	Members []valcap.Member  `json:"members"`
	// Genesis is composed.EncodeNeighbor of the neighbor's genesis block,
	// whose ID must equal Layout.Genesis(Layout.Shard).
	Genesis []byte `json:"genesis"`
	// PlaceholderBlocks matches the neighbor's poa.Config.PlaceholderBlocks.
	PlaceholderBlocks bool `json:"placeholderBlocks,omitempty"`
	// FixedMembers uses the static PoA roster, with no announcements.
	FixedMembers bool `json:"fixedMembers,omitempty"`
}

// NeighborVerifierConfig carries the platform-wide PoA rule parameters;
// GenesisTime is the platform's (slot 0).
type NeighborVerifierConfig struct {
	GenesisTime int64           `json:"genesisTime"`
	SlotSeconds int64           `json:"slotSeconds"`
	Shards      []NeighborShard `json:"shards"`
	// Self is the verifying shard's own layout. With a dynamic topology it
	// names the shard whose newly adopted neighbors this verifier adds and
	// supplies their platform constants (platform, K, pair quota).
	Self *shardcap.Layout `json:"self,omitempty"`
}

// NeighborVerifierDeps holds the signature verifier and, for shards
// registered at run time, the node's adopted topology.
type NeighborVerifierDeps struct {
	Verifier Verifier          `json:"verifier"`
	Topology shardcap.Topology `json:"topology,omitempty"`
}

type neighborShard struct {
	layout  *shardcap.Layout // static part; the table comes from topology
	topo    shardcap.TopologyReader
	genesis composed.Envelope
	members []valcap.Member // genesis set
	fixed   bool
	head    shardcap.NeighborHeader
	rule    *Rules
}

// NeighborVerifier implements cap/shard.NeighborVerifier for composed PoA
// shards: proposer schedule and seal, finality certificate and link shape.
// Whether a neighbor's own references are canonical on its neighbors is that
// shard's quorum's responsibility; finality evidence covers it (§7).
type NeighborVerifier struct {
	cfg         NeighborVerifierConfig
	verifier    Verifier
	topo        shardcap.TopologyReader
	pending     *NeighborVerifier
	mu          sync.RWMutex
	shards      map[uint64]*neighborShard
	unsubscribe func()
}

// NewNeighborVerifier builds the verifier for the listed neighbors. With a
// topology it also verifies the neighbors of Self adopted later: they are
// added before the topology's horizon reaches their activation slot.
func NewNeighborVerifier(c NeighborVerifierConfig, d NeighborVerifierDeps) (*NeighborVerifier, error) {
	if d.Verifier == nil || (len(c.Shards) == 0 && d.Topology == nil) {
		return nil, fmt.Errorf("neighbor verifier: shards and verifier required")
	}
	if d.Topology != nil && (c.Self == nil || c.Self.Validate() != nil) {
		return nil, fmt.Errorf("neighbor verifier: a dynamic topology needs the verifying shard's layout")
	}
	out := &NeighborVerifier{cfg: c, verifier: d.Verifier, topo: d.Topology, shards: map[uint64]*neighborShard{}}
	for _, s := range c.Shards {
		if e := out.add(s); e != nil {
			return nil, e
		}
	}
	if d.Topology != nil {
		stop, err := d.Topology.Subscribe(out.adopt)
		if err != nil {
			return nil, err
		}
		out.unsubscribe = stop
	}
	return out, nil
}

func (v *NeighborVerifier) Close(context.Context) error {
	if v.unsubscribe != nil {
		v.unsubscribe()
	}
	return nil
}

// CandidateVerifier exposes only the private verifier for this exact update.
func (v *NeighborVerifier) CandidateVerifier(u *shardcap.NeighborUpdate) (shardcap.NeighborVerifier, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.pending == nil || v.pending.topo != u {
		return nil, fmt.Errorf("neighbor verifier: no matching preparation")
	}
	return v.pending, nil
}

func (v *NeighborVerifier) adopt(_ context.Context, u *shardcap.NeighborUpdate) (func(bool), error) {
	v.mu.RLock()
	candidate := &NeighborVerifier{cfg: v.cfg, verifier: v.verifier, topo: u, shards: maps.Clone(v.shards)}
	v.mu.RUnlock()
	if err := candidate.addSpecs(u.Table, u.Added); err != nil {
		return nil, err
	}
	v.mu.Lock()
	v.pending = candidate
	v.mu.Unlock()
	return func(commit bool) {
		v.mu.Lock()
		defer v.mu.Unlock()
		v.pending = nil
		if commit {
			for id, n := range candidate.shards {
				if _, known := v.shards[id]; !known {
					live := *n
					live.topo = v.topo
					v.shards[id] = &live
				}
			}
		}
	}, nil
}

func (v *NeighborVerifier) addSpecs(snapshot *shardcap.TopologySnapshot, added []shardcap.Spec) error {
	self := v.cfg.Self.Shard
	for _, sp := range added {
		if sp.ID == self || (sp.ID != self>>1 && sp.ID>>1 != self) {
			continue
		}
		v.mu.RLock()
		existing, known := v.shards[sp.ID]
		v.mu.RUnlock()
		if known {
			if existing.head.ID != v.cfg.Self.WithSnapshot(snapshot).Genesis(sp.ID) {
				return fmt.Errorf("conflicting prepared genesis %d", sp.ID)
			}
			continue
		}
		l := v.cfg.Self.WithSnapshot(snapshot)
		l.Shard = sp.ID
		if e := v.add(NeighborShard{Layout: l, Members: sp.Members, Genesis: sp.Genesis, PlaceholderBlocks: true}); e != nil {
			return fmt.Errorf("neighbor verifier: adopting shard %d: %w", sp.ID, e)
		}
	}
	return nil
}

func (v *NeighborVerifier) add(s NeighborShard) error {
	c := v.cfg
	if s.Layout == nil || s.Layout.Validate() != nil {
		return fmt.Errorf("neighbor verifier: invalid layout")
	}
	id := s.Layout.Shard
	g, e := composed.DecodeNeighbor(s.Genesis)
	if e != nil || g.Header.Height != 0 || g.ID() != s.Layout.Genesis(id) {
		return fmt.Errorf("neighbor verifier: shard %d genesis does not match its layout", id)
	}
	// Static members are committed by genesis. Only governed neighbors
	// can announce a different set in a subsequent header.
	var members valcap.Provider
	if s.FixedMembers {
		members, e = NewMembers(MembersConfig{Members: s.Members})
	} else {
		var governed *Governed
		governed, e = NewGoverned(GovernedConfig{Members: s.Members})
		if e == nil {
			governed.headerOnly = true
			members = governed
		}
	}
	if e != nil {
		return e
	}
	// A shard created later starts at its activation slot: its local
	// height h is global slot Activation+h.
	act := s.Layout.Start(id)
	var refs composed.NeighborRefs
	if act > 0 {
		anchor := s.Layout.ParentBlock(id)
		if len(anchor) != 32 || anchor == core.ID(make([]byte, 32)) {
			return fmt.Errorf("missing genesis anchor for shard %d", id)
		}
		copy(refs[shardcap.Parent][:], anchor)
	}
	if g.Header.NeighborRefs != refs {
		return fmt.Errorf("wrong genesis links for shard %d", id)
	}
	hi, off := bits.Mul64(act, uint64(c.SlotSeconds))
	if c.SlotSeconds <= 0 || hi != 0 || off > uint64(1<<63-1-c.GenesisTime) {
		return fmt.Errorf("neighbor verifier: shard %d activation overflows the clock", id)
	}
	var startup uint64
	if s.Layout.Start(s.Layout.Shard) > 0 {
		startup = 2 * s.Layout.Delay
	}
	rule, e := New(Config{Startup: startup, GenesisTime: c.GenesisTime + int64(off), SlotSeconds: c.SlotSeconds, PlaceholderBlocks: s.PlaceholderBlocks}, Deps{Members: members, Verifier: v.verifier})
	if e != nil {
		return e
	}
	if s.FixedMembers {
		header := g.Header
		header.Timestamp = c.GenesisTime + int64(off)
		expected, err := rule.Genesis(header)
		if err != nil {
			return err
		}
		if !bytes.Equal(expected, g.Header.Consensus) {
			return fmt.Errorf("neighbor %d static roster differs from genesis", id)
		}
	}
	n := &neighborShard{fixed: s.FixedMembers, layout: s.Layout, topo: v.topo, genesis: g, members: clone(s.Members), rule: rule}
	if n.head, e = n.header(g, s.Genesis, shardcap.NeighborHeader{}, n.members); e != nil {
		return e
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, dup := v.shards[id]; dup {
		return fmt.Errorf("neighbor verifier: shard %d listed twice", id)
	}
	v.shards[id] = n
	return nil
}

func (v *NeighborVerifier) shard(id uint64) (*neighborShard, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	n, ok := v.shards[id]
	if !ok {
		return nil, fmt.Errorf("neighbor verifier: unknown shard %d", id)
	}
	return n, nil
}

// header maps a checked envelope onto the neutral header, carrying the
// parent's signed-block count forward; set signs env and,
// unless replaced by an announcement, the next block.
func (n *neighborShard) header(env composed.Envelope, raw []byte, parent shardcap.NeighborHeader, set []valcap.Member) (shardcap.NeighborHeader, error) {
	placeholder := composed.IsPlaceholder(env)
	signed := parent.Score.Signed
	if env.Header.Height > 0 && !placeholder {
		signed++
	}
	h := shardcap.NeighborHeader{
		Shard: n.layout.Shard, ID: env.ID(), Parent: core.ID(string(env.Header.Parent)), Height: env.Header.Height, Placeholder: placeholder,
		Score: shardcap.NeighborScore{View: env.Header.View, Height: env.Header.Height, Signed: signed},
		Live:  map[uint64]bool{}, Refs: map[uint64]core.ID{}, Raw: bytes.Clone(raw),
	}
	if !n.fixed {
		h.Members = shardcap.AppendMembers(nil, set)
	}
	slot, err := n.layout.Slot(env.Header.Height)
	if err != nil {
		return h, err
	}
	l := n.layout
	if env.Header.Height > 0 {
		l, err = shardcap.At(n.layout, n.topo, slot)
	}
	if err != nil {
		return h, err
	}
	for d, ref := range env.Header.NeighborRefs {
		edge := l.Edge(slot, d)
		if edge.State == shardcap.Absent {
			continue
		}
		h.Live[edge.Neighbor] = true
		if ref != ([32]byte{}) {
			h.Refs[edge.Neighbor] = core.ID(ref[:])
		}
	}
	return h, nil
}

func (v *NeighborVerifier) Genesis(shard uint64) (shardcap.NeighborHeader, error) {
	n, e := v.shard(shard)
	if e != nil {
		return shardcap.NeighborHeader{}, e
	}
	return n.head.Clone(), nil
}

func (v *NeighborVerifier) Link(shard uint64, raw []byte) (core.ID, core.ID, error) {
	if _, e := v.shard(shard); e != nil {
		return "", "", e
	}
	env, e := composed.DecodeNeighbor(raw)
	if e != nil {
		return "", "", e
	}
	return env.ID(), core.ID(string(env.Header.Parent)), nil
}

func (v *NeighborVerifier) Verify(ctx context.Context, shard uint64, raw []byte, parent shardcap.NeighborHeader) (shardcap.NeighborHeader, error) {
	n, e := v.shard(shard)
	if e != nil {
		return shardcap.NeighborHeader{}, e
	}
	env, e := composed.DecodeNeighbor(raw)
	if e != nil {
		return shardcap.NeighborHeader{}, e
	}
	pe := n.genesis
	if parent.Height > 0 {
		if pe, e = composed.DecodeNeighbor(parent.Raw); e != nil {
			return shardcap.NeighborHeader{}, e
		}
	}
	if env.Header.Type != n.genesis.Header.Type || env.Header.Version != n.genesis.Header.Version {
		return shardcap.NeighborHeader{}, fmt.Errorf("wrong neighbor type or version")
	}
	if e := env.Header.RestoreTime(n.rule); e != nil {
		return shardcap.NeighborHeader{}, e
	}
	h := env.Header
	if !bytes.Equal(h.Binding, n.genesis.Header.Binding) || pe.ID() != parent.ID {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d header binding or parent mismatch", shard)
	}
	if h.Height != pe.Header.Height+1 || core.ID(string(h.Parent)) != parent.ID {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d header does not extend its parent", shard)
	}
	if e := n.links(pe.Header, h); e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d: %w", shard, e)
	}
	set, e := n.set(parent, h)
	if e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d members: %w", shard, e)
	}
	ctx = WithSet(ctx, set)
	if e := n.rule.Validate(ctx, nil, pe, env, true); e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d seal: %w", shard, e)
	}
	return n.header(env, raw, parent, set)
}

// set returns the members signing h: the set its parent header carries, or
// the set h announces. Rules.Expected then requires the announcement exactly
// when the set differs from the parent's. Header-only verification cannot
// tell whether the neighbor elected the announced set; full nodes
// check it by executing the neighbor (governed.go), and local verification
// trusts them (docs/sharding/verification-modes.md).
func (n *neighborShard) set(parent shardcap.NeighborHeader, h composed.Header) ([]valcap.Member, error) {
	if n.fixed {
		return n.members, nil
	}
	set := n.members
	if len(parent.Members) != 0 {
		ms, rest, e := shardcap.ReadCommittee(parent.Members)
		if e != nil || len(rest) != 0 {
			return nil, fmt.Errorf("parent header member set: %v", e)
		}
		set = ms
	}
	c, e := HeaderCommittee(h)
	if e != nil {
		return nil, e
	}
	if c.Announce != nil {
		return c.Announce, nil
	}
	return set, nil
}

// links checks the neighbor's link vector against its layout: entries exactly
// on live edges, 32-byte out roots, no reference before the reference period,
// the genesis as first reference to an activation slot, and a predecessor
// exactly when the edge has referenced before.
func (n *neighborShard) links(parent, h composed.Header) error {
	slot, e := n.layout.Slot(h.Height)
	if e != nil {
		return e
	}
	l, e := shardcap.At(n.layout, n.topo, slot)
	if e != nil {
		return e
	}
	var zero [shardcap.HashSize]byte
	for d, ref := range h.NeighborRefs {
		edge := l.Edge(slot, d)
		if edge.State != shardcap.Referencing {
			if ref != zero {
				return fmt.Errorf("unexpected neighbor reference %d", d)
			}
			continue
		}
		if ref == zero {
			return fmt.Errorf("missing reference %d", d)
		}
		if edge.Target == l.Start(edge.Neighbor) {
			if core.ID(ref[:]) != l.Genesis(edge.Neighbor) {
				return fmt.Errorf("wrong genesis reference %d", d)
			}
			continue
		}
		hasPrev := parent.NeighborRefs[d] != zero
		if hasPrev == l.FirstReference(d, edge) {
			return fmt.Errorf("link %d reference continuity broken", d)
		}
	}
	return nil
}

func (v *NeighborVerifier) ValidateList(h shardcap.NeighborHeader, nextHop uint64, items [][]byte) error {
	if _, err := v.shard(h.Shard); err != nil {
		return err
	}
	for i, raw := range items {
		if err := shardcap.ValidateRoute(raw, h.Shard, nextHop); err != nil {
			return fmt.Errorf("envelope %d: %w", i, err)
		}
	}
	return nil
}

var _ shardcap.NeighborVerifier = (*NeighborVerifier)(nil)
