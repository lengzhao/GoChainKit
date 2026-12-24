package poa

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"testing"
	"time"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// termRoster stands in for an elected roster read from chain state: the
// genesis member a signs heights below start and from stop on; the elected
// member n signs [start, stop).
type termRoster struct {
	a, n        valcap.Member
	start, stop uint64
}

func (termRoster) Identity() core.ID { return "term-roster" }

func (r termRoster) Members(_ context.Context, parent core.Block) (valcap.Set, error) {
	p, e := composed.Unwrap(parent)
	if e != nil {
		return valcap.Set{}, e
	}
	ms := []valcap.Member{r.a}
	if h := p.Header.Height + 1; h >= r.start && h < r.stop {
		ms = []valcap.Member{r.n}
	}
	return valcap.Set{Anchor: parent.ID(), ID: shardcap.SetID(ms), Members: ms}, nil
}

func seedSigner(t *testing.T, seed byte) (signcap.Signer, valcap.Member) {
	t.Helper()
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed}, 32))
	store := keystore.NewMemory()
	if e := store.Create(ctx, "consensus", key); e != nil {
		t.Fatal(e)
	}
	s, e := custody.New(custody.Config{KeyID: "consensus"}, custody.Deps{Store: store})
	if e != nil {
		t.Fatal(e)
	}
	return s, valcap.Member{Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: bytes.Clone(key[32:])}}
}

// TestElectedSignerFollowsRoster: a key that no genesis set lists runs a
// sealer from the start, yet signs exactly the heights of the term that
// elected it; validators refuse its blocks outside that term and blocks of
// the same member ID under another key; a restarted sealer keeps the same
// authority because it reads the roster, not its configuration.
func TestElectedSignerFollowsRoster(t *testing.T) {
	ctx := context.Background()
	const slot, g = 2, 100
	_, a := seedSigner(t, 1)
	a.ID = "s1-v00"
	nSigner, n := seedSigner(t, 2)
	n.ID = "newcomer"
	xSigner, _ := seedSigner(t, 3) // impostor: same ID, another key
	roster := termRoster{a: a, n: n, start: 10, stop: 20}
	now := int64(g)
	clock := func() time.Time { return time.Unix(now, 0) }
	rule, e := New(Config{GenesisTime: g, SlotSeconds: slot, PlaceholderBlocks: true, Clock: clock}, Deps{Members: roster, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	slotFile := filepath.Join(t.TempDir(), "sealer-slot.json")
	newSealer := func(s signcap.Signer) *Sealer {
		t.Helper()
		x, e := NewSealer(SealerConfig{SlotFile: slotFile, Clock: clock}, SealerDeps{Rule: rule, Signer: s})
		if e != nil {
			t.Fatal(e)
		}
		return x
	}
	parentAt := func(h uint64) composed.Envelope {
		ts, _ := rule.Timestamp(h)
		return composed.Envelope{Header: composed.Header{Version: 1, Binding: bytes.Repeat([]byte{7}, 32), Height: h, Timestamp: ts, StateRoot: make([]byte, 32), ReceiptsRoot: make([]byte, 32)}}
	}
	// draft positions the next header on parent as Protocol.Draft does,
	// with the producer ID a node configured.
	draft := func(parent composed.Envelope, producer core.ID) (core.Block, composed.Envelope) {
		t.Helper()
		h := composed.Header{Version: 1, Binding: parent.Header.Binding, Parent: []byte(parent.ID()), Height: parent.Header.Height + 1, Producer: []byte(producer), StateRoot: make([]byte, 32), ReceiptsRoot: make([]byte, 32)}
		if e := rule.Position(ctx, parent, &h); e != nil {
			t.Fatal(e)
		}
		var e error
		if h.Consensus, e = rule.Draft(ctx, parent, h); e != nil {
			t.Fatal(e)
		}
		now = h.Timestamp
		pb, _ := composed.Wrap(parent)
		return pb, composed.Envelope{Header: h}
	}
	// forge signs v with s regardless of the schedule.
	forge := func(s signcap.Signer, v composed.Envelope) composed.Envelope {
		t.Helper()
		domain, payload, e := Signing(v.Header)
		if e != nil {
			t.Fatal(e)
		}
		if v.Proof, e = s.Sign(ctx, domain, payload); e != nil {
			t.Fatal(e)
		}
		return v
	}
	sealer := newSealer(nSigner)
	expectIdle := func(s *Sealer, h uint64, why string) {
		t.Helper()
		parent := parentAt(h - 1)
		pb, v := draft(parent, n.ID)
		if e := s.Ready(ctx, pb); !errors.Is(e, core.ErrNoProposal) {
			t.Fatalf("height %d (%s): Ready = %v, want no proposal", h, why, e)
		}
		b, _ := composed.Wrap(v)
		if _, e := s.Seal(ctx, pb, b); !errors.Is(e, core.ErrNoProposal) {
			t.Fatalf("height %d (%s): Seal = %v, want no proposal", h, why, e)
		}
		if e := rule.Validate(ctx, nil, parent, forge(nSigner, v), true); e == nil {
			t.Fatalf("height %d (%s): validators accepted the candidate's block", h, why)
		}
	}
	expectSigns := func(s *Sealer, h uint64) {
		t.Helper()
		parent := parentAt(h - 1)
		pb, v := draft(parent, n.ID)
		if e := s.Ready(ctx, pb); e != nil {
			t.Fatalf("height %d: elected sealer not ready: %v", h, e)
		}
		b, _ := composed.Wrap(v)
		sealed, e := s.Seal(ctx, pb, b)
		if e != nil {
			t.Fatalf("height %d: %v", h, e)
		}
		sv, _ := composed.Unwrap(sealed)
		if e := rule.Validate(ctx, nil, parent, sv, true); e != nil {
			t.Fatalf("height %d: validators refused the elected block: %v", h, e)
		}
		// Same member ID, different key: refused by every validator, and
		// that key's own sealer never considers the slot its own.
		if e := rule.Validate(ctx, nil, parent, forge(xSigner, v), true); e == nil {
			t.Fatalf("height %d: accepted a block of %s signed with another key", h, n.ID)
		}
		x, e := NewSealer(SealerConfig{Clock: clock}, SealerDeps{Rule: rule, Signer: xSigner})
		if e != nil {
			t.Fatal(e)
		}
		if e := x.Ready(ctx, pb); !errors.Is(e, core.ErrNoProposal) {
			t.Fatalf("height %d: impostor key ready: %v", h, e)
		}
	}
	expectIdle(sealer, 5, "not elected")
	expectIdle(sealer, 9, "one slot before the term")
	expectSigns(sealer, 10)
	expectSigns(sealer, 11)
	// Restart inside the term: same authority, no second signature at a
	// signed position.
	sealer = newSealer(nSigner)
	if v, h := sealer.Signed(); v != 0 || h != 11 {
		t.Fatalf("restarted sealer guard at (%d,%d), want (0,11)", v, h)
	}
	pb, _ := draft(parentAt(10), n.ID)
	if e := sealer.Ready(ctx, pb); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("restarted sealer would re-sign height 11", e)
	}
	expectSigns(sealer, 12)
	expectSigns(sealer, 19)
	expectIdle(sealer, 20, "dropped at the next term")
	// Restart after losing the seat: still only a verifier.
	sealer = newSealer(nSigner)
	expectIdle(sealer, 21, "dropped, after restart")
	expectIdle(sealer, 40, "dropped, later")
}
