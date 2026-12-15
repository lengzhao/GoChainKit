// Neighbor header verification (consensus.md §7): a shard checks the headers
// of each neighbor against that neighbor's manifest identity only (binding,
// members, rule parameters, layout), never its state.
package poa

import (
	"bytes"
	"context"
	"fmt"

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
	// Epochs is the neighbor's pre-authorized handover schedule (S5x).
	Epochs []MemberEpoch `json:"epochs,omitempty"`
	// Genesis is composed.EncodeNeighbor of the neighbor's genesis block,
	// whose ID must equal Layout.Genesis[Layout.Shard].
	Genesis []byte `json:"genesis"`
	// Rule selects the finality rule of this neighbor: "" (FFG votes) or
	// "bs2p" (S5x block-signature votes).
	Rule string `json:"rule,omitempty"`
	// Placeholders accepts the neighbor's S5x deterministic placeholders
	// (unsigned; the consecutive cap is enforced by that shard's own nodes).
	Placeholders bool `json:"placeholders,omitempty"`
	// Claims accepts the neighbor's S5.9 signed finality declarations
	// (ClaimChoice); their ancestry is checked on the neighbor's header chain.
	Claims bool `json:"claims,omitempty"`
}

// NeighborVerifierConfig carries the platform-wide PoA rule parameters.
type NeighborVerifierConfig struct {
	GenesisTime int64           `json:"genesisTime"`
	SlotSeconds int64           `json:"slotSeconds"`
	Shards      []NeighborShard `json:"shards"`
}

// NeighborVerifierDeps holds the signature verifier.
type NeighborVerifierDeps struct {
	Verifier Verifier `json:"verifier"`
}

type neighborShard struct {
	layout  *shardcap.Layout
	genesis composed.Envelope
	head    shardcap.NeighborHeader
	rule    *Rules
	choice  interface {
		ValidateFinality(ctx context.Context, parent, b composed.Envelope) error
	}
	bs2p    bool
	members *Provider
}

// NeighborVerifier implements cap/shard.NeighborVerifier for composed PoA
// shards: proposer schedule and seal, finality certificate and link shape.
// Whether a neighbor's own references are canonical on its neighbors is that
// shard's quorum's responsibility; finality evidence covers it (§7).
type NeighborVerifier struct {
	shards map[uint32]*neighborShard
}

// NewNeighborVerifier builds the verifier for the listed neighbors.
func NewNeighborVerifier(c NeighborVerifierConfig, d NeighborVerifierDeps) (*NeighborVerifier, error) {
	v := d.Verifier
	if v == nil || len(c.Shards) == 0 {
		return nil, fmt.Errorf("neighbor verifier: shards and verifier required")
	}
	out := &NeighborVerifier{shards: map[uint32]*neighborShard{}}
	for _, s := range c.Shards {
		if s.Layout == nil || s.Layout.Validate() != nil {
			return nil, fmt.Errorf("neighbor verifier: invalid layout")
		}
		id := s.Layout.Shard
		if _, dup := out.shards[id]; dup {
			return nil, fmt.Errorf("neighbor verifier: shard %d listed twice", id)
		}
		g, e := composed.DecodeNeighbor(s.Genesis)
		if e != nil || g.Header.Height != 0 || g.ID() != s.Layout.Genesis[id] {
			return nil, fmt.Errorf("neighbor verifier: shard %d genesis does not match its layout", id)
		}
		members, e := NewMembers(MembersConfig{Members: s.Members, Epochs: s.Epochs})
		if e != nil {
			return nil, e
		}
		rule, e := New(Config{GenesisTime: c.GenesisTime, SlotSeconds: c.SlotSeconds, Placeholders: s.Placeholders}, Deps{Members: members, Verifier: v})
		if e != nil {
			return nil, e
		}
		n := &neighborShard{layout: s.Layout, genesis: g, rule: rule, bs2p: s.Rule == "bs2p", members: members}
		if n.bs2p {
			if n.choice, e = NewBlockVotes(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: v}); e != nil {
				return nil, e
			}
		} else if s.Claims {
			if n.choice, e = NewClaimChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: v}); e != nil {
				return nil, e
			}
		} else if n.choice, e = NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: v}); e != nil {
			return nil, e
		}
		if n.head, e = n.header(g, s.Genesis); e != nil {
			return nil, e
		}
		out.shards[id] = n
	}
	return out, nil
}

func (v *NeighborVerifier) shard(id uint32) (*neighborShard, error) {
	n, ok := v.shards[id]
	if !ok {
		return nil, fmt.Errorf("neighbor verifier: unknown shard %d", id)
	}
	return n, nil
}

// header maps a checked envelope onto the neutral header.
func (n *neighborShard) header(env composed.Envelope, raw []byte) (shardcap.NeighborHeader, error) {
	var f Finality
	if n.bs2p {
		b, e := BlockVotesState(env)
		if e != nil {
			return shardcap.NeighborHeader{}, e
		}
		// The root's signed header reports its existing finality; that
		// field is its declaration (S5.9).
		f = Finality{Justified: b.Justified, Finalized: b.Finalized, Claim: &b.Finalized}
	} else {
		var e error
		if f, e = HeaderFinality(env); e != nil {
			return shardcap.NeighborHeader{}, e
		}
	}
	h := shardcap.NeighborHeader{
		Shard: n.layout.Shard, ID: env.ID(), Parent: core.ID(string(env.Header.Parent)), Height: env.Header.Height,
		Score:     shardcap.NeighborScore{Justified: f.Justified.Height, View: env.Header.View, Height: env.Header.Height},
		Finalized: f.Finalized.Height, FinalizedID: core.ID(string(f.Finalized.ID)),
		Out: map[uint32][]byte{}, Refs: map[uint32]core.ID{}, Raw: bytes.Clone(raw),
		Signer: core.ID(string(env.Header.Producer)), Epoch: n.members.EpochAt(env.Header.Height),
	}
	if f.Claim != nil && f.Claim.Height > 0 && len(env.Header.Producer) != 0 {
		h.Claim, h.ClaimID = f.Claim.Height, core.ID(string(f.Claim.ID))
	}
	slot, e := n.layout.Slot(env.Header.Height)
	if e != nil {
		return shardcap.NeighborHeader{}, e
	}
	for d, link := range env.Header.Links {
		if link != nil {
			nb := n.layout.Edge(slot, d).Neighbor
			h.Out[nb] = bytes.Clone(link.Out)
			if len(link.Ref) != 0 {
				h.Refs[nb] = core.ID(string(link.Ref))
			}
		}
	}
	return h, nil
}

func (v *NeighborVerifier) Genesis(shard uint32) (shardcap.NeighborHeader, error) {
	n, e := v.shard(shard)
	if e != nil {
		return shardcap.NeighborHeader{}, e
	}
	return n.head.Clone(), nil
}

func (v *NeighborVerifier) Link(shard uint32, raw []byte) (core.ID, core.ID, error) {
	if _, e := v.shard(shard); e != nil {
		return "", "", e
	}
	env, e := composed.DecodeNeighbor(raw)
	if e != nil {
		return "", "", e
	}
	return env.ID(), core.ID(string(env.Header.Parent)), nil
}

func (v *NeighborVerifier) Verify(ctx context.Context, shard uint32, raw []byte, parent shardcap.NeighborHeader) (shardcap.NeighborHeader, error) {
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
	if e := n.choice.ValidateFinality(ctx, pe, env); e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d finality: %w", shard, e)
	}
	// The rule checks the exact timestamp, proposer(h, view), the view
	// transition and, for fill blocks, the timeout certificate's quorum.
	if e := n.rule.Validate(ctx, nil, pe, env, true); e != nil {
		return shardcap.NeighborHeader{}, fmt.Errorf("shard %d seal: %w", shard, e)
	}
	return n.header(env, raw)
}

// links checks the neighbor's link vector against its layout: entries exactly
// on live edges, 32-byte out roots, no reference before the reference period,
// the genesis as first reference to an activation slot, and a predecessor
// exactly when the edge has referenced before.
func (n *neighborShard) links(parent, h composed.Header) error {
	l := n.layout
	if len(h.Links) != shardcap.Directions {
		return fmt.Errorf("header needs %d links", shardcap.Directions)
	}
	slot, e := l.Slot(h.Height)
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
		case edge.Target == l.Activation[edge.Neighbor]:
			if string(link.Ref) != string(l.Genesis[edge.Neighbor]) {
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

func (v *NeighborVerifier) OutRoot(h shardcap.NeighborHeader, nextHop uint32, items [][]byte) ([]byte, error) {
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
