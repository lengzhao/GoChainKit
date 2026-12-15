package poa

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5.10 (isolated control, not a protocol decision): does a shard's own fork
// choice agree with its neighbors' view of it when two branches of the leaf
// A both reach a 4/7 signer majority, and does the root recover C167 (the
// first root block depending on the replaced branch) safely?
//
// Base: S5.4 combination 759abf5 + S5.6 42ba287 (per-epoch majority, Rewind
// never deletes a lock target) + S5.8's candidate-set hook (storage
// HeadChooser). Four shards × 7 members, K = 30, same topology as S5.4c:
// root C = 0 (BS2P 5/7, child support 4), B = 1, A = 3, D = 2. The neighbor
// majority is 4 here (the S5.6 harness hard-codes 3 for every member count).
//
// Choice rules compared (spec.descent):
//   - "": S5.6 as merged: own choice by score, neighbor view by pairwise
//     earliest majority (the S5.4c reproduction);
//   - "majority" (scheme 1): own choice and neighbor view both by
//     shard.MajorityDescent (earliest same-epoch majority at each fork point
//     of the common candidate set, then score), bounded by the finality
//     floor / finalized parent anchor;
//   - "final" (scheme 2): both by score only, bounded by the same floor and
//     anchors: only finalized parent references constrain the choice.
//
// Nothing clears a lock, deletes a lock target, rolls back finality, treats a
// lock as finality or waits for child finality; A only talks to B.

// s510Case: order "XY" replays S5.4c (B reads X from A100's proposer, X
// signed by g1 = 4 members 100..crashAt-1, then g1 crashes and A is
// unavailable to B; three of g1 rejoin at crashAt+3; B reads A's majority
// from restoreAt). Order "YX" reverses the arrival: B reads the Y side
// (m5) from 100 while A stays available; the rejoiners restart with an
// empty chain store (X data lost: they can only sign Y); A100's proposer
// keeps X and restarts isolated at restoreAt, serving X to B, and joins A at
// restoreAt+4.
type s510Case struct {
	descent   string
	order     string
	crashAt   uint64
	restoreAt uint64
	top       uint64
	// keep: in YX the rejoiners keep their X data (no wipe).
	keep bool
	// depth sets S5.7 FinalForkDepth (0: only the default 64 window).
	depth int
}

// s510Result extends the S5.4c record with what the parent saw when B's
// view of A switched branches.
type s510Result struct {
	*s54cResult
	// views are B's view of A at height 100 over time ("X", "Y", "-").
	views []string
	// switches records each change of B's view with the root's state of
	// the first dependent root block C160 on the old view.
	switches []string
	// aSwitches records A's own canonical A100 changes.
	aSwitches []string
	// lockHeld counts root members whose rollback was refused (lock target).
	lockHeld   int
	firstStall uint64
	// yMax is the most distinct signers above the fork any member's Y
	// branch carried while it was Y (< 4: no double majority).
	yMax int
	// staleB records, when C's view of B leaves B's canonical chain, the
	// view's block, its direct references and where their data is.
	staleB []string
}

const s510Y = 5 // a Y-side member of A (g1 = 1..4 for A100's proposer 1)

func runS510(t *testing.T, cs s510Case) *s510Result {
	x := newS54cNet(t, func(sp *neighborSpec) {
		sp.descent, sp.neighborMajority, sp.finalForkDepth = cs.descent, s54cNeed, cs.depth
	})
	n := x.n
	alice := n.user.addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	for _, c := range n.shards {
		c.depthRejects = map[string]int{}
	}
	p100 := Proposer(100, 0, len(A.nodes))
	g1 := []int{p100, (p100 + 1) % 7, (p100 + 2) % 7, (p100 + 3) % 7}
	if slices.Contains(g1, s510Y) {
		t.Fatalf("m%d in g1 %v", s510Y, g1)
	}
	rejoin := g1[1:]
	r := &s510Result{s54cResult: &s54cResult{x: x, stall: map[int]uint64{}}}
	last := map[int]uint64{}
	count := func(m *clusterNode, tip core.ID) int {
		set := map[string]bool{}
		for id := tip; ; {
			b := A.block(m, id)
			if b.Header.Height < 100 {
				break
			}
			if len(b.Header.Producer) > 0 {
				set[string(b.Header.Producer)] = true
			}
			id = core.ID(string(b.Header.Parent))
		}
		return len(set)
	}
	name := func(id core.ID) string {
		switch {
		case id == "":
			return "-"
		case id == r.oldA100:
			return "X"
		default:
			return "Y"
		}
	}
	// rootState: the root's state of its first block on the old dependency
	// (C160 references B130, which references A100).
	rootState := func() string {
		if r.oldC160 == "" {
			return "C160 not built"
		}
		if x.final[s4C][160] == r.oldC160 {
			return fmt.Sprintf("final (C final %d)", x.low(s4C))
		}
		for _, m := range C.nodes {
			if l := m.bvoter.Lock(); m.online && l.Target.Height >= 160 {
				return fmt.Sprintf("locked T%d (C final %d)", l.Target.Height, x.low(s4C))
			}
		}
		return fmt.Sprintf("unlocked (C head %d final %d)", x.head(s4C), x.low(s4C))
	}
	var lastView, lastA string
	for x.slot < cs.top {
		slot := x.slot + 1
		switch slot {
		case 100:
			for _, i := range g1 {
				A.nodes[i].group = 1
			}
			if cs.order == "YX" {
				n.from[s4A].Store(s510Y)
			} else {
				n.from[s4A].Store(int32(p100))
			}
			r.x1 = n.submit(s4A, xfer(s4A, s4B, 1, 30, 2, alice))
			r.x2 = n.submit(s4A, xfer(s4A, s4C, 2, 40, 2, alice))
		case 130:
			r.y = n.submit(s4B, xfer(s4B, s4C, 1, 25, 3, alice))
		case cs.crashAt:
			for _, i := range g1 {
				A.crash(A.nodes[i])
			}
			if cs.order != "YX" {
				n.down[s4A].Store(true)
			}
		case cs.crashAt + 3:
			for _, i := range rejoin {
				m := A.nodes[i]
				if cs.order == "YX" && !cs.keep {
					// X data lost: the slot file (double-sign guard) stays.
					if e := os.Remove(filepath.Join(m.dir, "chain.db")); e != nil {
						t.Fatal(e)
					}
				}
				m.group = 0
				A.start(m)
			}
		case cs.restoreAt:
			if cs.order == "YX" {
				m := A.nodes[p100]
				A.start(m) // still group 1: keeps and serves X
				n.from[s4A].Store(int32(p100))
			} else {
				n.from[s4A].Store(0)
				n.down[s4A].Store(false)
			}
		case cs.restoreAt + 4:
			if cs.order == "YX" {
				n.from[s4A].Store(0)
			}
			for _, i := range g1 {
				m := A.nodes[i]
				m.group = 0
				if !m.online {
					A.start(m)
				}
			}
		}
		x.step()
		switch slot {
		case 100:
			A.pool = nil
			r.oldA100 = mustHead(t, A, A.nodes[p100])
		case 161:
			r.b129, r.c159 = x.at(s4B, 129), x.at(s4C, 159)
			r.oldB130, r.oldC160 = x.at(s4B, 130), x.at(s4C, 160)
		case 168:
			r.oldC167 = x.at(s4C, 167)
		}
		if slot >= 100 {
			v := ""
			if bv, ok := n.syncs[s4B].Canonical(s4A, 100); ok {
				v = name(bv)
			}
			if v != lastView {
				msg := fmt.Sprintf("slot %d B's view of A100 %s→%s, root: %s", slot, name2(lastView), name2(v), rootState())
				r.switches = append(r.switches, msg)
				t.Log(msg)
				lastView = v
			}
			a := "-"
			if x.head(s4A) >= 100 {
				a = name(x.at(s4A, 100))
			}
			if a != lastA {
				msg := fmt.Sprintf("slot %d A's own A100 %s→%s (B's view %s)", slot, name2(lastA), a, name2(v))
				r.aSwitches = append(r.aSwitches, msg)
				t.Log(msg)
				lastA = a
			}
			r.views = append(r.views, v)
		}
		for _, m := range A.nodes {
			if m.online && r.oldA100 != "" && A.head(m).Header.Height >= 100 {
				if id := s55At(t, A, m, 100); id != r.oldA100 {
					r.yMax = max(r.yMax, count(m, mustHead(t, A, m)))
				}
			}
		}
		if len(r.staleB) < 4 && (slot%10 == 0 || slot == cs.top) {
			if d := s510StaleB(x, r); d != "" && (len(r.staleB) == 0 || !strings.HasSuffix(r.staleB[len(r.staleB)-1], d)) {
				r.staleB = append(r.staleB, fmt.Sprintf("slot %d: %s", slot, d))
				t.Log("STALE-B ", r.staleB[len(r.staleB)-1])
			}
		}
		if slot == cs.crashAt-1 {
			r.xSigners = count(A.nodes[p100], mustHead(t, A, A.nodes[p100]))
		}
		if slot >= 168 && r.oldC167 != "" {
			for _, m := range C.nodes {
				if l := m.bvoter.Lock(); m.online && l.Target.Height == 167 && core.ID(string(l.Target.ID)) == r.oldC167 {
					r.lockedOld167 = true
				}
			}
		}
		if r.firstConflict == 0 && slot > 130 && x.head(s4B) >= 130 {
			for h := uint64(130); h <= x.head(s4B); h++ {
				ref := refOf(B.block(B.online(), x.at(s4B, h)), shardcap.Left)
				if x.head(s4A) >= h-30 && ref != x.at(s4A, h-30) {
					r.firstConflict = h
					break
				}
			}
		}
		for s := range 4 {
			if h := x.head(s); h != last[s] {
				last[s], r.stall[s] = h, slot
			}
		}
		if slot%10 == 0 || slot == cs.restoreAt+1 {
			v, _ := n.syncs[s4C].Head(s4B)
			w, _ := n.syncs[s4B].Head(s4A)
			x.log(fmt.Sprintf("C sees B %d, B sees A %d | root locks %s | lockHeld %d", v.Height, w.Height, x.rootLocks(), len(C.lockHeld)))
		}
	}
	r.finalOld167 = r.oldC167 != "" && x.final[s4C][167] == r.oldC167
	r.ySigners = count(A.online(), mustHead(t, A, A.online()))
	r.lockHeld = len(C.lockHeld)
	for s := range 3 {
		if r.stall[s] < cs.top-5 && (r.firstStall == 0 || r.stall[s] < r.firstStall) {
			r.firstStall = r.stall[s]
		}
	}
	if r.stall[s4A] < cs.top-5 && (r.firstStall == 0 || r.stall[s4A] < r.firstStall) {
		r.firstStall = r.stall[s4A]
	}
	return r
}

// s510StaleB: "" while C's view of B is on B's canonical chain; otherwise
// the view head, its references to A and C, and which members still store
// the view block and the A block it references.
func s510StaleB(x *s54cNet, r *s510Result) string {
	n := x.n
	A, B := n.shards[s4A], n.shards[s4B]
	v, e := n.syncs[s4C].Head(s4B)
	if e != nil || v.Height == 0 || v.Height > x.head(s4B) || x.at(s4B, v.Height) == v.ID {
		return ""
	}
	holders := func(c *cluster, id core.ID) (out []int) {
		for _, m := range c.nodes {
			if !m.online {
				continue
			}
			if _, e := m.store.Block(n.ctx, id); e == nil {
				out = append(out, m.index)
			}
		}
		return out
	}
	hb := holders(B, v.ID)
	out := fmt.Sprintf("C sees B%d %x (B canonical %x), stored on B members %v", v.Height, []byte(v.ID)[:4], []byte(x.at(s4B, v.Height))[:4], hb)
	if len(hb) == 0 {
		return out + "; no B member stores it (rebuilt away)"
	}
	b := B.block(B.nodes[hb[0]], v.ID)
	short := func(id core.ID) []byte { return []byte(id)[:min(4, len(id))] }
	ra := refOf(b, shardcap.Left)
	side := "?"
	if ra != "" {
		for _, m := range A.nodes {
			if !m.online {
				continue
			}
			if ab, e := m.store.Block(n.ctx, ra); e == nil {
				av, _ := composed.Unwrap(ab)
				on := x.head(s4A) >= av.Header.Height && x.at(s4A, av.Header.Height) == ra
				side = fmt.Sprintf("A%d on A's canonical %v", av.Header.Height, on)
				break
			}
		}
	}
	_ = r
	return out + fmt.Sprintf("; refs A %x (%s, stored on A members %v), C %x", short(ra), side, holders(A, ra), short(refOf(b, shardcap.Parent)))
}

func name2(v string) string { return cmpOr(v, "-") }

func cmpOr(a, b string) string {
	if a == "" {
		return b
	}
	return a
}

// s510Verdict: safety always (no conflicting finality, no rolled-back
// finality, root lock never cleared across restart, VerifyAll); the common
// final history and the agreement of A's own choice with B's view when the
// run recovered; otherwise the first stalled slot and its dependency.
func s510Verdict(t *testing.T, cs s510Case, r *s510Result) (recovered bool) {
	x, n := r.x, r.x.n
	B, C := n.shards[s4B], n.shards[s4C]
	if x.conflict != "" {
		t.Errorf("CONFLICTING FINALITY: %s", x.conflict)
	}
	got, _ := n.served[s4A].snapshot()
	for s := range got {
		if s != s4B {
			t.Errorf("A requested shard %d", s)
		}
	}
	bv, _ := n.syncs[s4B].Canonical(s4A, 100)
	agree := x.head(s4A) >= 100 && bv == x.at(s4A, 100)
	recovered = x.head(s4A) >= cs.top-5 && x.head(s4B) >= cs.top-5 && x.head(s4C) >= cs.top-5
	t.Logf("RESULT descent=%q order=%s: recovered %v | A and B's view agree on A100 %v (A %s, B sees %s) | X signers %d, Y signers %d | old C167 locked %v final %v | root lockHeld %d | first stall slot %d",
		cs.descent, cs.order, recovered, agree, name3(r, x.at(s4A, 100)), name3(r, bv), r.xSigners, r.ySigners, r.lockedOld167, r.finalOld167, r.lockHeld, r.firstStall)
	t.Logf("RESULT B view switches %v | A switches %v", r.switches, r.aSwitches)
	t.Logf("RESULT FinalForkDepth %d | Y max signers while Y %d (double majority formed: %v) | C's view of B off B's canonical: %v", cs.depth, r.yMax, r.yMax >= s54cNeed, r.staleB)
	t.Logf("RESULT finals A %d B %d C %d | heads A %d B %d C %d | B alerts %v | C alerts %v | rollback conflicts B %d C %d | alarms %v",
		x.low(s4A), x.low(s4B), x.low(s4C), x.head(s4A), x.head(s4B), x.head(s4C),
		alertKinds(n.syncs[s4B].Conflicts()), alertKinds(n.syncs[s4C].Conflicts()), len(B.conflicts), len(C.conflicts), x.alarms)
	for s, c := range n.shards {
		if len(c.depthRejects) > 0 {
			t.Logf("RESULT shard %d refused side branches for fork depth (>64): %v", s, c.depthRejects)
		}
	}
	for i, e := range C.lockHeld {
		t.Logf("RESULT C m%d lock held: %v", i, e)
		break
	}
	if !recovered {
		s54cStall(t, r.s54cResult)
	} else if !agree {
		t.Error("recovered but A's own choice and B's view of A differ")
	}
	s54cRestart(t, r.s54cResult)
	if recovered {
		for _, s := range []int{s4A, s4B, s4C} {
			n.sameViewsOffline(s)
			n.replay(s, x.head(s))
		}
		// The common history is final on every shard above the fork.
		for _, s := range []int{s4A, s4B, s4C} {
			if x.low(s) < 160 {
				t.Errorf("shard %d final only to %d", s, x.low(s))
			}
		}
	}
	return recovered
}

func name3(r *s510Result, id core.ID) string {
	switch id {
	case "":
		return "-"
	case r.oldA100:
		return "X"
	}
	return "Y"
}

func s510Run(t *testing.T, cs s510Case) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	r := runS510(t, cs)
	s510Verdict(t, cs, r)
	_ = strings.Join
}

// The matrix. Parent states are reached by the restore slot: B's view can
// switch before C160 exists (unlocked), while the root holds a lock on its
// dependent blocks (locked, not final), or after the root finalized them.
// Each test records; only safety is asserted (see the report).
// TestS510Depth: the YX group with S5.7 FinalForkDepth 256 against the
// default 64 window (finality and floor protection kept; capacity limits
// unchanged), separating storage refusal from a choice stall.
func TestS510Depth(t *testing.T) {
	for _, d := range []string{"majority", "final", ""} {
		for _, depth := range []int{0, 256} {
			for _, c := range []struct {
				name string
				cs   s510Case
			}{
				{"YX-unlocked", s510Case{order: "YX", crashAt: 121, restoreAt: 140, top: 260}},
				{"YX-locked", s510Case{order: "YX", crashAt: 121, restoreAt: 172, top: 290}},
				{"YX-final", s510Case{order: "YX", crashAt: 121, restoreAt: 220, top: 320}},
			} {
				cs := c.cs
				cs.descent, cs.depth = d, depth
				t.Run(fmt.Sprintf("%s/d%d/%s", cmpOr(d, "s56"), depth, c.name), func(t *testing.T) { s510Run(t, cs) })
			}
		}
	}
}

func TestS510(t *testing.T) {
	for _, d := range []string{"", "majority", "final"} {
		for _, c := range []struct {
			name string
			cs   s510Case
		}{
			{"XY-unlocked", s510Case{order: "XY", crashAt: 121, restoreAt: 140, top: 260}},
			{"XY-locked", s510Case{order: "XY", crashAt: 121, restoreAt: 195, top: 290}},
			{"XY-final", s510Case{order: "XY", crashAt: 181, restoreAt: 240, top: 330}},
			{"YX-keep", s510Case{order: "YX", crashAt: 121, restoreAt: 140, top: 260, keep: true}},
			{"YX-unlocked", s510Case{order: "YX", crashAt: 121, restoreAt: 140, top: 260}},
			{"YX-locked", s510Case{order: "YX", crashAt: 121, restoreAt: 172, top: 290}},
			{"YX-final", s510Case{order: "YX", crashAt: 121, restoreAt: 220, top: 320}},
		} {
			cs := c.cs
			cs.descent = d
			t.Run(fmt.Sprintf("%s/%s", cmpOr(d, "s56"), c.name), func(t *testing.T) { s510Run(t, cs) })
		}
	}
}
