package poa

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"path/filepath"
	"testing"
)

type committee struct {
	members []valcap.Member
	signers []signcap.Signer
}

func newCommittee(t *testing.T, n int, seed byte) committee {
	t.Helper()
	var c committee
	for i := range n {
		key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{seed + byte(i)}, 32))
		keys := keystore.NewMemory()
		if e := keys.Create(context.Background(), "k", key); e != nil {
			t.Fatal(e)
		}
		s, e := custody.New(custody.Config{KeyID: "k"}, custody.Deps{Store: keys})
		if e != nil {
			t.Fatal(e)
		}
		c.signers = append(c.signers, s)
		c.members = append(c.members, valcap.Member{ID: core.ID(fmt.Sprintf("s%d-%02d", seed, i)), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key[32:]}})
	}
	return c
}

func (c committee) certify(t *testing.T, binding []byte, v Vote, who []int) Certificate {
	t.Helper()
	cert := Certificate{Vote: v, Signers: make([]byte, (len(c.members)+7)/8)}
	domain, payload, e := VoteSigning(binding, v)
	if e != nil {
		t.Fatal(e)
	}
	for _, i := range who {
		sig, e := c.signers[i].Sign(context.Background(), domain, payload)
		if e != nil {
			t.Fatal(e)
		}
		cert.Signers[i/8] |= 0x80 >> (i % 8)
		cert.Signatures = append(cert.Signatures, sig)
	}
	return cert
}

func id32(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
func upto(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// T-RP-7 / T-RP-8: forged certificates are rejected; only a certificate whose
// target is the direct child of its source finalizes the source.
func TestVerifyCertificate(t *testing.T) {
	ctx := context.Background()
	c := newCommittee(t, 21, 1)
	other := newCommittee(t, 21, 101)
	binding := id32(9)
	v := Vote{Source: Checkpoint{4, id32(4)}, Target: Checkpoint{5, id32(5)}}
	ok := c.certify(t, binding, v, upto(15))
	if Quorum(21) != 15 {
		t.Fatal("quorum of 21 must be 15")
	}
	if e := VerifyCertificate(ctx, &suite.Verifier{}, binding, c.members, ok); e != nil {
		t.Fatal(e)
	}
	if f, final := ok.Finalizes(); !final || f.Height != 4 {
		t.Fatal("direct child certificate must finalize source")
	}
	skip := c.certify(t, binding, Vote{Source: v.Source, Target: Checkpoint{6, id32(6)}}, upto(21))
	if e := VerifyCertificate(ctx, &suite.Verifier{}, binding, c.members, skip); e != nil {
		t.Fatal(e)
	}
	if _, final := skip.Finalizes(); final {
		t.Fatal("non-adjacent certificate must not finalize (T-RP-8)")
	}

	dup := ok
	dup.Signatures = append(append([][]byte(nil), ok.Signatures...), ok.Signatures[0])
	outside := c.certify(t, binding, v, upto(15))
	outside.Signers = append(outside.Signers[:2:2], outside.Signers[2]|0x01) // bit 23 ≥ n
	outside.Signatures = append(outside.Signatures, ok.Signatures[0])
	tampered := ok
	tampered.Target = Checkpoint{5, id32(55)}
	cases := map[string]struct {
		binding []byte
		members []valcap.Member
		cert    Certificate
	}{
		"14 signatures":           {binding, c.members, c.certify(t, binding, v, upto(14))},
		"duplicate signature":     {binding, c.members, dup},
		"signer outside set":      {binding, c.members, outside},
		"other shard's members":   {binding, c.members, other.certify(t, binding, v, upto(15))},
		"other shard's binding":   {id32(8), c.members, ok},
		"verified against others": {binding, other.members, ok},
		"tampered target":         {binding, c.members, tampered},
		"bitmap too long":         {binding, c.members, Certificate{Vote: v, Signers: append(bytes.Clone(ok.Signers), 0), Signatures: ok.Signatures}},
	}
	for name, tc := range cases {
		if e := VerifyCertificate(ctx, &suite.Verifier{}, tc.binding, tc.members, tc.cert); e == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// T-FN-7: double and surround votes are classified as conflicts.
func TestConflictClassification(t *testing.T) {
	cp := func(h uint64) Checkpoint { return Checkpoint{h, id32(byte(h))} }
	alt := func(h uint64) Checkpoint { return Checkpoint{h, id32(byte(h + 100))} }
	cases := []struct {
		a, b Vote
		want string
	}{
		{Vote{cp(1), cp(2)}, Vote{cp(1), alt(2)}, "double"},
		{Vote{cp(1), cp(5)}, Vote{cp(2), cp(3)}, "surround"},
		{Vote{cp(2), cp(3)}, Vote{cp(1), cp(5)}, "surround"},
		{Vote{cp(1), cp(2)}, Vote{cp(2), cp(3)}, ""},
		{Vote{cp(1), cp(3)}, Vote{cp(1), cp(4)}, ""},
	}
	for _, tc := range cases {
		if got := conflict(tc.a, tc.b); got != tc.want {
			t.Errorf("%v vs %v: %q, want %q", tc.a, tc.b, got, tc.want)
		}
	}
}

// T-FN-7 end to end: the voter records verifiable evidence for a member that
// signs a double vote and a surround vote, and does not count the second
// conflicting vote.
func TestVoterRecordsEvidence(t *testing.T) {
	ctx := context.Background()
	c := newCluster(t, 4)
	defer c.close()
	c.steps(6)
	n := c.nodes[0]
	evil := c.nodes[1]
	head := c.head(n)
	binding := head.Header.Binding
	sign := func(v Vote) SignedVote {
		domain, payload, e := VoteSigning(binding, v)
		if e != nil {
			t.Fatal(e)
		}
		sig, e := evil.signer.Sign(ctx, domain, payload)
		if e != nil {
			t.Fatal(e)
		}
		return SignedVote{Vote: v, Member: []byte(c.members[1].ID), Signature: sig}
	}
	base := Vote{Source: Checkpoint{head.Header.Height - 1, id32(1)}, Target: Checkpoint{head.Header.Height + 3, id32(2)}}
	double := Vote{Source: base.Source, Target: Checkpoint{head.Header.Height + 3, id32(3)}}
	surround := Vote{Source: Checkpoint{head.Header.Height, id32(4)}, Target: Checkpoint{head.Header.Height + 2, id32(5)}}
	for _, v := range []Vote{base, double, surround} {
		if _, e := n.voter.Receive(ctx, sign(v)); e != nil {
			t.Fatal(e)
		}
	}
	kinds := map[string]bool{}
	for _, ev := range n.voter.Evidence() {
		kinds[ev.Kind] = true
		for _, sv := range []SignedVote{ev.A, ev.B} {
			domain, payload, _ := VoteSigning(binding, sv.Vote)
			if e := (&suite.Verifier{}).Verify(ctx, c.members[1].Key, domain, payload, sv.Signature); e != nil {
				t.Fatal("evidence not self-verifiable:", e)
			}
		}
	}
	if !kinds["double"] || !kinds["surround"] {
		t.Fatalf("evidence kinds %v", kinds)
	}
	// Forged member signature is rejected outright.
	bad := sign(Vote{Source: base.Source, Target: Checkpoint{head.Header.Height + 4, id32(6)}})
	bad.Member = []byte(c.members[2].ID)
	if _, e := n.voter.Receive(ctx, bad); e == nil {
		t.Fatal("vote with foreign signature accepted")
	}
}

// Header finality is validated against the parent header and the chain: a
// certificate chain must start at the parent's justified checkpoint, link
// source to target, target blocks of this chain only, and the derived state
// fields cannot be altered.
func TestValidateFinalityRejectsTampering(t *testing.T) {
	ctx := context.Background()
	c := newCluster(t, 4)
	defer c.close()
	c.steps(6)
	n := c.nodes[0]
	head := c.head(n)
	parent := c.block(n, core.ID(string(head.Header.Parent)))
	f, e := HeaderFinality(head)
	if e != nil || len(f.Certificates) == 0 {
		t.Fatal("expected certificate in steady state", e)
	}
	if e = n.choice.ValidateFinality(ctx, n.store, parent, head); e != nil {
		t.Fatal(e)
	}
	mutate := func(name string, edit func(*Finality)) {
		g := f
		g.Certificates = append([]Certificate(nil), f.Certificates...)
		edit(&g)
		raw, _ := json.Marshal(g)
		b := head
		b.Header.Finality = raw
		if e := n.choice.ValidateFinality(ctx, n.store, parent, b); e == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	last := func(g *Finality) *Certificate { return &g.Certificates[len(g.Certificates)-1] }
	mutate("finalized claim raised", func(g *Finality) { g.Finalized = g.Justified })
	mutate("justified claim changed", func(g *Finality) { g.Justified.Height++ })
	mutate("certificate for its own source", func(g *Finality) { last(g).Target = last(g).Source })
	mutate("source not parent's justified", func(g *Finality) {
		g.Certificates[0].Source = Checkpoint{0, []byte(c.block(n, core.ID(string(parent.Header.Parent))).ID())}
	})
	mutate("signature dropped", func(g *Finality) {
		last(g).Signatures = last(g).Signatures[1:]
	})
	mutate("target above the parent", func(g *Finality) { last(g).Target = checkpointOf(head) })
	mutate("target off this chain", func(g *Finality) {
		last(g).Target = Checkpoint{last(g).Target.Height, bytes.Repeat([]byte{7}, 32)}
	})
	b := head
	b.Header.Finality = nil
	if e = n.choice.ValidateFinality(ctx, n.store, parent, b); e == nil {
		t.Error("missing finality accepted")
	}
}

// Fork choice: higher justified checkpoint wins over view and height; then
// view (a fill block beats a late block, a rebuilt branch a longer one);
// then height; then the smaller ID.
func TestChoiceOrdering(t *testing.T) {
	ctx := context.Background()
	c := newCommittee(t, 4, 1)
	members, _ := NewMembers(MembersConfig{Members: c.members})
	ch, e := NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	env := func(h, j uint64, ts int64) composed.Envelope {
		f, _ := json.Marshal(Finality{Justified: Checkpoint{j, id32(byte(j))}, Finalized: Checkpoint{0, id32(0)}})
		return composed.Envelope{Header: composed.Header{Height: h, Timestamp: ts, Finality: f}}
	}
	viewed := func(e composed.Envelope, v uint64) composed.Envelope { e.Header.View = v; return e }
	score := func(e composed.Envelope) []byte {
		s, err := ch.Score(ctx, nil, e, encodeScore(0, 0, e.Header.Height-1))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	low, high := env(10, 3, 1), env(8, 6, 2)
	if p, _ := ch.Prefer(ctx, nil, low, high, score(low), score(high)); !p {
		t.Fatal("higher justification must win over height")
	}
	if p, _ := ch.Prefer(ctx, nil, viewed(low, 1), high, score(viewed(low, 1)), score(high)); !p {
		t.Fatal("justification must win over view")
	}
	late, fill := env(130, 3, 5), viewed(env(130, 3, 6), 1)
	if p, _ := ch.Prefer(ctx, nil, late, fill, score(late), score(fill)); !p {
		t.Fatal("fill block must win over the late block at the same height")
	}
	longer, rebuilt := env(140, 3, 7), viewed(env(131, 3, 8), 1)
	if p, _ := ch.Prefer(ctx, nil, longer, rebuilt, score(longer), score(rebuilt)); !p {
		t.Fatal("higher view must win over a longer branch")
	}
	if p, _ := ch.Prefer(ctx, nil, rebuilt, viewed(env(131, 4, 9), 0), score(rebuilt), score(viewed(env(131, 4, 9), 0))); !p {
		t.Fatal("justified late branch must win over the fill branch (CV-14)")
	}
	if _, e := ch.Score(ctx, nil, env(9, 3, 1), encodeScore(0, 2, 8)); e == nil {
		t.Fatal("view decreasing below the parent accepted")
	}
	a, b := env(9, 3, 3), env(9, 3, 4)
	ab, _ := ch.Prefer(ctx, nil, a, b, score(a), score(b))
	ba, _ := ch.Prefer(ctx, nil, b, a, score(b), score(a))
	if ab == ba {
		t.Fatal("tie order unstable")
	}
	if _, e := ch.Score(ctx, nil, a, nil); e == nil {
		t.Fatal("missing parent score accepted")
	}
	if _, e := ch.Score(ctx, nil, composed.Envelope{Header: composed.Header{Height: 3}}, encodeScore(0, 0, 2)); e == nil {
		t.Fatal("missing finality field accepted")
	}
	if id, e := ch.Finalized(ctx, nil, composed.Envelope{}); e != nil || id != "" {
		t.Fatal("genesis must report no finalized ancestor", e)
	}
}

// T-FN-5 at unit level: the slot record survives a restart.
func TestSealerSlotRecordPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slot.json")
	if e := (durable{path}).store(slotRecord{View: 2, Height: 42}); e != nil {
		t.Fatal(e)
	}
	c := newCommittee(t, 1, 1)
	members, _ := NewMembers(MembersConfig{Members: c.members})
	rule, _ := New(Config{GenesisTime: 1, SlotSeconds: 2}, Deps{Members: members, Verifier: &suite.Verifier{}})
	s, e := NewSealer(SealerConfig{SlotFile: path}, SealerDeps{Rule: rule, Signer: c.signers[0]})
	if e != nil {
		t.Fatal(e)
	}
	if v, h := s.Signed(); v != 2 || h != 42 {
		t.Fatal("slot record not reloaded")
	}
	if e := (durable{path}).store("garbage"); e != nil {
		t.Fatal(e)
	}
	if _, e = NewSealer(SealerConfig{SlotFile: path}, SealerDeps{Rule: rule, Signer: c.signers[0]}); e == nil {
		t.Fatal("corrupt slot record must stop the sealer")
	}
}

// finality-liveness.md V2: certificates apply in order from the parent's
// justified checkpoint; each source must already be justified, targets
// strictly increase, stay at or below the parent and on its chain; a
// target that is its source's child finalizes the source.
func TestCertificateChainStructure(t *testing.T) {
	cp := func(h uint64, tag byte) Checkpoint { return Checkpoint{h, bytes.Repeat([]byte{tag}, 32)} }
	j := cp(10, 1)
	raw, _ := json.Marshal(Finality{Justified: j, Finalized: cp(9, 2)})
	parent := composed.Envelope{Header: composed.Header{Version: 1, Height: 20, Finality: raw}}
	self := checkpointOf(parent)
	chain := map[uint64]Checkpoint{11: cp(11, 3), 15: cp(15, 4), 16: cp(16, 5)}
	on := func(c Checkpoint) (bool, error) { want, ok := chain[c.Height]; return ok && want.equal(c), nil }
	cert := func(s, t Checkpoint) Certificate { return Certificate{Vote: Vote{Source: s, Target: t}} }
	f, e := next(parent, []Certificate{cert(j, chain[11]), cert(j, chain[15]), cert(chain[15], chain[16]), cert(chain[16], self)}, on)
	if e != nil || !f.Justified.equal(self) || !f.Finalized.equal(chain[15]) {
		t.Fatalf("valid chain: %+v %v", f, e)
	}
	long := make([]Certificate, MaxChain+1)
	for name, c := range map[string][]Certificate{
		"source not justified":         {cert(chain[11], chain[15])},
		"targets decrease":             {cert(j, chain[15]), cert(j, chain[11])},
		"off this chain":               {cert(j, cp(15, 9))},
		"above the parent":             {cert(j, cp(21, 6))},
		"other block at parent height": {cert(j, cp(20, 7))},
		"too many":                     long,
	} {
		if _, e := next(parent, c, on); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, e := next(parent, []Certificate{cert(j, chain[15])}, nil); e == nil {
		t.Error("ancestor target accepted without chain history")
	}
	if f, e := next(parent, []Certificate{cert(j, self)}, nil); e != nil || !f.Justified.equal(self) {
		t.Errorf("parent target without history: %v", e)
	}
}
