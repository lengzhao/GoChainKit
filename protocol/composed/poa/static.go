// Provider supplies a frozen, ordered consensus membership configuration.
package poa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	cap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type MembersConfig struct {
	Members []cap.Member `json:"members"`
	// Epochs is the S5x pre-authorized handover schedule (experiment only):
	// member sets fixed at genesis, epoch i+1 producing heights >= Epochs[i].From,
	// each the same size as Members.
	// It is part of the identity, so no running node can add or move one.
	Epochs []MemberEpoch `json:"epochs,omitempty"`
}

// MemberEpoch is one pre-authorized member set and its first height.
type MemberEpoch struct {
	From    uint64       `json:"from"`
	Members []cap.Member `json:"members"`
}

type Provider struct {
	members []cap.Member
	id      core.ID
	// epochs (S5x): sets[0] is members; sets[i] starts at from[i-1].
	sets [][]cap.Member
	ids  []core.ID
	from []uint64
}

func clone(ms []cap.Member) []cap.Member {
	out := make([]cap.Member, len(ms))
	for i, m := range ms {
		out[i] = m
		out[i].Key.Bytes = bytes.Clone(m.Key.Bytes)
	}
	return out
}
func field(b, v []byte) []byte {
	b = binary.BigEndian.AppendUint64(b, uint64(len(v)))
	return append(b, v...)
}
func NewMembers(c MembersConfig) (*Provider, error) {
	p, e := newStatic(c.Members)
	if e != nil || len(c.Epochs) == 0 {
		return p, e
	}
	b := []byte("GoChainKit/validators/epochs/v1\x00")
	b = field(b, []byte(p.id))
	p.sets, p.ids = [][]cap.Member{p.members}, []core.ID{p.id}
	var last uint64
	for _, ep := range c.Epochs {
		if ep.From <= last {
			return nil, fmt.Errorf("epoch validators: epoch heights must start above 0 and increase")
		}
		q, e := newStatic(ep.Members)
		if e != nil {
			return nil, e
		}
		// Support counts one fixed majority for every epoch
		// (shardcap.Support.Met): a larger later set would let a minority
		// of it pass, so every set has the genesis set's size.
		if len(q.members) != len(p.members) {
			return nil, fmt.Errorf("epoch validators: epoch at %d has %d members, genesis set %d", ep.From, len(q.members), len(p.members))
		}
		last = ep.From
		p.sets, p.ids, p.from = append(p.sets, q.members), append(p.ids, q.id), append(p.from, ep.From)
		b = binary.BigEndian.AppendUint64(b, ep.From)
		b = field(b, []byte(q.id))
	}
	h := sha256.Sum256(b)
	p.id = core.ID(string(h[:]))
	return p, nil
}

// EpochAt returns the epoch whose set produces height (0 without a schedule).
func (p *Provider) EpochAt(height uint64) uint32 {
	var i uint32
	for _, f := range p.from {
		if height >= f {
			i++
		}
	}
	return i
}

func newStatic(members []cap.Member) (*Provider, error) {
	c := MembersConfig{Members: members}
	if len(c.Members) == 0 {
		return nil, fmt.Errorf("static validators: empty set")
	}
	ids := map[core.ID]bool{}
	keys := map[string]bool{}
	b := []byte("GoChainKit/validators/static/v1\x00")
	b = binary.BigEndian.AppendUint64(b, uint64(len(c.Members)))
	for _, m := range c.Members {
		if m.ID == "" || m.Key.Algorithm == "" || len(m.Key.Bytes) == 0 || ids[m.ID] {
			return nil, fmt.Errorf("static validators: invalid or duplicate member")
		}
		k := field(nil, []byte(m.Key.Algorithm))
		k = field(k, m.Key.Bytes)
		if keys[string(k)] {
			return nil, fmt.Errorf("static validators: duplicate public key")
		}
		ids[m.ID] = true
		keys[string(k)] = true
		b = field(b, []byte(m.ID))
		b = field(b, []byte(m.Key.Algorithm))
		b = field(b, m.Key.Bytes)
	}
	h := sha256.Sum256(b)
	return &Provider{members: clone(c.Members), id: core.ID(string(h[:]))}, nil
}
func (p *Provider) Identity() core.ID { return p.id }
func (p *Provider) Members(ctx context.Context, parent core.Block) (cap.Set, error) {
	if e := ctx.Err(); e != nil {
		return cap.Set{}, e
	}
	if parent == nil || parent.ID() == "" {
		return cap.Set{}, fmt.Errorf("static validators: parent required")
	}
	if len(p.sets) == 0 {
		return cap.Set{Anchor: parent.ID(), ID: p.id, Members: clone(p.members)}, nil
	}
	// A schedule needs the parent's height; ID-only anchors fail closed.
	v, e := composed.Unwrap(parent)
	if e != nil {
		return cap.Set{}, fmt.Errorf("epoch validators: composed parent required: %w", e)
	}
	ep := p.EpochAt(v.Header.Height + 1)
	return cap.Set{Anchor: parent.ID(), ID: p.ids[ep], Members: clone(p.sets[ep])}, nil
}
