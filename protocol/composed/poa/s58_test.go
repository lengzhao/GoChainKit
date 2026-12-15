package poa

// S5.8 verification (isolated experiment, never the default protocol): the
// root's strict-majority chain choice among safe candidates. BlockVotes
// orders heads by (Finalized, Justified, LMD majority, View, Height,
// placeholder, ID): at one safety level, the side of the fork holding the
// latest normal signature of a strict majority (4 of 7) wins; placeholders
// carry no weight; when both or neither side holds a majority the old order
// decides. The tests compare every scenario with the majority step off
// (noLMD) on the same schedule, check safety each slot (cluster.check), audit
// honest votes (voteAudit) and that partitioned sides never finalize with
// fewer than 5 members.

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

func s58Cluster(t *testing.T, ph, lmd bool) *cluster {
	c := newClusterSpec(t, s51N, 0)
	c.bs2p = true
	c.placeholders = ph
	c.noLMD = !lmd
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.boot()
	t.Cleanup(c.close)
	return c
}

func s58Modes(t *testing.T, f func(t *testing.T, ph, lmd bool)) {
	for _, ph := range []bool{true, false} {
		for _, lmd := range []bool{true, false} {
			name := map[bool]string{true: "placeholders", false: "timeout-fills"}[ph] + "/" + map[bool]string{true: "lmd", false: "base"}[lmd]
			t.Run(name, func(t *testing.T) { f(t, ph, lmd) })
		}
	}
}

// level names the rule that orders tips a and b (both on n's store):
// finalized, justified (prepare proof), lmd, or fallback (view/height/ID).
func (c *cluster) level(n *clusterNode, a, b composed.Envelope) (string, bool, bool) {
	fa, e := BlockVotesState(a)
	if e != nil {
		c.t.Fatal(e)
	}
	fb, e := BlockVotesState(b)
	if e != nil {
		c.t.Fatal(e)
	}
	ma, mb, e := n.bvotes.pairMajority(c.ctx, n.store, a, b)
	if e != nil {
		c.t.Fatal(e)
	}
	switch {
	case fa.Finalized.Height != fb.Finalized.Height:
		return "finalized", ma, mb
	case fa.Justified.Height != fb.Justified.Height:
		return "justified", ma, mb
	case ma != mb:
		return "lmd", ma, mb
	}
	return "fallback", ma, mb
}

// descends reports whether anc is tip or one of its ancestors on n's store.
func (c *cluster) descends(n *clusterNode, anc, tip core.ID) bool {
	if _, e := n.store.Block(c.ctx, anc); e != nil {
		return false // never seen
	}
	a := c.block(n, anc)
	for id := tip; ; {
		b := c.block(n, id)
		if b.Header.Height <= a.Header.Height {
			return id == anc
		}
		id = core.ID(string(b.Header.Parent))
	}
}

// observer is a fresh store outside the cluster (never produces or votes)
// holding the canonical chains of the given members: comparisons on it leave
// the members' own views untouched.
func (c *cluster) observer(from ...*clusterNode) *clusterNode {
	o := &clusterNode{index: 0, dir: c.t.TempDir()}
	c.start(o)
	o.online = false
	store := o.store
	c.t.Cleanup(func() { _ = store.Stop(c.ctx) })
	for _, n := range from {
		c.share(n, o, c.head(n).ID())
	}
	return o
}

// share copies b's chain into n (b may be on another member's store).
func (c *cluster) share(from, to *clusterNode, tip core.ID) {
	var missing []core.Block
	for id := tip; id != ""; {
		if _, e := to.store.Block(c.ctx, id); e == nil {
			break
		}
		b, e := from.store.Block(c.ctx, id)
		if e != nil {
			c.t.Fatal(e)
		}
		missing = append(missing, b)
		id, _ = from.p.Parent(b)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if e := c.deliver(to, missing[i]); e != nil {
			c.t.Fatalf("share m%02d→m%02d: %v", from.index, to.index, e)
		}
	}
}

// suffix describes n's chain above height h: blocks, placeholders and
// distinct normal producers.
func (c *cluster) suffix(n *clusterNode, h uint64) string {
	var blocks, phs int
	seen := map[string]bool{}
	for id := c.head(n).ID(); ; {
		b := c.block(n, id)
		if b.Header.Height <= h {
			break
		}
		blocks++
		if composed.IsPlaceholder(b) {
			phs++
		} else {
			seen[string(b.Header.Producer)] = true
		}
		id = core.ID(string(b.Header.Parent))
	}
	return fmt.Sprintf("%d blocks/%d ph/%d signers %v", blocks, phs, len(seen), keys(seen))
}

func (c *cluster) lmdCost() (calls, blocks int64) {
	for _, n := range c.nodes {
		if n.bvotes != nil {
			calls += n.bvotes.lmdCalls.Load()
			blocks += n.bvotes.lmdBlocks.Load()
		}
	}
	return
}

// 4:3 partition at every offset of a round, three rounds, then healed. With
// the majority step the 3-side always moves to the 4-side's head when the
// two tips share a safety level (in placeholder mode both sides grow at the
// same height, so the base order falls through to the tip's placeholder flag
// and the ID: a coin flip). Neither side finalizes while split.
func TestS58FourBeatsThreeEveryOffset(t *testing.T) {
	s58Modes(t, func(t *testing.T, ph, lmd bool) {
		var total, wins4, lmdDecided int
		var slotsSum int
		for off := 0; off < s51R; off++ {
			t.Run(fmt.Sprintf("offset%02d", off), func(t *testing.T) {
				c := s58Cluster(t, ph, lmd)
				a := newVoteAudit(c)
				for c.head(c.nodes[0]).Header.Height < uint64(2*s51R+off) {
					c.advance(nil)
				}
				fork := c.head(c.nodes[0]).Header.Height
				_, _, f0, _ := c.progress()
				c.setGroups(map[int]int{0: 1, 1: 1, 2: 1})
				for range 3 * s51R {
					c.advance(nil)
				}
				// Heal when the base order favors the 3-side: its member just
				// produced this slot (one height ahead of the 4-side).
				for i := 0; i < s51N && c.head(c.nodes[0]).Header.Height <= c.head(c.nodes[3]).Header.Height; i++ {
					c.advance(nil)
				}
				x, y := c.head(c.nodes[0]), c.head(c.nodes[3])
				lv, ma, mb := c.level(c.observer(c.nodes[0], c.nodes[3]), x, y)
				fa, fb := c.finalOf(c.nodes[0]), c.finalOf(c.nodes[3])
				s3, s4 := c.suffix(c.nodes[0], fork), c.suffix(c.nodes[3], fork)
				c.setGroups(nil)
				c.advance(nil)
				// One slot after the heal: which side did the 3-side join?
				side := "3"
				if c.descends(c.nodes[0], y.ID(), c.head(c.nodes[0]).ID()) {
					side = "4"
				}
				_, maxHead, _, _ := c.progress()
				slots := c.recoverWithin(3*s51R, maxHead, nil) + 1
				_, head, fin, _ := c.progress()
				calls, blocks := c.lmdCost()
				t.Logf("off %2d: fork %d; 3-side %s | 4-side %s; F %d|%d (before %d); level %s maj %v|%v → joined %s-side; healed in %d slots → head %d final %d; lmd %d calls / %d blocks read",
					off, fork, s3, s4, fa, fb, f0, lv, ma, mb, side, slots, head, fin, calls, blocks)
				if fa > f0+uint64(s51R) || fb > f0+uint64(s51R) {
					t.Fatalf("a partition side kept finalizing: %d -> %d|%d", f0, fa, fb)
				}
				if d := a.commitDoubles(); len(d) > 0 {
					t.Fatalf("honest double commit: %v", d)
				}
				// With timeout fills each side stalls at its first missed
				// slot (no 5 timeouts): at most 4 blocks, no majority.
				if ph && (ma || !mb) {
					t.Fatalf("expected the 4-side alone to hold a majority: %v|%v", ma, mb)
				}
				if lmd && lv == "lmd" && side != "4" {
					t.Fatalf("majority step on, same safety level: the 3-side kept its fork")
				}
				total++
				slotsSum += slots
				if side == "4" {
					wins4++
				}
				if lv == "lmd" {
					lmdDecided++
				}
			})
		}
		t.Logf("SUMMARY ph=%v lmd=%v: 4-side won %d/%d, majority decided %d/%d, mean recovery %.1f slots", ph, lmd, wins4, total, lmdDecided, total, float64(slotsSum)/float64(max(total, 1)))
	})
}

// Neither side has a majority: {0,1,2} | {3,4,5}, member 6 down. Both tips
// share a safety level and hold 3 latest signers each: the majority step
// does not apply and the result equals the base order. Member 6 returns at
// the heal; everyone converges and finalizes.
func TestS58NeitherSideMajority(t *testing.T) {
	s58Modes(t, func(t *testing.T, ph, lmd bool) {
		c := s58Cluster(t, ph, lmd)
		a := newVoteAudit(c)
		for c.head(c.nodes[0]).Header.Height < 2*s51R-1 {
			c.advance(nil)
		}
		c.crash(c.nodes[6])
		c.setGroups(map[int]int{0: 1, 1: 1, 2: 1})
		for range 2 * s51R {
			c.advance(nil)
		}
		x, y := c.head(c.nodes[0]), c.head(c.nodes[3])
		n := c.observer(c.nodes[0], c.nodes[3])
		lv, ma, mb := c.level(n, x, y)
		without, e := n.bvotes.Prefer(c.ctx, n.store, x, y, scoreOf(t, x), scoreOf(t, y))
		if e != nil {
			t.Fatal(e)
		}
		with := without
		if id, ok, e := n.bvotes.ChooseHead(c.ctx, n.store, []composed.Envelope{x, y}); e != nil {
			t.Fatal(e)
		} else if ok {
			with = id == y.ID()
		}
		t.Logf("3|3: tips x h%d %x, y h%d %x; level %s maj %v|%v; prefer 3-side B: with %v, without %v", x.Header.Height, []byte(x.ID())[:4], y.Header.Height, []byte(y.ID())[:4], lv, ma, mb, with, without)
		if x.ID() == y.ID() {
			t.Log("both sides stalled at the fork (no 5 timeouts on either side): one tip, nothing to choose")
		} else if ma || mb || with != without {
			t.Fatalf("no majority must fall back to the base order: %v|%v %v/%v", ma, mb, with, without)
		}
		c.start(c.nodes[6])
		c.setGroups(nil)
		_, maxHead, _, _ := c.progress()
		slots := c.recoverWithin(3*s51R, maxHead, nil)
		_, head, fin, _ := c.progress()
		t.Logf("healed + member 6 back: %d slots → head %d final %d", slots, head, fin)
		if d := a.commitDoubles(); len(d) > 0 {
			t.Fatalf("honest double commit: %v", d)
		}
	})
}

// scoreOf recomputes a block's 32-byte BlockVotes score from its header (the
// stored score is the same function of the chain).
func scoreOf(t *testing.T, e composed.Envelope) []byte {
	f, err := BlockVotesState(e)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 0, 32)
	out = append(out, u64(f.Finalized.Height)...)
	return append(out, encodeScore(f.Justified.Height, e.Header.View, e.Header.Height)...)
}

func u64(v uint64) []byte {
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(v)
		v >>= 8
	}
	return b
}

// Both sides above half: honest {0,1} | {2,3}, member 4 down, byzantine 5
// and 6 sign both forks at every slot (equally late signatures on both
// sides count on both): 4|4 latest signers, both majorities, neither side
// reaches 5 prepares, so both tips share a safety level and the base order
// decides. No side finalizes; after the heal (byzantine silent, member 4
// back) the five honest converge and finalize.
func TestS58BothSidesMajority(t *testing.T) {
	for _, lmd := range []bool{true, false} {
		t.Run(map[bool]string{true: "lmd", false: "base"}[lmd], func(t *testing.T) {
			c := s58Cluster(t, true, lmd)
			a := newVoteAudit(c)
			byz := []*clusterNode{c.nodes[5], c.nodes[6]}
			a.byz[5], a.byz[6] = true, true
			c.makeByzantine(c.nodes[5])
			c.makeByzantine(c.nodes[6])
			all := func(b *clusterNode, g int) []*clusterNode { return c.groupMembers(g) }
			for c.head(c.nodes[0]).Header.Height < 2*s51R-1 {
				c.advance(func() { c.byzAct(byz, all) })
			}
			f0 := c.finalOf(c.nodes[0])
			c.crash(c.nodes[4])
			c.setGroups(map[int]int{2: 1, 3: 1})
			for range 2 * s51R {
				c.advance(func() { c.byzAct(byz, all) })
			}
			x, y := c.head(c.nodes[0]), c.head(c.nodes[2])
			fa, fb := c.finalOf(c.nodes[0]), c.finalOf(c.nodes[2])
			o := c.observer(c.nodes[0], c.nodes[2])
			lv, ma, mb := c.level(o, x, y)
			t.Logf("{0,1}+byz | {2,3}+byz: heads %d|%d; level %s maj %v|%v; final %d|%d (before %d)", x.Header.Height, y.Header.Height, lv, ma, mb, fa, fb, f0)
			if !ma || !mb {
				t.Fatalf("not a double majority: %v|%v", ma, mb)
			}
			if lv == "lmd" {
				t.Fatalf("double majority must not be decided by the majority step")
			}
			if fa > f0+uint64(s51R) || fb > f0+uint64(s51R) {
				t.Fatalf("a 4-member side finalized: %d -> %d|%d", f0, fa, fb)
			}
			c.start(c.nodes[4])
			c.setGroups(nil)
			_, maxHead, _, _ := c.progress()
			none := func(*clusterNode, int) []*clusterNode { return nil }
			slots := c.recoverWithin(3*s51R, maxHead, func() { c.byzAct(byz, none) })
			_, head, fin, _ := c.progress()
			t.Logf("healed, byzantine silent, member 4 back: %d slots → head %d final %d", slots, head, fin)
			if len(a.doubles) > 0 {
				t.Fatalf("honest double vote: %v", a.doubles)
			}
		})
	}
}

// Late signature: {0,1,2} | {3,4,5} with member 6 down (no majority, base
// order picks W). Member 6 returns inside the losing side L and signs one
// slot there: L's suffix now holds 4 latest signers. At the heal every
// member, including W's, moves to L (with the step) although the base order
// prefers W. Member 6's earlier signatures (before the fork) do not count.
//
// Placeholder mode only: with timeout fills a 3-member side cannot fill a
// missed slot (no 5 timeouts), so one side of a 3|3 split never grows.
func TestS58LateSignatureFlipsChoice(t *testing.T) {
	for _, lmd := range []bool{true, false} {
		t.Run(map[bool]string{true: "lmd", false: "base"}[lmd], func(t *testing.T) { s58Late(t, lmd) })
	}
}

func s58Late(t *testing.T, lmd bool) {
	{
		c := s58Cluster(t, true, lmd)
		a := newVoteAudit(c)
		for c.head(c.nodes[0]).Header.Height < 2*s51R-1 {
			c.advance(nil)
		}
		c.crash(c.nodes[6])
		c.setGroups(map[int]int{0: 1, 1: 1, 2: 1})
		for range 2 * s51R {
			c.advance(nil)
		}
		x, y := c.head(c.nodes[0]), c.head(c.nodes[3])
		n := c.observer(c.nodes[0], c.nodes[3])
		n.bvotes.noLMD = true
		preferY, e := n.bvotes.Prefer(c.ctx, n.store, x, y, scoreOf(t, x), scoreOf(t, y))
		n.bvotes.noLMD = c.noLMD
		if e != nil {
			t.Fatal(e)
		}
		loserGroup := 0 // {3,4,5}
		if preferY {
			loserGroup = 1 // {0,1,2}
		}
		rep := c.nodes[3]
		if loserGroup == 1 {
			rep = c.nodes[0]
		}
		c.start(c.nodes[6])
		c.nodes[6].group = loserGroup
		c.share(rep, c.nodes[6], c.head(rep).ID())
		var late core.ID
		seal := c.onSeal
		c.onSeal = func(n *clusterNode, b core.Block) {
			seal(n, b)
			if n.index == 6 && late == "" {
				late = b.ID()
			}
		}
		for i := 0; late == "" && i < 2*s51N; i++ {
			c.advance(nil)
		}
		if late == "" || !c.descends(c.nodes[6], c.head(rep).ID(), late) && !c.descends(c.nodes[6], late, c.head(rep).ID()) {
			t.Fatal("setup: member 6 never signed on the losing side")
		}
		w := c.nodes[3]
		if loserGroup == 0 {
			w = c.nodes[0]
		}
		// Heal at a slot where the base order prefers W: W's member just
		// produced this slot's block while L's placeholder for it is not due
		// yet (W one height ahead).
		for i := 0; i < 2*s51N; i++ {
			if c.head(w).Header.Height > c.head(c.nodes[6]).Header.Height {
				break
			}
			c.advance(nil)
		}
		lh, wh := c.head(c.nodes[6]), c.head(w)
		o := c.observer(w, c.nodes[6])
		lv, mw, ml := c.level(o, wh, lh)
		o.bvotes.noLMD = true
		baseL, e := o.bvotes.Prefer(c.ctx, o.store, wh, lh, scoreOf(t, wh), scoreOf(t, lh))
		if e != nil {
			t.Fatal(e)
		}
		t.Logf("base prefers {%s} at the split; member 6 signed %x on the other side; at the heal (W h%d, L h%d) base prefers L: %v; level %s maj W %v | L %v", map[bool]string{true: "3,4,5", false: "0,1,2"}[preferY], []byte(late)[:4], wh.Header.Height, lh.Header.Height, baseL, lv, mw, ml)
		c.setGroups(nil)
		c.advance(nil)
		joinedL := c.descends(w, late, c.head(w).ID())
		_, maxHead, _, _ := c.progress()
		slots := c.recoverWithin(3*s51R, maxHead, nil) + 1
		_, head, fin, _ := c.progress()
		t.Logf("heal: W member on L's branch after 1 slot: %v; recovered in %d slots → head %d final %d", joinedL, slots, head, fin)
		if ml != true || mw {
			t.Fatalf("expected L alone to hold a majority after the late signature: W %v L %v", mw, ml)
		}
		if lmd && lv == "lmd" && !joinedL {
			t.Fatal("the late majority did not move the base winner")
		}
		if !lmd && joinedL && !baseL {
			t.Fatal("base order should have kept W")
		}
		if d := a.commitDoubles(); len(d) > 0 {
			t.Fatalf("honest double commit: %v", d)
		}
	}
}

// Placeholder zero weight: member 0 alone (placeholder mode) fills every
// other slot with placeholders and outgrows nothing; members 1..6 split
// {1,2,3} | {4,5,6}: three tips at one height. Placeholders never count
// toward a side: the lone fork has 1 signer whatever its length, and a
// placeholder-only suffix has none.
func TestS58PlaceholdersCarryNoWeight(t *testing.T) {
	for _, lmd := range []bool{true, false} {
		t.Run(map[bool]string{true: "lmd", false: "base"}[lmd], func(t *testing.T) {
			c := s58Cluster(t, true, lmd)
			for c.head(c.nodes[0]).Header.Height < 2*s51R-1 {
				c.advance(nil)
			}
			fork := c.head(c.nodes[0]).Header.Height
			c.setGroups(map[int]int{0: 2, 1: 1, 2: 1, 3: 1})
			for range s51R {
				c.advance(nil)
			}
			lone, big := c.head(c.nodes[0]), c.head(c.nodes[4])
			sl, sb := c.suffix(c.nodes[0], fork), c.suffix(c.nodes[4], fork)
			o := c.observer(c.nodes[0], c.nodes[4])
			lv, ml, mb := c.level(o, lone, big)
			t.Logf("lone m00 %s vs {4,5,6} %s: level %s maj %v|%v", sl, sb, lv, ml, mb)
			if ml || mb {
				t.Fatalf("1 vs 3 signers: no majority expected, got %v|%v", ml, mb)
			}
			// A placeholder-only suffix on the lone fork: member 0 crashes,
			// so its fork's next blocks are nobody's; compare a placeholder
			// child (built by member 0's worker before it went down) with
			// its parent's sibling on the big side.
			var ph composed.Envelope
			for id := lone.ID(); ; {
				b := c.block(c.nodes[0], id)
				if composed.IsPlaceholder(b) {
					ph = b
					break
				}
				id = core.ID(string(b.Header.Parent))
			}
			parent := c.block(o, core.ID(string(ph.Header.Parent)))
			mp, mq, e := o.bvotes.pairMajority(c.ctx, o.store, ph, parent)
			if e != nil {
				t.Fatal(e)
			}
			if mp || mq {
				t.Fatalf("a placeholder suffix counted: %v|%v", mp, mq)
			}
			c.setGroups(nil)
			_, maxHead, _, _ := c.progress()
			slots := c.recoverWithin(3*s51R, maxHead, nil)
			_, head, fin, _ := c.progress()
			t.Logf("healed in %d slots → head %d final %d", slots, head, fin)
		})
	}
}

// Restart: a 3-side member crashes during a 4:3 partition, the network
// heals and the 4-side head wins; the crashed member restarts from disk and
// joins the same head; then every member restarts and the head and its
// finality stay (the choice is a function of the stored blocks).
func TestS58RestartKeepsMajorityChoice(t *testing.T) {
	for _, ph := range []bool{true, false} {
		t.Run(map[bool]string{true: "placeholders", false: "timeout-fills"}[ph], func(t *testing.T) {
			c := s58Cluster(t, ph, true)
			a := newVoteAudit(c)
			for c.head(c.nodes[0]).Header.Height < 2*s51R+5 {
				c.advance(nil)
			}
			c.setGroups(map[int]int{0: 1, 1: 1, 2: 1})
			for range s51R {
				c.advance(nil)
			}
			c.crash(c.nodes[0])
			for range s51R {
				c.advance(nil)
			}
			y := c.head(c.nodes[3])
			c.setGroups(nil)
			c.start(c.nodes[0])
			c.advance(nil)
			for _, n := range c.nodes {
				if !c.descends(n, y.ID(), c.head(n).ID()) {
					x := c.head(n)
					lv, ma, mb := c.level(n, x, y)
					if lv == "lmd" {
						t.Fatalf("m%02d did not join the 4-side after restart (level %s %v|%v)", n.index, lv, ma, mb)
					}
					t.Logf("m%02d on the 3-side: decided by %s", n.index, lv)
				}
			}
			_, maxHead, _, _ := c.progress()
			slots := c.recoverWithin(3*s51R, maxHead, nil)
			before := map[int]core.ID{}
			fins := map[int]uint64{}
			for _, n := range c.nodes {
				before[n.index] = c.head(n).ID()
				fins[n.index] = c.finalOf(n)
			}
			for _, n := range c.nodes {
				c.crash(n)
			}
			for _, n := range c.nodes {
				c.start(n)
				if got := c.head(n).ID(); got != before[n.index] {
					t.Fatalf("m%02d head changed across restart", n.index)
				}
				if c.finalOf(n) != fins[n.index] {
					t.Fatalf("m%02d finality changed across restart", n.index)
				}
			}
			_, maxHead, _, _ = c.progress()
			again := c.recoverWithin(2*s51R, maxHead, nil)
			t.Logf("restarted 3-side member joined the 4-side; recovered in %d slots; full restart kept heads, recovered again in %d", slots, again)
			if d := a.commitDoubles(); len(d) > 0 {
				t.Fatalf("honest double commit: %v", d)
			}
		})
	}
}

// Common view: random schedules (groups of 1–4 members that change every few
// slots, crashes) build a block tree; every block any member imported is
// then replayed into fresh stores in random topological orders. All replays
// must end on one head (the choice depends on the view, not the arrival
// order); the test reports the order-dependent cases if any.
func TestS58CommonViewConverges(t *testing.T) {
	for _, ph := range []bool{true, false} {
		seeds := int64(6)
		if ph {
			seeds = 12
		}
		for seed := int64(1); seed <= seeds; seed++ {
			t.Run(fmt.Sprintf("%s/seed%d", map[bool]string{true: "placeholders", false: "timeout-fills"}[ph], seed), func(t *testing.T) {
				c := s58Cluster(t, ph, true)
				seen := map[core.ID]core.Block{}
				c.onDeliver = func(_ *clusterNode, b core.Block) { seen[b.ID()] = b }
				rng := rand.New(rand.NewSource(seed))
				for c.head(c.nodes[0]).Header.Height < 2*s51R {
					c.advance(nil)
				}
				for range 3 {
					g := map[int]int{}
					for i := range s51N {
						g[i] = rng.Intn(3)
					}
					c.setGroups(g)
					for range s51N + rng.Intn(s51N) {
						c.advance(nil)
					}
				}
				// Leave the tree unresolved: no final heal before the replay.
				var all []core.Block
				for _, b := range seen {
					all = append(all, b)
				}
				heads := map[core.ID]int{}
				var dur time.Duration
				var calls, blocks int64
				var leaves int
				var byLevel map[string]int
				var chosen core.ID
				var oldCycles int
				const replays = 8
				for r := range replays {
					o := &clusterNode{index: 0, dir: t.TempDir()}
					c.start(o)
					o.online = false
					order := topoShuffle(t, o, all, rand.New(rand.NewSource(seed*100+int64(r))))
					t0 := time.Now()
					for _, b := range order {
						if e := c.deliver(o, b); e != nil {
							if strings.Contains(e.Error(), "side branch rejected") {
								continue
							}
							t.Fatalf("replay %d: %v", r, e)
						}
					}
					dur += time.Since(t0)
					id, _ := o.store.Head(c.ctx)
					heads[id]++
					calls += o.bvotes.lmdCalls.Load()
					blocks += o.bvotes.lmdBlocks.Load()
					if r == replays-1 {
						leaves, byLevel, chosen, oldCycles = c.leafOrder(o, all)
					}
					_ = o.store.Stop(c.ctx)
				}
				var ids []string
				for id, k := range heads {
					ids = append(ids, fmt.Sprintf("%x×%d", []byte(id)[:4], k))
				}
				sort.Strings(ids)
				t.Logf("%d blocks, %d leaves (pairs decided by %v; ba2f6ec pairwise cycles %d), %d replays → heads %v, candidate-set choice %x; per replay %.0f ms, %d choices, %d blocks read", len(all), leaves, byLevel, oldCycles, replays, ids, []byte(chosen)[:4], float64(dur.Milliseconds())/replays, calls/replays, blocks/replays)
				if len(heads) != 1 {
					t.Errorf("ORDER-DEPENDENT: %d distinct heads over %d replays", len(heads), replays)
				}
				if heads[chosen] != replays {
					t.Errorf("replay heads %v differ from the candidate-set choice over all leaves %x", ids, []byte(chosen)[:4])
				}
			})
		}
	}
}

// topoShuffle orders blocks so every parent precedes its children, choosing
// uniformly among ready blocks.
func topoShuffle(t *testing.T, n *clusterNode, all []core.Block, rng *rand.Rand) []core.Block {
	children := map[core.ID][]core.Block{}
	have := map[core.ID]bool{}
	for _, b := range all {
		have[b.ID()] = true
	}
	var ready []core.Block
	for _, b := range all {
		p, e := n.p.Parent(b)
		if e != nil {
			t.Fatal(e)
		}
		if have[p] {
			children[p] = append(children[p], b)
		} else {
			ready = append(ready, b)
		}
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].ID() < ready[j].ID() })
	var out []core.Block
	for len(ready) > 0 {
		i := rng.Intn(len(ready))
		b := ready[i]
		ready[i] = ready[len(ready)-1]
		ready = ready[:len(ready)-1]
		out = append(out, b)
		ch := children[b.ID()]
		sort.Slice(ch, func(i, j int) bool { return ch[i].ID() < ch[j].ID() })
		ready = append(ready, ch...)
	}
	return out
}

// leafOrder reports, for the replayed tree on o, the leaf count, the rule
// deciding each pair of leaves, the candidate-set choice over all leaves and
// the number of preference cycles ba2f6ec's pairwise rule would have among
// three leaves (diagnostic).
func (c *cluster) leafOrder(o *clusterNode, all []core.Block) (int, map[string]int, core.ID, int) {
	parent := map[core.ID]bool{}
	for _, b := range all {
		p, _ := o.p.Parent(b)
		parent[p] = true
	}
	var leaves []composed.Envelope
	for _, b := range all {
		if !parent[b.ID()] {
			if _, e := o.store.Block(c.ctx, b.ID()); e != nil {
				continue // rejected side branch
			}
			leaves = append(leaves, c.block(o, b.ID()))
		}
	}
	n := len(leaves)
	old := make([][]bool, n) // old[i][j]: ba2f6ec prefers j over i
	byLevel := map[string]int{}
	for i := range leaves {
		old[i] = make([]bool, n)
		for j := range leaves {
			if i == j {
				continue
			}
			mi, mj, e := o.bvotes.pairMajority(c.ctx, o.store, leaves[i], leaves[j])
			if e != nil {
				c.t.Fatal(e)
			}
			v, e := o.bvotes.Prefer(c.ctx, o.store, leaves[i], leaves[j], scoreOf(c.t, leaves[i]), scoreOf(c.t, leaves[j]))
			if e != nil {
				c.t.Fatal(e)
			}
			fi, _ := BlockVotesState(leaves[i])
			fj, _ := BlockVotesState(leaves[j])
			if mi != mj && fi.Finalized.Height == fj.Finalized.Height && fi.Justified.Height == fj.Justified.Height {
				v = mj
			}
			old[i][j] = v
			if i < j {
				lv, _, _ := c.level(o, leaves[i], leaves[j])
				byLevel[lv]++
			}
		}
	}
	cycles := 0
	for i := range leaves {
		for j := range leaves {
			for k := range leaves {
				if i != j && j != k && i != k && old[i][j] && old[j][k] && old[k][i] {
					cycles++
				}
			}
		}
	}
	chosen, ok, e := o.bvotes.ChooseHead(c.ctx, o.store, leaves)
	if e != nil || !ok {
		c.t.Fatalf("choose: %v %v", ok, e)
	}
	return n, byLevel, chosen, cycles / 3
}

// pairMajority is ba2f6ec's pairwise rule, kept in the tests for
// diagnostics only: whether a strict member majority has its latest normal
// signature on each fork suffix of a and b (for two tips ChooseHead decides
// the same way).
func (c *BlockVotes) pairMajority(ctx context.Context, h core.ChainStore, a, b composed.Envelope) (bool, bool, error) {
	type mark struct {
		ts     int64
		height uint64
		side   int // 1 = a, 2 = b, 3 = both
	}
	latest := map[string]mark{}
	note := func(e composed.Envelope, side int) {
		if composed.IsPlaceholder(e) || len(e.Header.Producer) == 0 {
			return
		}
		k := string(e.Header.Producer)
		m, ok := latest[k]
		switch {
		case !ok || e.Header.Timestamp > m.ts || (e.Header.Timestamp == m.ts && e.Header.Height > m.height):
			latest[k] = mark{e.Header.Timestamp, e.Header.Height, side}
		case e.Header.Timestamp == m.ts && e.Header.Height == m.height:
			latest[k] = mark{m.ts, m.height, m.side | side}
		}
	}
	parent := func(e composed.Envelope) (composed.Envelope, error) {
		blk, err := h.Block(ctx, core.ID(string(e.Header.Parent)))
		if err != nil {
			return composed.Envelope{}, err
		}
		return composed.Unwrap(blk)
	}
	xa, xb := a, b
	var e error
	for xa.ID() != xb.ID() {
		if e = ctx.Err(); e != nil {
			return false, false, e
		}
		if xa.Header.Height == 0 && xb.Header.Height == 0 {
			return false, false, fmt.Errorf("block votes: no common ancestor")
		}
		if xa.Header.Height >= xb.Header.Height {
			note(xa, 1)
			if xa, e = parent(xa); e != nil {
				return false, false, e
			}
		} else {
			note(xb, 2)
			if xb, e = parent(xb); e != nil {
				return false, false, e
			}
		}
	}
	ms, e := c.members(ctx, xa.ID())
	if e != nil {
		return false, false, e
	}
	var na, nb int
	for _, m := range ms {
		s := latest[string(m.ID)].side
		if s&1 != 0 {
			na++
		}
		if s&2 != 0 {
			nb++
		}
	}
	need := len(ms)/2 + 1
	return na >= need, nb >= need, nil
}
