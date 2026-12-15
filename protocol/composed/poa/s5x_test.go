package poa

import (
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

// S5x experiment in the deterministic cluster: shard 0 (root) keeps 5/7-style
// FFG votes but gates them on the child's signer support; shard 1 (child)
// does not vote and finalizes by signer majority plus the root's finalized
// anchor. The one-way outage that stalls the frozen rules for good
// (TestNeighborUnavailableWaitsAndCatchesUp: 11/9 forever at K=3) recovers.
func TestS5xOneWayOutageRecovers(t *testing.T) {
	for _, bs2p := range []bool{false, true} {
		t.Run(map[bool]string{false: "root FFG votes", true: "root block signatures"}[bs2p], func(t *testing.T) { s5xOneWay(t, bs2p) })
	}
}

func s5xOneWay(t *testing.T, bs2p bool) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: bs2p, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	trackers := make([]*SupportFinality, len(child.nodes))
	for i, m := range child.nodes {
		tr, e := NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: n.syncs[1]})
		if e != nil {
			t.Fatal(e)
		}
		trackers[i] = tr
	}
	childFinal := func() uint64 {
		var lo uint64 = ^uint64(0)
		for _, tr := range trackers {
			h, _ := tr.Final()
			lo = min(lo, h)
		}
		return lo
	}
	for slot := uint64(1); slot <= 40; slot++ {
		if slot%3 == 1 {
			n.transfer()
		}
		switch slot {
		case 10:
			n.down[0].Store(true) // the child cannot read the root
		case 16:
			n.down[0].Store(false)
		}
		n.step()
		for _, tr := range trackers {
			if _, e := tr.Check(n.ctx); e != nil {
				t.Fatal(e)
			}
		}
		t.Logf("slot %2d: root head %2d fin %2d | child head %2d fin %2d", slot,
			n.shards[0].head(n.shards[0].nodes[0]).Header.Height, n.finalized(0),
			child.head(child.nodes[0]).Header.Height, childFinal())
	}
	rootHead := n.shards[0].head(n.shards[0].nodes[0]).Header.Height
	lag := uint64(3)
	if bs2p {
		lag = 2*8 + 2 // a round is 2n = 8 heights
	}
	if f := n.finalized(0); f+lag < rootHead {
		t.Fatalf("root finality did not recover: %d at head %d", f, rootHead)
	}
	if f := childFinal(); f+nbrK+lag+1 < rootHead {
		t.Fatalf("child finality did not recover: %d at head %d", f, rootHead)
	}
	// Every child member found the same final block at the same height.
	h0, id0 := trackers[0].Final()
	for i, tr := range trackers[1:] {
		h, id := tr.Final()
		if h == h0 && id != id0 {
			t.Fatalf("member %d finalized another block at %d", i+1, h)
		}
	}
}

// S5x restart: a child member crashes and restarts; its persisted finality
// floor equals what a fresh tracker recomputes from the header chain, and the
// floor block independently checks out: >= 3 distinct signers from it to the
// head and the root's finalized chain references it at slot+K.
func TestS5xFloorSurvivesRestart(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	m := child.nodes[1]
	track := func() *SupportFinality {
		tr, e := NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: n.syncs[1]})
		if e != nil {
			t.Fatal(e)
		}
		return tr
	}
	tr := track()
	for slot := 1; slot <= 20; slot++ {
		n.step()
		if _, e := tr.Check(n.ctx); e != nil {
			t.Fatal(e)
		}
	}
	h1, id1 := tr.Final()
	if h1 == 0 {
		t.Fatal("no child finality before the crash")
	}
	child.crash(m)
	for range 3 {
		n.step()
	}
	child.start(m)
	n.step()
	floor, e := m.store.FinalityFloor(n.ctx)
	if e != nil || floor != id1 {
		t.Fatalf("persisted floor %x, tracker had %x (%v)", floor, id1, e)
	}
	fresh := track()
	if _, e := fresh.Check(n.ctx); e != nil {
		t.Fatal(e)
	}
	h2, id2 := fresh.Final()
	if h2 < h1 {
		t.Fatalf("fresh tracker final %d below the floor height %d", h2, h1)
	}
	// Independent check of the floor block from the header chain.
	fb := child.block(m, floor)
	signers := map[string]bool{}
	for id := child.head(m).ID(); ; {
		b := child.block(m, id)
		signers[string(b.Header.Producer)] = true
		if b.ID() == floor {
			break
		}
		id = core.ID(string(b.Header.Parent))
	}
	if len(signers) < 3 {
		t.Fatalf("floor block has %d signers", len(signers))
	}
	l := m.p.Layout()
	slot, _ := l.Slot(fb.Header.Height)
	a, ok, e := n.syncs[1].Anchor(0, slot+l.Delay-l.Activation[0])
	if e != nil || !ok || a.Refs[1] != floor {
		t.Fatalf("root finalized chain does not reference the floor: %v %v", ok, e)
	}
	_ = id2
}

// S5x phase 2: a single PoA cluster finalizing with block-signature votes
// (BlockVotes): finality advances round by round, never conflicts
// (cluster.check), and every member ends on the same finalized block.
func TestBS2PFinalizesWithBlockSignatures(t *testing.T) {
	c := newClusterSpec(t, 4, 0)
	c.bs2p = true
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.boot()
	defer c.close()
	for slot := 1; slot <= 60; slot++ {
		c.step()
		if slot%8 == 0 {
			_, maxHead, minFinal, maxFinal := c.progress()
			t.Logf("slot %2d: head %2d finalized %d..%d", slot, maxHead, minFinal, maxFinal)
		}
	}
	_, maxHead, minFinal, _ := c.progress()
	if minFinal+24 < maxHead || minFinal == 0 {
		t.Fatalf("finality %d lags head %d", minFinal, maxHead)
	}
	if len(c.heads()) != 1 {
		t.Fatal("members disagree")
	}
}

// S5x phase 2 regression (s5x7 stall at root height 2): the member scheduled
// for height 3 of the first round is absent. Its slot is filled under a
// timeout certificate; the fill block must not count as a vote of the absent
// member, must keep the round's tally, and finality must still advance.
func TestBS2PAbsentProducerInFirstRound(t *testing.T) {
	c := newClusterSpec(t, 4, 0)
	c.bs2p = true
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.boot()
	defer c.close()
	absent := c.nodes[Proposer(3, 0, 4)]
	c.crash(absent)
	for slot := 1; slot <= 40; slot++ {
		c.step()
		if slot%8 == 0 {
			_, maxHead, minFinal, maxFinal := c.progress()
			t.Logf("slot %2d: head %2d finalized %d..%d", slot, maxHead, minFinal, maxFinal)
		}
	}
	n := c.online()
	head := c.head(n)
	if head.Header.Height < 30 {
		t.Fatalf("chain stalled at %d", head.Header.Height)
	}
	// Walk the chain: blocks by the absent member never appear, fills keep
	// the tally of their parent's round (no bit of the absent member).
	absentIdx := absent.index
	for id := head.ID(); ; {
		b := c.block(n, id)
		if b.Header.Height == 0 {
			break
		}
		f, e := BlockVotesState(b)
		if e != nil {
			t.Fatal(e)
		}
		bit := byte(0x80 >> (absentIdx % 8))
		if f.Prepares[absentIdx/8]&bit != 0 || f.Commits[absentIdx/8]&bit != 0 {
			t.Fatalf("height %d counts the absent member", b.Header.Height)
		}
		id = core.ID(string(b.Header.Parent))
	}
	// Height 3 is a timeout fill by another member; it keeps the round's
	// state: same round and target as its parent, tallies equal to the
	// parent's plus at most the filler's own bit.
	fill := c.block(n, mustAncestor(t, c, n, head.ID(), 3))
	if len(fill.Header.Timeout) == 0 || string(fill.Header.Producer) == string(c.members[absentIdx].ID) {
		t.Fatalf("height 3 is not a timeout fill by another member")
	}
	pf, _ := BlockVotesState(c.block(n, core.ID(string(fill.Header.Parent))))
	ff, _ := BlockVotesState(fill)
	if ff.Round != pf.Round || !ff.Target.equal(pf.Target) {
		t.Fatalf("fill lost the round state: %+v after %+v", ff, pf)
	}
	if popcount(ff.Prepares) > popcount(pf.Prepares)+1 {
		t.Fatalf("fill added more than the filler's own prepare")
	}
	_, _, minFinal, _ := c.progress()
	if minFinal == 0 {
		t.Fatal("no finality with one absent member")
	}
}

func mustAncestor(t *testing.T, c *cluster, n *clusterNode, head core.ID, h uint64) core.ID {
	id, e := n.store.AncestorAt(c.ctx, head, h)
	if e != nil {
		t.Fatal(e)
	}
	return id
}

// S5x phase 2 regression (s5x8: root finality stalled while 2 of 7 members
// were offline): the member after each timeout fill builds on it at once,
// before its BlockVoter recorded an intent for that new head, and the draft
// abstained, so no round reached 5 prepares. Certificate now decides
// synchronously when no intent is recorded; with 2 absent members every
// round finalizes.
func TestBS2PTwoAbsentFinalizesEveryRound(t *testing.T) {
	c := newClusterSpec(t, 7, 0)
	c.bs2p = true
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.boot()
	defer c.close()
	c.crash(c.nodes[2])
	c.crash(c.nodes[6])
	for slot := 1; slot <= 70; slot++ {
		c.step()
	}
	_, maxHead, minFinal, _ := c.progress()
	t.Logf("head %d finalized %d", maxHead, minFinal)
	if minFinal == 0 || minFinal+2*14 < maxHead {
		t.Fatalf("finality %d lags head %d by more than two rounds", minFinal, maxHead)
	}
}
