package poa

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5.4 combined retest (isolated, not the default protocol): 93a3b98's
// A→B→C cascade under S5.5 upward signed support (Sealer SupportMajority
// 4/7, per-epoch counting), S5.6 neighbor choice (direct signer majority,
// local references, finalized parent anchors) and S5.9 direct-parent
// finality declarations (4/7 same-epoch signed claims). No recursive proof:
// A's tracker confirms B's anchors from B's declarations only, and A's
// neighbor server serves only B (every request is logged). Four shards of 7
// members, K = 30: root C = 0 (BS2P 5/7, child support 4), middle B = 1,
// leaf A = 3, idle D = 2; deterministic placeholders, no timeout
// certificates. Nothing clears a lock, deletes a lock target, treats a lock
// as finality or relaxes VerifyAll.

const s54cNeed = 4

type s54cNet struct {
	t     *testing.T
	n     *neighborNet
	tr    map[*clusterNode]*SupportFinality
	final map[int]map[uint64]core.ID
	// alarms are SupportFinality isolation alarms by shard (recorded, the
	// tracker stops advancing).
	alarms map[int][]string
	// conflict is the first slot two blocks were final at one height.
	conflict string
	slot     uint64
	// firstStall is the first slot from which some shard's head stops for
	// good (filled at the end).
	locks map[uint64][]string
}

func newS54cNet(t *testing.T, mods ...func(*neighborSpec)) *s54cNet {
	spec := neighborSpec{s5x: true, bs2p: true, placeholders: true, claims: true, s56: true, signGate: s54cNeed,
		k: 30, shards: 4, members: 7, childMajority: s54cNeed,
		balances: []uint64{0, 7, 0, 100},
		fees: []account.FeeTable{
			{{Transfer: 1, CrossTransfer: 1}, {From: 150, Transfer: 2, CrossTransfer: 2}},
			{{Transfer: 3, CrossTransfer: 3}, {From: 131, Transfer: 4, CrossTransfer: 4}},
			{{Transfer: 1, CrossTransfer: 1}},
			{{Transfer: 2, CrossTransfer: 2}},
		}}
	for _, m := range mods {
		m(&spec)
	}
	n := newNeighborNetWith(t, spec)
	for _, c := range n.shards {
		c.conflicts = map[int]error{}
	}
	n.shards[s4C].headLag = true
	x := &s54cNet{t: t, n: n, tr: map[*clusterNode]*SupportFinality{}, final: map[int]map[uint64]core.ID{}, alarms: map[int][]string{}, locks: map[uint64][]string{}}
	for s := range 4 {
		x.final[s] = map[uint64]core.ID{}
	}
	return x
}

func (x *s54cNet) note(s int, h uint64, id core.ID) bool {
	if h == 0 {
		return false
	}
	if prior, ok := x.final[s][h]; ok {
		if prior != id && x.conflict == "" {
			x.conflict = fmt.Sprintf("slot %d shard %d height %d", x.slot, s, h)
		}
		return true
	}
	x.final[s][h] = id
	return false
}

func (x *s54cNet) step() {
	x.t.Helper()
	x.slot++
	x.n.step()
	ctx := x.n.ctx
	for _, s := range []int{s4B, s4D, s4A} {
		c := x.n.shards[s]
		for _, m := range c.nodes {
			if !m.online {
				continue
			}
			tr := x.tr[m]
			if tr == nil || tr.d.Ledger != m.store {
				var e error
				if tr, e = NewSupportFinality(SupportFinalityConfig{Majority: s54cNeed, Parent: s9Parent[s], Declarations: s54cNeed},
					SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: x.n.syncs[s]}); e != nil {
					x.t.Fatal(e)
				}
				x.tr[m] = tr
			}
			if _, e := tr.Check(ctx); e != nil {
				x.t.Fatalf("slot %d shard %d m%d: %v", x.slot, s, m.index, e)
			}
			if tr.Conflict != nil && len(x.alarms[s]) < 8 && !slices.Contains(x.alarms[s], tr.Conflict.Error()) {
				x.alarms[s] = append(x.alarms[s], fmt.Sprintf("slot %d m%d: %v", x.slot, m.index, tr.Conflict))
			}
			h, id := tr.Final()
			for cur, hh := id, h; hh > 0; hh-- {
				if x.note(s, hh, cur) {
					break
				}
				cur = core.ID(string(c.block(m, cur).Header.Parent))
			}
		}
	}
	C := x.n.shards[s4C]
	for _, m := range C.nodes {
		if !m.online {
			continue
		}
		f, e := C.finality(C.head(m))
		if e != nil {
			x.t.Fatal(e)
		}
		for cur, h := core.ID(string(f.Finalized.ID)), f.Finalized.Height; h > 0; h-- {
			if x.note(s4C, h, cur) {
				break
			}
			cur = core.ID(string(C.block(m, cur).Header.Parent))
		}
	}
}

func (x *s54cNet) low(s int) uint64 {
	if s == s4C {
		return x.n.finalized(s4C)
	}
	lo, any := ^uint64(0), false
	for _, m := range x.n.shards[s].nodes {
		if tr := x.tr[m]; m.online && tr != nil {
			h, _ := tr.Final()
			lo, any = min(lo, h), true
		}
	}
	if !any {
		return 0
	}
	return lo
}

func (x *s54cNet) head(s int) uint64 {
	c := x.n.shards[s]
	return c.head(c.online()).Header.Height
}

func (x *s54cNet) at(s int, h uint64) core.ID {
	c := x.n.shards[s]
	return s55At(x.t, c, c.online(), h)
}

func (x *s54cNet) rootLocks() string {
	var out []string
	for _, m := range x.n.shards[s4C].nodes {
		if m.online {
			l := m.bvoter.Lock()
			out = append(out, fmt.Sprintf("m%d:T%d/P%d", m.index, l.Target.Height, l.PreparedTarget.Height))
		}
	}
	return strings.Join(out, " ")
}

func (x *s54cNet) log(extra string) {
	x.t.Logf("slot %3d heads A %3d B %3d C %3d | final A %3d B %3d C %3d | refused B %d | %s", x.slot,
		x.head(s4A), x.head(s4B), x.head(s4C), x.low(s4A), x.low(s4B), x.low(s4C), refused(x.n.shards[s4B]), extra)
}

// s54cCase drives one partition of A. g1 builds X from A100 (with x1, x2)
// and is what B reads from fromAt; the others build Y from the placeholder
// A100′. At crashAt every g1 member crashes and A is unavailable to B; the
// members in rejoin restart into the majority at crashAt+3; B reads A's
// majority from restoreAt; the rest of g1 rejoins at restoreAt+4.
type s54cCase struct {
	g1        []int
	rejoin    []int
	crashAt   uint64
	restoreAt uint64
	top       uint64
}

type s54cResult struct {
	x                         *s54cNet
	oldA100, oldB130, oldC160 core.ID
	oldC167                   core.ID
	lockedOld167, finalOld167 bool
	b129, c159                core.ID
	xSigners, ySigners        int
	firstConflict             uint64
	x1, x2, y                 core.Transaction
	stall                     map[int]uint64
}

func runS54c(t *testing.T, cs s54cCase, mods ...func(*neighborSpec)) *s54cResult {
	x := newS54cNet(t, mods...)
	n := x.n
	alice := n.user.addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	p100 := Proposer(100, 0, len(A.nodes))
	if !slices.Contains(cs.g1, p100) {
		t.Fatalf("A100's proposer m%d not in g1 %v", p100, cs.g1)
	}
	r := &s54cResult{x: x, stall: map[int]uint64{}}
	last := map[int]uint64{}
	// Signers above the fork on each branch of A.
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
	for x.slot < cs.top {
		slot := x.slot + 1
		switch slot {
		case 100:
			for _, i := range cs.g1 {
				A.nodes[i].group = 1
			}
			n.from[s4A].Store(int32(p100))
			r.x1 = n.submit(s4A, xfer(s4A, s4B, 1, 30, 2, alice))
			r.x2 = n.submit(s4A, xfer(s4A, s4C, 2, 40, 2, alice))
		case 130:
			r.y = n.submit(s4B, xfer(s4B, s4C, 1, 25, 3, alice))
		case cs.crashAt:
			for _, i := range cs.g1 {
				A.crash(A.nodes[i])
			}
			n.down[s4A].Store(true)
		case cs.crashAt + 3:
			for _, i := range cs.rejoin {
				A.nodes[i].group = 0
				A.start(A.nodes[i])
			}
		case cs.restoreAt:
			n.from[s4A].Store(0)
			n.down[s4A].Store(false)
		case cs.restoreAt + 4:
			for _, i := range cs.g1 {
				if m := A.nodes[i]; !m.online {
					m.group = 0
					A.start(m)
				}
			}
		}
		x.step()
		switch slot {
		case 100:
			A.pool = nil // x1, x2 only reach g1
			r.oldA100 = mustHead(t, A, A.nodes[p100])
			if b := A.block(A.nodes[p100], r.oldA100); b.Header.Height != 100 || len(b.Transactions) == 0 {
				t.Fatalf("A100 by m%d not built with the transfers", p100)
			}
		case 161:
			r.b129, r.c159 = x.at(s4B, 129), x.at(s4C, 159)
			r.oldB130, r.oldC160 = x.at(s4B, 130), x.at(s4C, 160)
		case 168:
			r.oldC167 = x.at(s4C, 167)
		}
		// First B block whose A reference is not on A's canonical chain.
		if r.firstConflict == 0 && slot > 130 && x.head(s4B) >= 130 {
			for h := uint64(130); h <= x.head(s4B); h++ {
				ref := refOf(B.block(B.online(), x.at(s4B, h)), shardcap.Left)
				if x.head(s4A) >= h-30 && ref != x.at(s4A, h-30) {
					r.firstConflict = h
					break
				}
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
		for s := range 4 {
			if h := x.head(s); h != last[s] {
				last[s], r.stall[s] = h, slot
			}
		}
		if slot%10 == 0 || slot == cs.restoreAt+1 {
			v, _ := n.syncs[s4C].Head(s4B)
			w, _ := n.syncs[s4B].Head(s4A)
			x.log(fmt.Sprintf("C sees B %d, B sees A %d | root locks %s", v.Height, w.Height, x.rootLocks()))
		}
	}
	r.finalOld167 = r.oldC167 != "" && x.final[s4C][167] == r.oldC167
	r.ySigners = count(A.online(), mustHead(t, A, A.online()))
	return r
}

// TestS54cUnsupportedOldA100: only A100's proposer builds X (support 1 < 4),
// B reads it until 170. Expected under the combination: B never signs on X
// (placeholders or waiting), C's finality never depends on X, everybody
// ends on the new history, finalized and replayable.
func TestS54cUnsupportedOldA100(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	p := Proposer(100, 0, 7)
	r := runS54c(t, s54cCase{g1: []int{p}, crashAt: 140, restoreAt: 170, top: 260})
	s54cVerdict(t, r, 260, false)
}

// TestS54cDoubleMajoritySwitch: X is signed by a 4/7 majority (A100's
// proposer and the next three) from 100 to 120; at 121 all four crash and
// A is unavailable to B; three of them rejoin Y at 124 (Y then carries
// 3 + 3 = 6 signers: both branches had a majority, X first). B reads A's
// majority from 195. The root holds C167 (locked, referencing B137 on X)
// while B's view switches; the record says whether it was finalized.
func TestS54cDoubleMajoritySwitch(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	p := Proposer(100, 0, 7)
	g1 := []int{p, (p + 1) % 7, (p + 2) % 7, (p + 3) % 7}
	r := runS54c(t, s54cCase{g1: g1, rejoin: g1[1:], crashAt: 121, restoreAt: 195, top: 290})
	s54cVerdict(t, r, 290, true)
	// The gap (asserted so that a fix flips it): B keeps X, signed by a
	// majority first (S5.6 order-independent double majority), while A
	// itself continues on Y. B's view of A ends at X's tip, A refuses B's
	// blocks that reference X, and the three stall; nothing unsafe is
	// finalized and the root keeps (never clears) its lock on the old C167.
	x, n := r.x, r.x.n
	if r.xSigners < s54cNeed || r.ySigners < s54cNeed {
		t.Errorf("signers X %d Y %d: not a double majority", r.xSigners, r.ySigners)
	}
	if !r.lockedOld167 || r.finalOld167 {
		t.Errorf("old C167 locked %v finalized %v", r.lockedOld167, r.finalOld167)
	}
	if ks := alertKinds(n.syncs[s4B].Conflicts()); !slices.Contains(ks, "double-majority") {
		t.Errorf("B alerts %v", ks)
	}
	if bv, _ := n.syncs[s4B].Head(s4A); x.head(s4B) != bv.Height+30 {
		t.Errorf("B at %d, its view of A ends at %d", x.head(s4B), bv.Height)
	}
	t.Logf("first conflicting slot %d: B%d references X's A%d while A's canonical chain is Y (A100 placeholder); X signers %d, Y signers %d",
		r.firstConflict, r.firstConflict, r.firstConflict-30, r.xSigners, r.ySigners)
}

// s54cVerdict reports and checks the end state: safety always; new-history
// finality, restart and replay where the run recovered; otherwise the first
// stalled slot and the dependency that blocks it.
func s54cVerdict(t *testing.T, r *s54cResult, top uint64, expectStall bool) {
	x, n := r.x, r.x.n
	B, C := n.shards[s4B], n.shards[s4C]
	if x.conflict != "" {
		t.Errorf("CONFLICTING FINALITY: %s", x.conflict)
	}
	a100, b130, c160 := x.at(s4A, 100), x.at(s4B, 130), x.at(s4C, 160)
	newA := a100 != r.oldA100
	newB := x.head(s4B) >= 130 && b130 != r.oldB130
	newC := x.head(s4C) >= 160 && c160 != r.oldC160
	finalOld := map[string]bool{
		"A100": x.final[s4A][100] == r.oldA100,
		"B130": r.oldB130 != "" && x.final[s4B][130] == r.oldB130,
		"C160": r.oldC160 != "" && x.final[s4C][160] == r.oldC160,
	}
	finalNew := map[string]bool{
		"A100′": newA && x.final[s4A][100] == a100,
		"B130′": newB && x.final[s4B][130] == b130,
		"C160′": newC && x.final[s4C][160] == c160,
	}
	t.Logf("END heads A %d B %d C %d | final A %d B %d C %d | A100 replaced %v (Y signers %d), B130 rebuilt %v, C160 rebuilt %v",
		x.head(s4A), x.head(s4B), x.head(s4C), x.low(s4A), x.low(s4B), x.low(s4C), newA, r.ySigners, newB, newC)
	t.Logf("END old blocks final %v | rebuilt blocks final %v | old C167 locked %v finalized %v | root locks %s",
		finalOld, finalNew, r.lockedOld167, r.finalOld167, x.rootLocks())
	t.Logf("END alarms %v | rollback conflicts B %d C %d | B dependency alerts %v | C dependency alerts %v | last head change A@%d B@%d C@%d",
		x.alarms, len(B.conflicts), len(C.conflicts), alertKinds(n.syncs[s4B].Conflicts()), alertKinds(n.syncs[s4C].Conflicts()),
		r.stall[s4A], r.stall[s4B], r.stall[s4C])
	// A never asks C (no recursion, no grandparent access).
	got, _ := n.served[s4A].snapshot()
	for s := range got {
		if s != s4B {
			t.Errorf("A requested shard %d", s)
		}
	}
	for name, v := range finalOld {
		if v {
			t.Errorf("old %s finalized", name)
		}
	}
	recovered := x.head(s4A) >= top-5 && x.head(s4B) >= top-5 && x.head(s4C) >= top-5
	if !recovered {
		s54cStall(t, r)
		if !expectStall {
			t.Errorf("no recovery: heads A %d B %d C %d at %d", x.head(s4A), x.head(s4B), x.head(s4C), top)
		}
		s54cRestart(t, r)
		return
	}
	if expectStall {
		t.Error("recovered: the double-majority gap is fixed, update this test")
	}
	for name, v := range finalNew {
		if !v {
			t.Errorf("%s not final", name)
		}
	}
	for _, tx := range []struct {
		s  int
		tx core.Transaction
	}{{s4A, r.x1}, {s4A, r.x2}, {s4B, r.y}} {
		if h := n.includedAt(tx.s, tx.tx, x.head(tx.s)); h != 0 {
			t.Errorf("replaced transaction on shard %d at %d", tx.s, h)
		}
	}
	tip := func(s int) core.ID { return x.at(s, x.head(s)) }
	for s, want := range map[int]uint64{s4A: 100, s4B: 7, s4C: 0, s4D: 0} {
		if a := n.account(s, tip(s), n.user.addr); a.Balance != want {
			t.Errorf("Alice on %d: %+v, want %d", s, a, want)
		}
		if f := n.supply(s, tip(s)); f != (account.Supply{}) {
			t.Errorf("shard %d supply %+v", s, f)
		}
	}
	s54cRestart(t, r)
	for _, s := range []int{s4A, s4B, s4C} {
		n.sameViewsOffline(s)
		n.replay(s, x.head(s))
	}
}

// s54cRestart restarts one member per shard: head, finality floor and lock
// are kept, and every ledger re-derives its canonical chain.
func s54cRestart(t *testing.T, r *s54cResult) {
	n := r.x.n
	for _, s := range []int{s4A, s4B, s4C} {
		c := n.shards[s]
		m := c.nodes[5]
		head := c.head(m).ID()
		floor, _ := m.store.FinalityFloor(n.ctx)
		var lock blockLock
		if s == s4C {
			lock = m.bvoter.Lock()
		}
		c.crash(m)
		c.start(m)
		again, _ := m.store.FinalityFloor(n.ctx)
		if c.head(m).ID() != head || again != floor {
			t.Errorf("shard %d m5 restart changed head or floor", s)
		}
		if s == s4C && string(m.bvoter.Lock().Target.ID) != string(lock.Target.ID) {
			t.Error("root lock changed across a restart")
		}
		if e := m.store.VerifyAll(n.ctx); e != nil {
			t.Errorf("shard %d VerifyAll: %v", s, e)
		}
		t.Logf("shard %d m5: head %d, floor kept, VerifyAll ok after restart", s, c.head(m).Header.Height)
	}
}

// s54cStall prints the first conflicting slot and its dependency: for each
// stalled shard the height it cannot build and the reference it needs.
func s54cStall(t *testing.T, r *s54cResult) {
	x, n := r.x, r.x.n
	for _, s := range []int{s4A, s4B, s4C} {
		h := x.head(s) + 1
		var need []string
		for _, o := range treeNeighbors(s, 4) {
			if h <= 30 {
				continue
			}
			view, _ := n.syncs[s].Head(uint32(o))
			have := "missing: the neighbor's canonical head is lower"
			if x.head(o) >= h-30 {
				have = fmt.Sprintf("canonical %x", []byte(x.at(o, h-30))[:4])
			}
			need = append(need, fmt.Sprintf("shard %d@%d (%s; %d's view of it ends at %d)", o, h-30, have, s, view.Height))
		}
		t.Logf("STALL shard %d head %d since slot %d; next height %d needs %s", s, x.head(s), r.stall[s], h, strings.Join(need, ", "))
	}
	if C := n.shards[s4C]; len(C.conflicts) > 0 {
		for i, e := range C.conflicts {
			t.Logf("STALL C m%d rollback refused: %v", i, e)
			break
		}
	}
	_ = composed.IsPlaceholder
	_ = shardcap.Left
}
