package poa

import (
	"bytes"
	"context"
	"crypto/ed25519"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"

	"testing"
	"time"
)

func TestDeterministicSlotsAndEmptyProof(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	members, _ := NewMembers(MembersConfig{Members: []valcap.Member{{ID: "a", Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: pub}}}})
	r, e := New(Config{GenesisTime: 100, SlotSeconds: 2}, Deps{Members: members, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	old := composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Timestamp: 100}}
	old.Header.Consensus, e = r.Genesis(old.Header)
	if e != nil {
		t.Fatal(e)
	}
	h := composed.Header{Version: 1, Binding: make([]byte, 32), Height: 1, Timestamp: 102, Producer: []byte("a"), Parent: []byte(old.ID())}
	h.Consensus, e = r.Draft(context.Background(), old, h)
	if e != nil {
		t.Fatal(e)
	}
	again, _ := r.Draft(context.Background(), old, h)
	if !bytes.Equal(again, h.Consensus) {
		t.Fatal("non deterministic")
	}
	b := composed.Envelope{Header: h}
	if e = r.Validate(context.Background(), nil, old, b, false); e != nil {
		t.Fatal(e)
	}
	if e = r.Validate(context.Background(), nil, old, b, true); e == nil {
		t.Fatal("unsigned placeholder block accepted")
	}
	b.Header.Producer = []byte("wrong")
	if e = r.ValidateCandidate(context.Background(), nil, old, b); e == nil {
		t.Fatal("wrong producer")
	}
	_ = core.ID("")
}

func TestRotationBindingAndUnknownSuite(t *testing.T) {
	ctx := context.Background()
	members := make([]valcap.Member, 2)
	for i, id := range []core.ID{"a", "b"} {
		pub, _, _ := ed25519.GenerateKey(nil)
		members[i] = valcap.Member{ID: id, Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: pub}}
	}
	provider, _ := NewMembers(MembersConfig{Members: members})
	c := Config{GenesisTime: 100, SlotSeconds: 2}
	r, _ := New(c, Deps{Members: provider, Verifier: &suite.Verifier{}})
	parent := composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Timestamp: 100}}
	for _, tc := range []struct {
		height   uint64
		producer string
	}{{1, "a"}, {2, "b"}, {3, "a"}} {
		p := parent
		p.Header.Height = tc.height - 1
		h := composed.Header{Height: tc.height, Timestamp: 100 + 2*int64(tc.height), Producer: []byte(tc.producer)}
		data, e := r.Draft(ctx, p, h)
		if e != nil {
			t.Fatal(e)
		}
		h.Consensus = data
		if e = r.ValidateCandidate(ctx, nil, p, composed.Envelope{Header: h}); e != nil {
			t.Fatal(e)
		}
		h.Consensus[len(h.Consensus)-33]++ // the view
		if e = r.ValidateCandidate(ctx, nil, p, composed.Envelope{Header: h}); e == nil {
			t.Fatal("forged consensus field")
		}
	}
	for _, cc := range []Config{{GenesisTime: 100, SlotSeconds: 3}, {GenesisTime: 101, SlotSeconds: 2}} {
		changed, _ := New(cc, Deps{Members: provider, Verifier: &suite.Verifier{}})
		if changed.ID() == r.ID() {
			t.Fatal("config unbound")
		}
	}
	members[0].Key.Algorithm = "unknown"
	bad, _ := NewMembers(MembersConfig{Members: members})
	r, _ = New(c, Deps{Members: bad, Verifier: &suite.Verifier{}})
	if _, e := r.Genesis(parent.Header); e == nil {
		t.Fatal("unsupported suite accepted during protocol construction")
	}
}

// Regression (security review GCK-1 H-1): a member must not be able to sign
// blocks for far-future slots and outgrow the honest chain under height choice.
func TestSealedFutureBlockRejectedUntilClockReachesIt(t *testing.T) {
	ctx := context.Background()
	pub, private, _ := ed25519.GenerateKey(nil)
	members, _ := NewMembers(MembersConfig{Members: []valcap.Member{{ID: "a", Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: pub}}}})
	now := int64(1000)
	c := Config{GenesisTime: 100, SlotSeconds: 2, Clock: func() time.Time { return time.Unix(now, 0) }}
	r, e := New(c, Deps{Members: members, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	plain, _ := New(Config{GenesisTime: 100, SlotSeconds: 2, FutureDrift: 60}, Deps{Members: members, Verifier: &suite.Verifier{}})
	if plain.ID() != r.ID() {
		t.Fatal("local futureDrift/clock must not change the rule identity")
	}
	parent := composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Timestamp: 100}}
	parent.Header.Consensus, _ = r.Genesis(parent.Header)
	seal := func(timestamp int64) (composed.Envelope, composed.Envelope) {
		p := parent
		p.Header.Height = uint64(timestamp-100)/2 - 1
		h := composed.Header{Version: 1, Binding: make([]byte, 32), Height: p.Header.Height + 1, Timestamp: timestamp, Producer: []byte("a"), Parent: []byte(p.ID())}
		var err error
		if h.Consensus, err = r.Draft(ctx, p, h); err != nil {
			t.Fatal(err)
		}
		domain, payload, err := Signing(h)
		if err != nil {
			t.Fatal(err)
		}
		b := composed.Envelope{Header: h}
		if b.Proof, err = suite.Sign(private, domain, payload); err != nil {
			t.Fatal(err)
		}
		return p, b
	}
	if p, b := seal(now); r.Validate(ctx, nil, p, b, true) != nil {
		t.Fatal(r.Validate(ctx, nil, p, b, true))
	}
	fp, future := seal(now + 3600)
	if e = r.Validate(ctx, nil, fp, future, true); e == nil {
		t.Fatal("far-future sealed block accepted")
	}
	now += 3600
	if e = r.Validate(ctx, nil, fp, future, true); e != nil {
		t.Fatalf("block must be valid once the clock reaches it: %v", e)
	}
	for _, drift := range []int64{-1, MaxFutureDrift + 1} {
		if _, e = New(Config{GenesisTime: 100, SlotSeconds: 2, FutureDrift: drift}, Deps{Members: members, Verifier: &suite.Verifier{}}); e == nil {
			t.Fatalf("futureDrift %d accepted", drift)
		}
	}
}
