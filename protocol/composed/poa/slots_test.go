package poa

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// Conflict vectors of consensus.md §9 owned by S2 (CV-02 … CV-15).

// slotChain is a 21-member rule with a committee that can sign anything.
type slotChain struct {
	t       *testing.T
	ctx     context.Context
	c       committee
	rule    *Rules
	binding []byte
}

func newSlotChain(t *testing.T, n int, evidence string) *slotChain {
	c := newCommittee(t, n, 1)
	members, _ := NewMembers(MembersConfig{Members: c.members})
	rule, e := New(Config{GenesisTime: 100, SlotSeconds: 2, EvidenceFile: evidence}, Deps{Members: members, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	return &slotChain{t: t, ctx: context.Background(), c: c, rule: rule, binding: bytes.Repeat([]byte{3}, 32)}
}

func (s *slotChain) parent(height, view uint64) composed.Envelope {
	ts, _ := s.rule.Timestamp(height)
	return composed.Envelope{Header: composed.Header{Version: 1, Binding: s.binding, Height: height, View: view, Timestamp: ts}}
}

// tc signs Timeout{height, view} by the given member indices on binding.
func (s *slotChain) tc(binding []byte, height, view uint64, who []int, signers committee) TimeoutCertificate {
	top := 0
	for _, i := range who {
		top = max(top, i)
	}
	out := TimeoutCertificate{Height: height, View: view, Signers: make([]byte, top/8+1)}
	for _, i := range who {
		out.Signers[i/8] |= 0x80 >> (i % 8)
	}
	for _, i := range out.Indices() {
		sig, e := signers.signers[i%len(signers.signers)].Sign(s.ctx, TimeoutDomain(core.ID(string(binding))), TimeoutPayload(height, view))
		if e != nil {
			s.t.Fatal(e)
		}
		out.Signatures = append(out.Signatures, sig)
	}
	return out
}

// block positions, schedules and seals a child of parent; mutate runs before
// the consensus field is derived (with fix) or after it (without).
func (s *slotChain) block(parent composed.Envelope, tc *TimeoutCertificate, mutate func(*composed.Envelope)) composed.Envelope {
	s.t.Helper()
	h := composed.Header{Version: 1, Binding: s.binding, Parent: []byte(parent.ID()), Height: parent.Header.Height + 1, StateRoot: make([]byte, 32), ReceiptsRoot: make([]byte, 32)}
	h.Timestamp, _ = s.rule.Timestamp(h.Height)
	h.View = parent.Header.View
	if tc != nil {
		raw, e := tc.Encode()
		if e != nil {
			s.t.Fatal(e)
		}
		h.View, h.Timeout = tc.View+1, raw
	}
	b := composed.Envelope{Header: h}
	if mutate != nil {
		mutate(&b)
	}
	idx := Proposer(b.Header.Height, b.Header.View, len(s.c.members))
	b.Header.Producer = []byte(s.c.members[idx].ID)
	set, _ := s.rule.deps.Members.Members(s.ctx, func() core.Block { x, _ := composed.Wrap(parent); return x }())
	b.Header.Consensus = ConsensusV2{Height: b.Header.Height, View: b.Header.View, MemberSet: setID(set.ID)}.Encode()
	domain, payload, e := Signing(b.Header)
	if e != nil {
		s.t.Fatal(e)
	}
	if b.Proof, e = s.c.signers[idx].Sign(s.ctx, domain, payload); e != nil {
		s.t.Fatal(e)
	}
	return b
}

func (s *slotChain) validate(parent, b composed.Envelope) error {
	return s.rule.Validate(s.ctx, nil, parent, b, true)
}

// CV-02 … CV-06: what authorizes a position.
func TestFillAuthorization(t *testing.T) {
	s := newSlotChain(t, 21, "")
	quorum := []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14}
	parent := s.parent(129, 0)
	good := s.tc(s.binding, 130, 0, quorum, s.c)
	fill := s.block(parent, &good, nil)
	if e := s.validate(parent, fill); e != nil {
		t.Fatalf("authorized fill block: %v", e)
	}
	if want := s.c.members[Proposer(130, 1, 21)].ID; string(fill.Header.Producer) != string(want) {
		t.Fatal("fill block not by proposer(h, TC.View+1)")
	}
	normal := s.block(parent, nil, nil)
	if e := s.validate(parent, normal); e != nil {
		t.Fatalf("normal block: %v", e)
	}
	other := newCommittee(t, 21, 101)
	dup := s.tc(s.binding, 130, 0, quorum, s.c)
	dup.Signatures[1] = dup.Signatures[0]
	for name, tc := range map[string]TimeoutCertificate{
		"CV-02 14 signatures":       s.tc(s.binding, 130, 0, quorum[:14], s.c),
		"CV-02 duplicate signer":    dup,
		"CV-02 other shard members": s.tc(s.binding, 130, 0, quorum, other),
		"CV-02 outside member set":  s.tc(s.binding, 130, 0, append(quorum[:14:14], 21), s.c),
		"CV-01 other binding":       s.tc(bytes.Repeat([]byte{4}, 32), 130, 0, quorum, s.c),
		"CV-03 TC.Height != h":      s.tc(s.binding, 131, 0, quorum, s.c),
	} {
		if e := s.validate(parent, s.block(parent, &tc, nil)); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// CV-03: View != TC.View+1 and TC.View < parent.View.
	if e := s.validate(parent, s.block(parent, &good, func(b *composed.Envelope) { b.Header.View = 2 })); e == nil {
		t.Error("CV-03 view != TC.View+1 accepted")
	}
	high := s.parent(129, 1)
	if e := s.validate(high, s.block(high, &good, nil)); e == nil {
		t.Error("CV-03 TC.View < parent.View accepted")
	}
	// CV-04: a fill block carries no user transactions.
	withTx := s.block(parent, &good, nil)
	withTx.Transactions = [][]byte{{1}}
	if e := s.validate(parent, withTx); e == nil || !strings.Contains(e.Error(), "fill block") {
		t.Errorf("CV-04 fill block with a transaction: %v", e)
	}
	// CV-05: no TC but a view change; producer other than proposer(h, View).
	if e := s.validate(parent, s.block(parent, nil, func(b *composed.Envelope) { b.Header.View = 1 })); e == nil {
		t.Error("CV-05 view change without TC accepted")
	}
	wrong := s.block(parent, nil, nil)
	wrong.Header.Producer = []byte(s.c.members[Proposer(130, 1, 21)].ID)
	if e := s.validate(parent, wrong); e == nil {
		t.Error("CV-05 wrong producer accepted")
	}
	// CV-06: timestamp ≠ G+h×S or parent height ≠ h−1.
	if e := s.validate(parent, s.block(parent, nil, func(b *composed.Envelope) { b.Header.Timestamp++ })); e == nil {
		t.Error("CV-06 timestamp accepted")
	}
	if e := s.validate(s.parent(128, 0), s.block(parent, nil, nil)); e == nil {
		t.Error("CV-06 parent height accepted")
	}
	// Overflowing slot clock.
	if _, e := s.rule.Timestamp(^uint64(0)); e == nil {
		t.Error("timestamp overflow accepted")
	}
	// Position offers a pooled certificate only from the parent's view on.
	s.rule.AddTimeout(good, 0)
	h := composed.Header{Height: 130}
	if e := s.rule.Position(s.ctx, parent, &h); e != nil || h.View != 1 || len(h.Timeout) == 0 {
		t.Fatalf("position with certificate: %+v %v", h, e)
	}
	h = composed.Header{Height: 130}
	if e := s.rule.Position(s.ctx, s.parent(129, 2), &h); e != nil || h.View != 2 || len(h.Timeout) != 0 {
		t.Fatalf("stale certificate offered: %+v %v", h, e)
	}
}

// CV-12: a producer signing two blocks at one (h, v) yields self-verifiable
// double-block evidence; the same block seen twice does not.
func TestDoubleBlockEvidence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "block-evidence.jsonl")
	s := newSlotChain(t, 4, path)
	parent := s.parent(9, 0)
	a := s.block(parent, nil, nil)
	b := s.block(parent, nil, func(b *composed.Envelope) { b.Header.StateRoot = bytes.Repeat([]byte{1}, 32) })
	for _, x := range []composed.Envelope{a, a, b, b} {
		if e := s.validate(parent, x); e != nil {
			t.Fatal(e)
		}
	}
	ev := s.rule.BlockEvidence()
	if len(ev) != 1 || ev[0].Kind != "double-block" || ev[0].Height != 10 || ev[0].View != 0 {
		t.Fatalf("evidence %+v", ev)
	}
	member := s.c.members[Proposer(10, 0, 4)]
	for _, side := range []SignedHeader{ev[0].A, ev[0].B} {
		domain, payload, _ := Signing(side.Header)
		if e := (&suite.Verifier{}).Verify(s.ctx, member.Key, domain, payload, side.Proof); e != nil {
			t.Fatal("evidence does not verify", e)
		}
	}
	raw, e := os.ReadFile(path)
	if e != nil || len(raw) == 0 {
		t.Fatalf("evidence file %q %v", raw, e)
	}
	var stored BlockEvidence
	if e = wirecodec.Unmarshal(raw, &stored); e != nil || string(stored.Member) != string(member.ID) {
		t.Fatal("evidence file content", e)
	}
	// The next view at the same height is no equivocation.
	quorum := s.tc(s.binding, 10, 0, []int{0, 1, 2}, s.c)
	if e = s.validate(parent, s.block(parent, &quorum, nil)); e != nil || len(s.rule.BlockEvidence()) != 1 {
		t.Fatal("fill block reported as equivocation", e)
	}
}

// CV-07: one offline proposer; its height is filled about 2S later by
// proposer(h, 1), which then keeps rotating in view 1; nothing skips.
func TestClusterOfflineProposerFilled(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(3)
	h := c.head(c.nodes[0]).Header.Height + 1
	gone := c.nodes[Proposer(h, 0, shardMembers)]
	c.crash(gone)
	c.steps(1) // the slot of h passes: no block
	if got := c.head(c.online()).Header.Height; got != h-1 {
		t.Fatalf("height %d produced by an offline proposer", got)
	}
	c.steps(1) // deadline G+h·S+S reached: TC(h, 0) and the fill block
	n := c.online()
	fill := c.block(n, c.ancestorAt(n, h))
	if len(fill.Header.Timeout) == 0 || fill.Header.View != 1 || string(fill.Header.Producer) != string(c.members[Proposer(h, 1, shardMembers)].ID) {
		t.Fatalf("height %d: view %d producer %s", h, fill.Header.View, fill.Header.Producer)
	}
	c.steps(3)
	head := c.head(n)
	if slot := uint64((c.now - clusterGenesis) / clusterSlot); head.Header.Height != slot || head.Header.View != 1 {
		t.Fatalf("head %d view %d at slot %d", head.Header.Height, head.Header.View, slot)
	}
	if c.fills() != 1 {
		t.Fatalf("%d fills", c.fills())
	}
}

// CV-08 / CV-09 / CV-13: a late normal block wins when it arrives before a
// timeout certificate, loses to the fill block after one, and timeouts of a
// minority never block voting for it.
func TestClusterLateProposal(t *testing.T) {
	t.Parallel()
	// CV-09: offline for its slot only, back before the deadline.
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(3)
	h := c.head(c.nodes[0]).Header.Height + 1
	late := c.nodes[Proposer(h, 0, shardMembers)]
	late.group = 1
	c.now += clusterSlot // its slot: isolated, its block reaches nobody
	c.settle()
	late.group = 0
	c.steps(1)
	if b := c.block(c.nodes[0], c.ancestorAt(c.nodes[0], h)); b.Header.View != 0 || string(b.Header.Producer) != string(c.members[late.index].ID) || c.fills() != 0 {
		t.Fatalf("CV-09: height %d view %d by %s", h, b.Header.View, b.Header.Producer)
	}
	// CV-08: isolated until the others formed TC(h', 0) and filled.
	h = c.head(c.nodes[0]).Header.Height + 1
	late = c.nodes[Proposer(h, c.head(c.nodes[0]).Header.View, shardMembers)]
	late.group = 1
	c.steps(3)
	lateHead := c.head(late)
	if lateHead.Header.Height != h || lateHead.Header.View != 0 {
		t.Fatalf("isolated proposer head %d view %d", lateHead.Header.Height, lateHead.Header.View)
	}
	late.group = 0
	c.steps(3)
	if len(c.heads()) != 1 {
		t.Fatal("no convergence after the late block")
	}
	fill := c.block(late, c.ancestorAt(late, h))
	if fill.ID() == lateHead.ID() || len(fill.Header.Timeout) == 0 {
		t.Fatal("CV-08: the late block beat the fill block")
	}
	_, _, minFinal, _ := c.progress()
	if minFinal < h {
		t.Fatalf("CV-08: finality did not move past the fill (finalized %d, h %d)", minFinal, h)
	}
	// CV-13: a minority (< Q) times out, then sees the late block: no TC,
	// everyone votes for the late block and finality continues.
	_, _, f0, _ := c.progress()
	h = c.head(c.nodes[0]).Header.Height + 1
	view := c.head(c.nodes[0]).Header.View
	late = c.nodes[Proposer(h, view, shardMembers)]
	minority := 0
	for _, n := range c.nodes {
		if n != late && minority < Quorum(shardMembers)-1-tolerated() {
			n.group = 2
			minority++
		}
	}
	c.steps(2)
	timedOut := 0
	for _, n := range c.nodes {
		n.voter.mu.Lock()
		if _, ok := n.voter.tvotes[position{h, view}][n.index]; ok {
			timedOut++
		}
		n.voter.mu.Unlock()
	}
	if timedOut == 0 || timedOut >= Quorum(shardMembers) {
		t.Fatalf("CV-13 setup: %d members timed out", timedOut)
	}
	for _, n := range c.nodes {
		n.group = 0
	}
	c.steps(4)
	b := c.block(c.nodes[0], c.ancestorAt(c.nodes[0], h))
	if b.Header.View != view || len(b.Header.Timeout) != 0 {
		t.Fatal("CV-13: the late block lost without a certificate")
	}
	if _, _, f1, _ := c.progress(); f1 <= f0+2 {
		t.Fatalf("CV-13: finality stuck at %d (was %d)", f1, f0)
	}
}

// CV-10: the whole shard is down for 35 slots; on recovery every height is
// produced in order by its own proposer at once, one offline member's
// heights each get their own certificate, and nothing is skipped or
// double-signed.
func TestClusterOutageCatchUp(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(3)
	before := c.head(c.nodes[0]).Header.Height
	for _, n := range c.nodes {
		c.crash(n)
	}
	c.now += 35 * clusterSlot
	for _, n := range c.nodes[:shardMembers-1] {
		c.start(n)
	}
	// Each of the offline member's positions waits one timeout (S); the
	// others' heights follow at once, so the chain gains on the clock.
	n := c.online()
	var slot uint64
	var head composed.Envelope
	for range 40 {
		c.steps(1)
		slot, head = uint64((c.now-clusterGenesis)/clusterSlot), c.head(n)
		if head.Header.Height == slot {
			break
		}
	}
	if head.Header.Height != slot {
		t.Fatalf("caught up to %d of slot %d (before %d)", head.Header.Height, slot, before)
	}
	// Count the offline member's view-0 positions between before and slot.
	missing := 0
	for v := c.head(n); v.Header.Height > before; v = c.block(n, core.ID(string(v.Header.Parent))) {
		if want := v.Header.Timestamp; want != clusterGenesis+int64(v.Header.Height)*clusterSlot {
			t.Fatalf("height %d stamped %d", v.Header.Height, want)
		}
		if len(v.Header.Timeout) != 0 {
			missing++
		}
	}
	if missing == 0 || missing > (int(slot-before)+shardMembers-1)/shardMembers+1 {
		t.Fatalf("%d fill blocks for one offline member over %d heights", missing, slot-before)
	}
	for _, m := range c.nodes[:shardMembers-1] {
		if len(m.rule.BlockEvidence()) != 0 {
			t.Fatal("double-block evidence during catch-up")
		}
	}
}

// ancestorAt is n's canonical block ID at height.
func (c *cluster) ancestorAt(n *clusterNode, height uint64) core.ID {
	v := c.head(n)
	for v.Header.Height > height {
		v = c.block(n, core.ID(string(v.Header.Parent)))
	}
	return v.ID()
}
