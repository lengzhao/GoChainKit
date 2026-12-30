package poa

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	wk "github.com/lengzhao/WalletKit"
)

// single is a one-member chain (every position is the member's) at G=100.
type single struct {
	ctx    context.Context
	rule   *Rules
	signer signcap.Signer
	now    int64
	sealer *Sealer
}

func newSingle(t *testing.T, slot int64, cfg SealerConfig, observer *slotRecorder) *single {
	t.Helper()
	ctx := context.Background()
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
	members, _ := NewMembers(MembersConfig{Members: []valcap.Member{{ID: "a", Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key[32:]}}}})
	rule, _ := New(Config{GenesisTime: 100, SlotSeconds: slot}, Deps{Members: members, Verifier: &suite.Verifier{}})
	store := keystore.NewMemory()
	store.Create(ctx, "consensus", key)
	signer, _ := custody.New(custody.Config{KeyID: "consensus"}, custody.Deps{Store: store})
	s := &single{ctx: ctx, rule: rule, signer: signer, now: 100}
	cfg.Clock = func() time.Time { return time.Unix(s.now, 0) }
	deps := SealerDeps{Rule: rule, Signer: signer}
	if observer != nil {
		deps.Observer = observer
	}
	var e error
	if s.sealer, e = NewSealer(cfg, deps); e != nil {
		t.Fatal(e)
	}
	return s
}

// at is a parent envelope at height (view) with its exact timestamp.
func (s *single) at(height, view uint64, salt byte) composed.Envelope {
	ts, _ := s.rule.Timestamp(height)
	return composed.Envelope{Header: composed.Header{Version: 1, Binding: bytes.Repeat([]byte{7}, 32), Height: height, View: view, Timestamp: ts, StateRoot: []byte{salt}}}
}

// candidate positions the next header on parent like Protocol.Draft does.
func (s *single) candidate(t *testing.T, parent composed.Envelope) (core.Block, core.Block) {
	t.Helper()
	h := composed.Header{Version: 1, Binding: parent.Header.Binding, Parent: []byte(parent.ID()), Height: parent.Header.Height + 1, Producer: []byte("a"), StateRoot: make([]byte, 32), ReceiptsRoot: make([]byte, 32)}
	if e := s.rule.Position(s.ctx, parent, &h); e != nil {
		t.Fatal(e)
	}
	var e error
	if h.Consensus, e = s.rule.Draft(s.ctx, parent, h); e != nil {
		t.Fatal(e)
	}
	pb, _ := composed.Wrap(parent)
	c, _ := composed.Wrap(composed.Envelope{Header: h})
	return pb, c
}

func (s *single) tc(t *testing.T, height, view uint64) TimeoutCertificate {
	t.Helper()
	sig, e := s.signer.Sign(s.ctx, TimeoutDomain(core.ID(string(bytes.Repeat([]byte{7}, 32)))), TimeoutPayload(height, view))
	if e != nil {
		t.Fatal(e)
	}
	return TimeoutCertificate{Height: height, View: view, Signers: []byte{0x80}, Signatures: [][]byte{sig}}
}

func TestScheduleAndSignedHeader(t *testing.T) {
	s := newSingle(t, 2, SealerConfig{}, nil)
	parent := s.at(0, 0, 0)
	pb, candidate := s.candidate(t, parent)
	s.now = 101
	if e := s.sealer.Ready(s.ctx, pb); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("height 1 is due at 102", e)
	}
	if _, e := s.sealer.Seal(s.ctx, pb, candidate); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("signed a future height", e)
	}
	s.now = 102
	if e := s.sealer.Ready(s.ctx, pb); e != nil {
		t.Fatal(e)
	}
	sealed, e := s.sealer.Seal(s.ctx, pb, candidate)
	if e != nil {
		t.Fatal(e)
	}
	if sealed.ID() != candidate.ID() {
		t.Fatal("certificate altered identity")
	}
	v, _ := composed.Unwrap(sealed)
	if v.Header.Timestamp != 102 {
		t.Fatal("timestamp not derived from the height")
	}
	if e = s.rule.Validate(s.ctx, nil, parent, v, true); e != nil {
		t.Fatal(e)
	}
	for name, mutate := range map[string]func(*composed.Envelope){
		"binding":   func(v *composed.Envelope) { v.Header.Binding[0]++ },
		"state":     func(v *composed.Envelope) { v.Header.StateRoot[0]++ },
		"proof":     func(v *composed.Envelope) { v.Proof = bytes.Repeat([]byte{1}, 64) },
		"unsigned":  func(v *composed.Envelope) { v.Proof = nil },
		"producer":  func(v *composed.Envelope) { v.Header.Producer = []byte("b") },
		"timestamp": func(v *composed.Envelope) { v.Header.Timestamp++ },
	} {
		altered, _ := composed.Unwrap(sealed)
		mutate(&altered)
		if e = s.rule.Validate(s.ctx, nil, parent, altered, true); e == nil {
			t.Fatalf("%s tamper accepted", name)
		}
	}
	s.now = 104
	if _, e = s.sealer.Seal(s.ctx, pb, candidate); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("signed the same position twice", e)
	}
}

// After an outage the node is behind the clock: consecutive heights are due
// at once and signed in order, each with its own timestamp; nothing skips.
func TestSealerCatchesUpWithoutSkipping(t *testing.T) {
	s := newSingle(t, 2, SealerConfig{}, nil)
	s.now = 100 + 2*40
	parent := s.at(0, 0, 0)
	for h := uint64(1); h <= 40; h++ {
		pb, c := s.candidate(t, parent)
		if e := s.sealer.Ready(s.ctx, pb); e != nil {
			t.Fatalf("height %d: %v", h, e)
		}
		b, e := s.sealer.Seal(s.ctx, pb, c)
		if e != nil {
			t.Fatal(e)
		}
		if parent, _ = composed.Unwrap(b); parent.Header.Height != h || parent.Header.Timestamp != 100+2*int64(h) {
			t.Fatalf("height %d stamped %d", parent.Header.Height, parent.Header.Timestamp)
		}
	}
	if pb, _ := s.candidate(t, parent); !errors.Is(s.sealer.Ready(s.ctx, pb), core.ErrNoProposal) {
		t.Fatal("height 41 is in the future")
	}
}

type failingSlotRule struct {
	SealingRule
	failure error
}

func (r failingSlotRule) Position(context.Context, composed.Envelope, *composed.Header) error {
	return r.failure
}
func (r failingSlotRule) Expected(context.Context, composed.Envelope, composed.Header) (valcap.Member, []byte, error) {
	return valcap.Member{}, nil, r.failure
}
func TestMixedSlotFaultNotRetried(t *testing.T) {
	failure := errors.New("clock policy backend failed")
	mixed := errors.Join(&ScheduleError{Reason: "not yet"}, failure)
	s := &Sealer{deps: SealerDeps{Rule: failingSlotRule{failure: mixed}}, clock: func() time.Time { return time.Unix(100, 0) }}
	parent := composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Timestamp: 100}}
	pb, _ := composed.Wrap(parent)
	if e := s.Ready(context.Background(), pb); !errors.Is(e, failure) || errors.Is(e, core.ErrNoProposal) {
		t.Fatal("mixed Ready fault swallowed", e)
	}
	child, _ := composed.Wrap(composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Parent: []byte(pb.ID()), Height: 1, Timestamp: 100, StateRoot: make([]byte, 32), ReceiptsRoot: make([]byte, 32)}})
	if _, e := s.Seal(context.Background(), pb, child); !errors.Is(e, failure) || errors.Is(e, core.ErrNoProposal) {
		t.Fatal("mixed Seal fault swallowed", e)
	}
}

// A reorg onto another parent at the same height must not produce a second
// signed block for that position (GCK-13 / M-4); the next height signs.
func TestNoSecondSignatureInSamePosition(t *testing.T) {
	s := newSingle(t, 1, SealerConfig{}, nil)
	s.now = 103
	a, b := s.at(1, 0, 1), s.at(1, 0, 2)
	ab, first := s.candidate(t, a)
	if e := s.sealer.Ready(s.ctx, ab); e != nil {
		t.Fatal(e)
	}
	if _, e := s.sealer.Seal(s.ctx, ab, first); e != nil {
		t.Fatal(e)
	}
	bb, second := s.candidate(t, b)
	if e := s.sealer.Ready(s.ctx, bb); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("ready for an already signed position", e)
	}
	if _, e := s.sealer.Seal(s.ctx, bb, second); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("equivocating block signed", e)
	}
	cb, next := s.candidate(t, s.at(2, 0, 2))
	if _, e := s.sealer.Seal(s.ctx, cb, next); e != nil {
		t.Fatal(e)
	}
}

// CV-11 and CV-15: the record orders (View, Height). After (0, 150) the
// member refuses (0, 131) but may sign (1, 131) authorized by TC(131, 0);
// the record is never reset. A crash between recording and signing loses the
// position without ever signing it after restart.
func TestSealerViewHeightRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slot.json")
	if e := (durable{path}).store(slotRecord{View: 0, Height: 150}); e != nil {
		t.Fatal(e)
	}
	s := newSingle(t, 2, SealerConfig{SlotFile: path}, nil)
	s.now = 100 + 2*200
	parent := s.at(130, 0, 0)
	pb, c := s.candidate(t, parent)
	if e := s.sealer.Ready(s.ctx, pb); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("(0,131) after (0,150)", e)
	}
	if _, e := s.sealer.Seal(s.ctx, pb, c); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("(0,131) signed after (0,150)", e)
	}
	s.rule.AddTimeout(s.tc(t, 131, 0), 0)
	pb, c = s.candidate(t, parent)
	if v, _ := composed.Unwrap(c); v.Header.View != 1 || len(v.Header.Timeout) == 0 {
		t.Fatal("fill block not positioned in view 1")
	}
	if e := s.sealer.Ready(s.ctx, pb); e != nil {
		t.Fatal(e)
	}
	if _, e := s.sealer.Seal(s.ctx, pb, c); e != nil {
		t.Fatal(e)
	}
	var stored slotRecord
	if _, e := (durable{path}).load(&stored); e != nil || stored != (slotRecord{1, 131}) {
		t.Fatalf("record %+v %v", stored, e)
	}
	// Crash after recording (1, 132) but before the signature.
	s.sealer.deps.Signer = brokenSigner{s.signer}
	pb, c = s.candidate(t, s.at(131, 1, 0))
	if _, e := s.sealer.Seal(s.ctx, pb, c); e == nil {
		t.Fatal("broken signer signed")
	}
	restarted := newSingle(t, 2, SealerConfig{SlotFile: path}, nil)
	restarted.now = s.now
	restarted.rule = s.rule
	restarted.sealer.deps.Rule = s.rule
	if _, e := restarted.sealer.Seal(s.ctx, pb, c); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("position recorded before the crash was signed after restart", e)
	}
	if v, h := restarted.sealer.Signed(); v != 1 || h != 132 {
		t.Fatalf("record after restart (%d,%d)", v, h)
	}
}

type brokenSigner struct{ signcap.Signer }

func (brokenSigner) Sign(context.Context, signcap.Domain, []byte) ([]byte, error) {
	return nil, errors.New("killed")
}

type slotRecorder struct{ outcomes []bool }

func (r *slotRecorder) AuthoritySlot(signed bool) { r.outcomes = append(r.outcomes, signed) }

// Each assigned position is reported once: signed by Seal, missed once the
// chain moved past it unsigned. A refused re-sign is not a miss.
func TestSlotOutcomesReported(t *testing.T) {
	rec := &slotRecorder{}
	s := newSingle(t, 1, SealerConfig{}, rec)
	s.now = 110
	pb, c := s.candidate(t, s.at(0, 0, 0))
	if e := s.sealer.Ready(s.ctx, pb); e != nil {
		t.Fatal(e)
	}
	if _, e := s.sealer.Seal(s.ctx, pb, c); e != nil {
		t.Fatal(e)
	}
	// Another parent at height 0 (refused) and then height 1 (assigned).
	if e := s.sealer.Ready(s.ctx, func() core.Block { b, _ := composed.Wrap(s.at(0, 0, 3)); return b }()); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal(e)
	}
	b1, _ := composed.Wrap(s.at(1, 0, 0))
	if e := s.sealer.Ready(s.ctx, b1); e != nil {
		t.Fatal(e)
	}
	// The chain moved on to height 3 without our height-2 block.
	b3, _ := composed.Wrap(s.at(3, 0, 0))
	s.sealer.Ready(s.ctx, b3)
	if want := []bool{true, false}; !slices.Equal(rec.outcomes, want) {
		t.Fatalf("outcomes %v, want %v", rec.outcomes, want)
	}
}

type corruptSigner struct{ signcap.Signer }

func (c corruptSigner) Sign(ctx context.Context, d signcap.Domain, p []byte) ([]byte, error) {
	sig, err := c.Signer.Sign(ctx, d, p)
	if err == nil {
		sig[0] ^= 1
	}
	return sig, err
}
func TestBadLocalProofConsumesSlot(t *testing.T) {
	s := newSingle(t, 2, SealerConfig{}, nil)
	pb, candidate := s.candidate(t, s.at(0, 0, 0))
	s.now = 102
	s.sealer.deps.Signer = corruptSigner{s.signer}
	if block, err := s.sealer.Seal(s.ctx, pb, candidate); !errors.Is(err, wk.ErrInvalidProof) || block != nil {
		t.Fatal("invalid proof returned", err)
	}
	s.sealer.deps.Signer = s.signer
	if _, err := s.sealer.Seal(s.ctx, pb, candidate); !errors.Is(err, core.ErrNoProposal) {
		t.Fatal("signed twice", err)
	}
}

type rejectingRule struct{ SealingRule }

func (rejectingRule) Verify(context.Context, signcap.PublicKey, signcap.Domain, []byte, []byte) error {
	return wk.ErrRejected
}

func TestSealerRequiresRuleVerification(t *testing.T) {
	s := newSingle(t, 2, SealerConfig{}, nil)
	pb, candidate := s.candidate(t, s.at(0, 0, 0))
	s.now = 102
	s.sealer.deps.Rule = rejectingRule{s.rule}
	if block, err := s.sealer.Seal(s.ctx, pb, candidate); block != nil || !errors.Is(err, wk.ErrRejected) {
		t.Fatal("rule verifier bypassed", err)
	}
	s.sealer.deps.Rule = s.rule
	if _, err := s.sealer.Seal(s.ctx, pb, candidate); !errors.Is(err, core.ErrNoProposal) {
		t.Fatal("reused rejected slot", err)
	}
}
