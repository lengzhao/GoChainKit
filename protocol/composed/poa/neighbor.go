// Neighbor header verification (consensus.md §7): a shard checks the headers
// of each neighbor against that neighbor's manifest identity only (binding,
// members, rule parameters, layout), never its state.
package poa

import (
	"bytes"
	"context"
	"fmt"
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
	// EmptyBlocks matches the neighbor's poa.Config.EmptyBlocks.
	EmptyBlocks bool `json:"emptyBlocks,omitempty"`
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
	topo    shardcap.Topology
	genesis composed.Envelope
	members []valcap.Member // genesis set
	head    shardcap.NeighborHeader
	rule    *Rules
	choice  *Choice
}

// NeighborVerifier implements cap/shard.NeighborVerifier for composed PoA
// shards: proposer schedule and seal, finality certificate and link shape.
// Whether a neighbor's own references are canonical on its neighbors is that
// shard's quorum's responsibility; finality evidence covers it (§7).
type NeighborVerifier struct {
	cfg      NeighborVerifierConfig
	verifier Verifier
	topo     shardcap.Topology
	mu       sync.RWMutex
	shards   map[uint64]*neighborShard
	failed   error // first dynamic addition that failed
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
		d.Topology.Watch(out.adopt)
	}
	return out, nil
}

// adopt adds every newly adopted neighbor of Self. Failures are kept and
// reported by every later query of that shard, which therefore stays
// unverifiable rather than being judged on a partial identity.
func (v *NeighborVerifier) adopt(table map[uint64]shardcap.Chain, added []shardcap.Spec) {
	self := v.cfg.Self.Shard
	for _, sp := range added {
		if sp.ID == self || (sp.ID != self>>1 && sp.ID>>1 != self) {
			continue
		}
		v.mu.RLock()
		_, known := v.shards[sp.ID]
		v.mu.RUnlock()
		if known {
			continue
		}
		l := v.cfg.Self.Clone()
		l.Shard, l.Chains = sp.ID, table
		if e := v.add(NeighborShard{Layout: l, Members: sp.Members, Genesis: sp.Genesis, EmptyBlocks: true}); e != nil {
			v.mu.Lock()
			if v.failed == nil {
				v.failed = fmt.Errorf("neighbor verifier: adopting shard %d: %w", sp.ID, e)
			}
			v.mu.Unlock()
		}
	}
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
	// The neighbor's set follows its header chain: every check runs
	// under the set its parent header carries (WithSet).
	members, e := NewGoverned(GovernedConfig{Members: s.Members})
	if e != nil {
		return e
	}
	// A shard created later starts at its activation slot: its local
	// height h is global slot Activation+h.
	act := s.Layout.Chains[id].Activation
	hi, off := bits.Mul64(act, uint64(c.SlotSeconds))
	if c.SlotSeconds <= 0 || hi != 0 || off > uint64(1<<63-1-c.GenesisTime) {
		return fmt.Errorf("neighbor verifier: shard %d activation overflows the clock", id)
	}
	rule, e := New(Config{GenesisTime: c.GenesisTime + int64(off), SlotSeconds: c.SlotSeconds, EmptyBlocks: s.EmptyBlocks}, Deps{Members: members, Verifier: v.verifier})
	if e != nil {
		return e
	}
	choice, e := NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: v.verifier})
	if e != nil {
		return e
	}
	n := &neighborShard{layout: s.Layout, topo: v.topo, genesis: g, members: clone(s.Members), rule: rule, choice: choice}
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
		if v.failed != nil {
			return nil, v.failed
		}
		return nil, fmt.Errorf("neighbor verifier: unknown shard %d", id)
	}
	return n, nil
}

// header maps a checked envelope onto the neutral header, carrying the
// parent's signed-block count and fault streak forward; set signs env and,
// unless replaced by an announcement, the next block.
func (n *neighborShard) header(env composed.Envelope, raw []byte, parent shardcap.NeighborHeader, set []valcap.Member) (shardcap.NeighborHeader, error) {
	f, e := HeaderFinality(env)
	if e != nil {
		return shardcap.NeighborHeader{}, e
	}
	empty := composed.IsEmpty(env)
	signed, faults := parent.Score.Signed, uint64(0)
	if env.Header.Height > 0 && !empty {
		signed++
	}
	if env.Header.Height > 0 && empty {
		faults = parent.Faults + 1
	}
	h := shardcap.NeighborHeader{
		Shard: n.layout.Shard, ID: env.ID(), Parent: core.ID(string(env.Header.Parent)), Height: env.Header.Height, Empty: empty, Faults: faults,
		Members:   shardcap.AppendMembers(nil, set),
		Score:     shardcap.NeighborScore{Justified: f.Justified.Height, View: env.Header.View, Height: env.Header.Height, Signed: signed},
		Finalized: f.Finalized.Height, FinalizedID: core.ID(string(f.Finalized.ID)),
		Out: map[uint64][]byte{}, Refs: map[uint64]core.ID{}, Raw: bytes.Clone(raw),
	}
	// A present link's neighbor is fixed by the tree; links() checked
	// that the edge is live at the header's slot.
	for d, link := range env.Header.Links {
		if link != nil {
			nb, ok := shardcap.Neighbor(n.layout.Shard, d)
			if !ok {
				return shardcap.NeighborHeader{}, fmt.Errorf("link %d without a neighbor", d)
			}
			h.Out[nb] = bytes.Clone(link.Out)
			if len(link.Ref) != 0 {
				h.Refs[nb] = core.ID(string(link.Ref))
			}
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
	if e := n.choice.ValidateFinality(ctx, pe, env); e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d finality: %w", shard, e)
	}
	// The rule checks the exact timestamp, proposer(h, view), the view
	// transition and, for fill blocks, the timeout certificate's quorum;
	// for empty blocks the slot position and the absence of a seal.
	if composed.IsEmpty(env) {
		if e := n.emptyOut(h); e != nil {
			return shardcap.NeighborHeader{}, fmt.Errorf("shard %d empty block: %w", shard, e)
		}
	}
	if e := n.rule.Validate(ctx, nil, pe, env, true); e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d seal: %w", shard, e)
	}
	return n.header(env, raw, parent, set)
}

// set returns the members signing h: the set its parent header carries, or
// the set h announces. Rules.Expected then requires the announcement exactly
// when the set differs from the parent's. Header-only verification cannot
// tell whether the neighbor's parent shard voted the change; full nodes
// check it by executing the neighbor (governed.go), and local verification
// trusts them (2026-12-16-architecture.md §1).
func (n *neighborShard) set(parent shardcap.NeighborHeader, h composed.Header) ([]valcap.Member, error) {
	set := n.members
	if len(parent.Members) != 0 {
		ms, rest, e := shardcap.ReadMembers(parent.Members)
		if e != nil || len(rest) != 0 {
			return nil, fmt.Errorf("parent header member set: %v", e)
		}
		set = ms
	}
	c, e := DecodeConsensusV2(h.Consensus)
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
	if len(h.Links) != shardcap.Directions {
		return fmt.Errorf("header needs %d links", shardcap.Directions)
	}
	slot, e := n.layout.Slot(h.Height)
	if e != nil {
		return e
	}
	l, e := shardcap.At(n.layout, n.topo, slot)
	if e != nil {
		return e
	}
	var zero [shardcap.HashSize]byte
	for d, link := range h.Links {
		edge := l.Edge(slot, d)
		switch {
		case edge.State == shardcap.Absent:
			if link != nil {
				return fmt.Errorf("link %d without a neighbor", d)
			}
			continue
		case link == nil || len(link.Out) != shardcap.HashSize:
			return fmt.Errorf("link %d missing", d)
		case edge.State == shardcap.Early:
			if len(link.Ref) != 0 {
				return fmt.Errorf("link %d references early", d)
			}
			continue
		case len(link.Ref) != shardcap.HashSize || bytes.Equal(link.Ref, zero[:]):
			return fmt.Errorf("link %d reference malformed", d)
		case edge.Target == l.Chains[edge.Neighbor].Activation:
			if string(link.Ref) != string(l.Genesis(edge.Neighbor)) {
				return fmt.Errorf("link %d must reference the genesis of shard %d", d, edge.Neighbor)
			}
			continue
		}
		hasPrev := len(parent.Links) == shardcap.Directions && parent.Links[d] != nil && len(parent.Links[d].Ref) != 0
		if hasPrev == (edge.Target == edge.Start) {
			return fmt.Errorf("link %d reference continuity broken", d)
		}
	}
	return nil
}

// emptyOut requires every out root of an unsigned empty block to commit the
// empty list. Empty blocks only consume forced inputs and, while transfers
// go to direct neighbors only, derive no message; without a producer
// signature nothing else would vouch for a non-empty list.
func (n *neighborShard) emptyOut(h composed.Header) error {
	slot, e := n.layout.Slot(h.Height)
	if e != nil {
		return e
	}
	for d, link := range h.Links {
		if link == nil {
			continue
		}
		nb, _ := shardcap.Neighbor(n.layout.Shard, d)
		want := shardcap.OutRoot(n.layout.Platform, n.layout.Shard, slot, nb, nil)
		if !bytes.Equal(link.Out, want) {
			return fmt.Errorf("link %d commits messages", d)
		}
	}
	return nil
}

func (v *NeighborVerifier) OutRoot(h shardcap.NeighborHeader, nextHop uint64, items [][]byte) ([]byte, error) {
	n, e := v.shard(h.Shard)
	if e != nil {
		return nil, e
	}
	slot, e := n.layout.Slot(h.Height)
	if e != nil {
		return nil, e
	}
	msgs := make([]shardcap.Envelope, len(items))
	for i, it := range items {
		if msgs[i], e = shardcap.DecodeEnvelope(it); e != nil {
			return nil, e
		}
		if msgs[i].Platform != n.layout.Platform || msgs[i].NextHop != nextHop {
			return nil, fmt.Errorf("envelope %d not addressed to shard %d", i, nextHop)
		}
	}
	return shardcap.OutRoot(n.layout.Platform, n.layout.Shard, slot, nextHop, msgs), nil
}

var _ shardcap.NeighborVerifier = (*NeighborVerifier)(nil)
