package poa

import (
	"context"
	"crypto/ed25519"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

func epochMembers(ids ...core.ID) []valcap.Member {
	out := make([]valcap.Member, len(ids))
	for i, id := range ids {
		pub, _, _ := ed25519.GenerateKey(nil)
		out[i] = valcap.Member{ID: id, Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: pub}}
	}
	return out
}

// The pre-authorized schedule is part of the membership identity, picks the
// set by the child height (parent height + 1), fails closed for ID-only
// anchors, and leaves the identity of a provider without a schedule as is.
func TestPreAuthorizedEpochSchedule(t *testing.T) {
	ctx := context.Background()
	old, next := epochMembers("a", "b"), epochMembers("c", "d")
	plain, _ := NewMembers(MembersConfig{Members: old})
	p, e := NewMembers(MembersConfig{Members: old, Epochs: []MemberEpoch{{From: 10, Members: next}}})
	if e != nil {
		t.Fatal(e)
	}
	moved, _ := NewMembers(MembersConfig{Members: old, Epochs: []MemberEpoch{{From: 11, Members: next}}})
	if p.Identity() == plain.Identity() || p.Identity() == moved.Identity() {
		t.Fatal("schedule not bound into the identity")
	}
	again, _ := NewMembers(MembersConfig{Members: old})
	if again.Identity() != plain.Identity() || again.EpochAt(1<<40) != 0 {
		t.Fatal("a provider without a schedule changed")
	}
	bigger, smaller := epochMembers("c", "d", "e"), epochMembers("c")
	for _, bad := range [][]MemberEpoch{{{From: 0, Members: next}}, {{From: 5, Members: next}, {From: 5, Members: old}}, {{From: 5}},
		{{From: 5, Members: bigger}}, {{From: 5, Members: smaller}}, {{From: 5, Members: next}, {From: 9, Members: bigger}}} {
		if _, e := NewMembers(MembersConfig{Members: old, Epochs: bad}); e == nil {
			t.Fatalf("schedule %+v accepted", bad)
		}
	}
	for h, want := range map[uint64]uint32{1: 0, 9: 0, 10: 1, 500: 1} {
		if got := p.EpochAt(h); got != want {
			t.Fatalf("EpochAt(%d) = %d", h, got)
		}
	}
	at := func(parentHeight uint64) valcap.Set {
		b, e := composed.Wrap(composed.Envelope{Header: composed.Header{Version: 1, Height: parentHeight, Binding: make([]byte, 32)}})
		if e != nil {
			t.Fatal(e)
		}
		s, e := p.Members(ctx, b)
		if e != nil || s.Anchor != b.ID() {
			t.Fatal(s, e)
		}
		return s
	}
	if s := at(8); s.Members[0].ID != "a" {
		t.Fatal("height 9 should be the old set")
	}
	if s := at(9); s.Members[0].ID != "c" || s.ID == at(8).ID {
		t.Fatal("height 10 should be the new set")
	}
	if _, e := p.Members(ctx, anchorBlock("x")); e == nil {
		t.Fatal("ID-only anchor accepted under a schedule")
	}
}

// Validity never mixes epochs: at height E the expected producer comes from
// the new set and an old member's block is rejected; just below E it is the
// other way round.
func TestEpochProducerSchedule(t *testing.T) {
	ctx := context.Background()
	old, next := epochMembers("a", "b"), epochMembers("c", "d")
	p, _ := NewMembers(MembersConfig{Members: old, Epochs: []MemberEpoch{{From: 10, Members: next}}})
	r, e := New(Config{GenesisTime: 100, SlotSeconds: 2}, Deps{Members: p, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	for _, c := range []struct {
		h          uint64
		want, from core.ID
	}{{9, "a", "c"}, {10, "d", "b"}} {
		parent := composed.Envelope{Header: composed.Header{Version: 1, Height: c.h - 1, Binding: make([]byte, 32), Timestamp: 100 + int64(c.h-1)*2}}
		h := composed.Header{Version: 1, Binding: make([]byte, 32), Height: c.h, Timestamp: 100 + int64(c.h)*2, Parent: []byte(parent.ID())}
		m, _, e := r.Expected(ctx, parent, h)
		if e != nil || m.ID != c.want {
			t.Fatalf("height %d: expected %q, got %q (%v)", c.h, c.want, m.ID, e)
		}
		h.Producer = []byte(c.from)
		if h.Consensus, e = r.Draft(ctx, parent, h); e == nil {
			if e = r.ValidateCandidate(ctx, nil, parent, composed.Envelope{Header: h}); e == nil {
				t.Fatalf("height %d: member %q of the other epoch accepted", c.h, c.from)
			}
		}
	}
}

// Support is counted per epoch: an epoch at or after the block's own must
// reach the threshold alone.
func TestSupportNeverPoolsEpochs(t *testing.T) {
	s := shardcap.Support{}
	s.Add(0, "a")
	s.Add(0, "b")
	s.Add(1, "a") // the same identity re-appointed in the new set
	s.Add(1, "c")
	s.Add(1, "")
	if s.Met(0, 3) || s.Met(1, 3) {
		t.Fatal("epochs pooled")
	}
	s.Add(1, "d")
	if !s.Met(0, 3) || !s.Met(1, 3) {
		t.Fatal("a later epoch with 3 signers must cover the old tail")
	}
	if s.Met(2, 3) {
		t.Fatal("an earlier epoch may not cover a later block")
	}
	if !(shardcap.Support{0: {"a": true, "b": true, "c": true}}).Met(0, 3) || (shardcap.Support{0: {"a": true, "b": true, "c": true}}).Met(1, 3) {
		t.Fatal("old signers may not cover a new-epoch block")
	}
}
