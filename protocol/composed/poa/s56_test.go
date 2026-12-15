package poa

import (
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

// S5.6 under the S5x combination (isolated, not the default protocol),
// Rock's simplified direction: every Sync chooses a neighbor's branch by
// that neighbor's own signer majority above the fork (the first branch to
// carry it wins) and by local references, never by a third shard.
//
// Four shards as in s54x: root C = 0 (BS2P), middle B = 1, leaf A = 3,
// idle D = 2; deterministic placeholders, no timeout certificates.

type s56Run struct {
	n *neighborNet
	// finalC[h] is the block the root ever finalized at h.
	finalC map[uint64]core.ID
	// views[slot] is C's view of B after the slot.
	views                map[uint64]shardcap.NeighborHeader
	oldB130, oldC160     core.ID
	b129, c159           core.ID
	switchedAt, rolledAt uint64 // C's view left the old B130; C's 160 replaced
	finalAtSwitch        uint64
	lockOffChainAt       uint64 // first slot a root member's lock target left C's chain
}

func newS56Net(t *testing.T) *neighborNet {
	return newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, s56: true, k: 30, shards: 4,
		balances: []uint64{0, 7, 0, 100},
		fees: []account.FeeTable{
			{{Transfer: 1, CrossTransfer: 1}, {From: 150, Transfer: 2, CrossTransfer: 2}},
			{{Transfer: 3, CrossTransfer: 3}, {From: 131, Transfer: 4, CrossTransfer: 4}},
			{{Transfer: 1, CrossTransfer: 1}},
			{{Transfer: 2, CrossTransfer: 2}},
		}})
}

// runS56 steps n to top, calling before/after around each slot, and
// records C's view of B, the root's finality and lock targets.
func newS56Run(n *neighborNet) *s56Run {
	return &s56Run{n: n, finalC: map[uint64]core.ID{}, views: map[uint64]shardcap.NeighborHeader{}}
}

// run steps to top; oldB130 may be preset by the callbacks (the block C
// referenced, when C reads B from a single member).
func (r *s56Run) run(t *testing.T, top uint64, before, after func(slot uint64)) *s56Run {
	n := r.n
	B, C := n.shards[s4B], n.shards[s4C]
	C.conflicts = map[int]error{}
	C.headLag = true
	for slot := uint64(1); slot <= top; slot++ {
		if before != nil {
			before(slot)
		}
		n.step()
		if after != nil {
			after(slot)
		}
		if slot == 161 {
			r.b129, r.c159 = n.atHeight(s4B, 129), n.atHeight(s4C, 159)
			if r.oldB130 == "" {
				r.oldB130 = n.atHeight(s4B, 130)
			}
			r.oldC160 = n.atHeight(s4C, 160)
		}
		f, e := C.finality(C.head(C.nodes[0]))
		if e != nil {
			t.Fatal(e)
		}
		if f.Finalized.Height > 0 {
			if prior, ok := r.finalC[f.Finalized.Height]; ok && prior != core.ID(string(f.Finalized.ID)) {
				t.Fatalf("slot %d: root finalized two blocks at %d", slot, f.Finalized.Height)
			}
			r.finalC[f.Finalized.Height] = core.ID(string(f.Finalized.ID))
		}
		v, _ := n.syncs[s4C].Head(s4B)
		r.views[slot] = v
		if slot > 161 && r.switchedAt == 0 {
			if a, ok := ancestorHeader(n, v, 130); !ok || a != r.oldB130 {
				r.switchedAt, r.finalAtSwitch = slot, maxFinal(r.finalC)
			}
		}
		if slot > 161 && r.rolledAt == 0 && C.head(C.nodes[0]).Header.Height >= 160 && n.atHeight(s4C, 160) != r.oldC160 {
			r.rolledAt = slot
		}
		if r.lockOffChainAt == 0 && r.offChainLocks() > 0 {
			r.lockOffChainAt = slot
		}
		if slot%10 == 0 || (slot >= 168 && slot <= 176) {
			bh := B.head(B.nodes[0])
			t.Logf("slot %3d heads A %3d B %3d C %3d | final C %3d | C's view of B %3d %x (B's head %3d %x) | lower %d alerts C:%v B:%v | rollback conflicts %d",
				slot, n.shards[s4A].head(n.shards[s4A].nodes[0]).Header.Height, bh.Header.Height, C.head(C.nodes[0]).Header.Height, maxFinal(r.finalC),
				v.Height, []byte(v.ID)[:4], bh.Header.Height, []byte(bh.ID())[:4], n.syncs[s4C].Stats().Lower,
				alertKinds(n.syncs[s4C].Conflicts()), alertKinds(n.syncs[s4B].Conflicts()), len(C.conflicts))
		}
	}
	return r
}

// offChainLocks counts online root members whose BS2P lock target is not
// on the root's canonical chain.
func (r *s56Run) offChainLocks() int {
	n, C := r.n, r.n.shards[s4C]
	head := C.head(C.nodes[0]).Header.Height
	k := 0
	for _, m := range C.nodes {
		if !m.online {
			continue
		}
		l := m.bvoter.Lock()
		if l.Target.Height == 0 {
			continue
		}
		if l.Target.Height > head || n.atHeight(s4C, l.Target.Height) != core.ID(string(l.Target.ID)) {
			k++
		}
	}
	return k
}

func alertKinds(cs []neighbor.DependencyConflict) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Kind)
	}
	return out
}

// ancestorHeader is the ancestor at h of C's verified view header v of B.
func ancestorHeader(n *neighborNet, v shardcap.NeighborHeader, h uint64) (core.ID, bool) {
	for v.Height > h {
		p, e := n.syncs[s4C].Header(n.ctx, s4B, v.Parent)
		if e != nil {
			return "", false
		}
		v = p
	}
	return v.ID, v.Height == h
}

// refsConsistent checks every reference of shard s's canonical chain up to
// top against the referenced shard's canonical chain (双向引用: both
// directions are checked when called for both shards).
func (n *neighborNet) refsConsistent(s int, top uint64) {
	n.t.Helper()
	l := n.layouts[s]
	for h := uint64(1); h <= top; h++ {
		b := n.shards[s].block(n.shards[s].nodes[0], n.atHeight(s, h))
		slot, e := l.Slot(h)
		if e != nil {
			n.t.Fatal(e)
		}
		for d, link := range b.Header.Links {
			if link == nil || len(link.Ref) == 0 {
				continue
			}
			edge := l.Edge(slot, d)
			if want := n.atHeight(int(edge.Neighbor), edge.Target); core.ID(string(link.Ref)) != want {
				n.t.Fatalf("shard %d@%d references shard %d@%d %x, canonical is %x", s, h, edge.Neighbor, edge.Target, link.Ref[:4], []byte(want)[:4])
			}
		}
	}
}

// sameViewsOffline reopens shard s's neighbor archive without providers and
// checks it selects the same head of every neighbor as the live Sync.
func (n *neighborNet) sameViewsOffline(s int) {
	n.t.Helper()
	want := map[uint32]core.ID{}
	for _, nb := range treeNeighbors(s, len(n.shards)) {
		h, e := n.syncs[s].Head(uint32(nb))
		if e != nil {
			n.t.Fatal(e)
		}
		want[uint32(nb)] = h.ID
	}
	if e := n.open_[s].Close(); e != nil {
		n.t.Fatal(e)
	}
	off := n.open(s, false)
	n.syncs[s] = off
	for nb, id := range want {
		if h, e := off.Head(nb); e != nil || h.ID != id {
			n.t.Fatalf("shard %d's view of %d after an offline restart: %d %v", s, nb, h.Height, e)
		}
	}
}

func maxFinal(m map[uint64]core.ID) uint64 {
	var top uint64
	for h := range m {
		top = max(top, h)
	}
	return top
}

// The C167 counterexample, kept for S5.4 (Rock's direction): A100 is
// replaced by partition as in s54x; B, which references A directly, follows
// A's majority branch, returns to 129 and rebuilds (placeholders where its
// members already signed, signed blocks above). The old B branch was signed
// by B's majority first (at lower heights), so the safe choice keeps it and
// the temporary reselection never deletes C's anchored history or lock
// target C167: C's view keeps the old B, C never rolls back, no member's
// lock target leaves C's chain. B alerts that C's finalized C160 references a B130 it no longer has, and
// stops below 160+K instead of building on it. C is B's direct parent:
// once the root's finality covers a block referencing the old branch, that
// reference anchors C's view and C obeys it.
func TestS56C167CounterexampleKeepsLock(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards, 230 slots")
	}
	const top, restoreAt = 230, 170
	n := newS56Net(t)
	alice := n.user.addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	m3 := A.nodes[3]
	var oldA100 core.ID
	r := newS56Run(n)
	r.run(t, top, func(slot uint64) {
		switch slot {
		case 100:
			m3.group = 1
			n.from[s4A].Store(3)
			n.submit(s4A, xfer(s4A, s4B, 1, 30, 2, alice))
		case 140:
			A.crash(m3)
			n.down[s4A].Store(true)
		case restoreAt:
			n.from[s4A].Store(0)
			n.down[s4A].Store(false)
		case restoreAt + 4:
			m3.group = 0
			A.start(m3)
		}
	}, func(slot uint64) {
		if slot == 100 {
			A.pool = nil
			oldA100 = A.block(m3, mustHead(t, A, m3)).ID()
		}
	})
	// B followed A's majority (direct neighbor signatures): back to 129 on
	// the placeholder A100′.
	if n.atHeight(s4B, 129) != r.b129 || n.atHeight(s4B, 130) == r.oldB130 || n.atHeight(s4A, 100) == oldA100 ||
		refOf(B.block(B.nodes[0], n.atHeight(s4B, 130)), shardcap.Left) != n.atHeight(s4A, 100) {
		t.Fatal("B did not return to 129 and rebuild on A100′")
	}
	// C kept the first-signed B history: no switch, no rollback, no lock
	// target removed.
	if r.switchedAt != 0 || r.rolledAt != 0 || len(C.conflicts) != 0 || len(C.lockHeld) != 0 || n.atHeight(s4C, 160) != r.oldC160 {
		t.Fatalf("C left the old B branch at %d / rolled at %d (conflicts %d)", r.switchedAt, r.rolledAt, len(C.conflicts))
	}
	if r.lockOffChainAt != 0 {
		t.Fatalf("a root lock target left C's chain at slot %d", r.lockOffChainAt)
	}
	for h, id := range r.finalC {
		if n.atHeight(s4C, h) != id {
			t.Fatalf("root finalized %d off its chain", h)
		}
	}
	// C is B's direct parent: once its finality covers a block referencing
	// the old B branch, that reference anchors C's view (obedience); the
	// rebuilt branch, not through the anchor, is no candidate at all.
	if cs := n.syncs[s4C].Conflicts(); len(cs) != 0 {
		t.Fatalf("C's alerts %+v", alertKinds(cs))
	}
	fb := C.block(C.nodes[0], r.finalC[maxFinal(r.finalC)])
	anchor := refOf(fb, shardcap.Left)
	if a, ok := ancestorHeader(n, r.views[top], fb.Header.Height-30); !ok || a != anchor || maxFinal(r.finalC) < 160 {
		t.Fatalf("C's view of B does not go through its finalized anchor")
	}
	bs := n.syncs[s4B].Conflicts()
	if len(bs) != 1 || bs[0].Kind != neighbor.FinalizedDroppedRef || bs[0].Header.ID != r.oldC160 || bs[0].Local != n.atHeight(s4B, 130) {
		t.Fatalf("B's alerts %+v", alertKinds(bs))
	}
	bh, ch := B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height
	if bh > 160+30-1 || ch >= top-5 {
		t.Fatalf("heads B %d C %d: the counterexample changed", bh, ch)
	}
	// Restart: C keeps its head and locks; the archive replays to the same
	// views; C's canonical chain re-derives against the history it kept.
	m := C.nodes[1]
	lock, head := m.bvoter.Lock(), C.head(m).ID()
	C.crash(m)
	C.start(m)
	if C.head(m).ID() != head || m.bvoter.Lock().Target.ID == nil || string(m.bvoter.Lock().Target.ID) != string(lock.Target.ID) {
		t.Fatal("C member head or lock changed across a restart")
	}
	if e := m.store.VerifyAll(n.ctx); e != nil {
		t.Fatalf("root ledger re-verification: %v", e)
	}
	if e := B.nodes[1].store.VerifyAll(n.ctx); e != nil {
		t.Fatalf("B ledger re-verification: %v", e)
	}
	n.sameViewsOffline(s4C)
	n.sameViewsOffline(s4B)
	t.Logf("C167 counterexample: C's view of B stays %d (old branch: majority first, then anchored by root final %d → B%d); heads B %d C %d; lock target %d on chain; B alert %s: C%d references %x, B has %x",
		r.views[top].Height, maxFinal(r.finalC), fb.Header.Height-30, bh, ch, lock.Target.Height,
		bs[0].Kind, bs[0].Header.Height, []byte(bs[0].Header.Refs[s4B])[:4], []byte(bs[0].Local)[:4])
}

// The successful case under S5x: B's member that produces B130 is cut off
// from 130 and C reads B from it, so C160 references its minority branch
// (one signer above the fork). At 170 C reads B's majority again: the
// majority branch carries three signers above the fork, so C's view
// follows it and C rolls back to 159, while the root's finality, gated on
// B's signer support, never covered the minority-dependent C160 (the
// non-final zone). C rebuilds and every chain catches up; references,
// restart, VerifyAll and full replay hold.
func TestS56MinorityBranchReplacedUnderS5x(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards, 230 slots")
	}
	const top, restoreAt = 230, 170
	n := newS56Net(t)
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	p := Proposer(130, 0, len(B.nodes))
	bx := B.nodes[p]
	var y core.Transaction
	r := newS56Run(n)
	r.run(t, top, func(slot uint64) {
		switch slot {
		case 130:
			bx.group = 1
			n.from[s4B].Store(int32(p))
			y = n.submit(s4B, xfer(s4B, s4C, 1, 3, 3, n.user.addr))
		case restoreAt:
			n.from[s4B].Store(0)
		case restoreAt + 4:
			bx.group = 0
		case 180:
			C.crash(C.nodes[2])
		case 184:
			C.start(C.nodes[2])
		}
	}, func(slot uint64) {
		if slot == 130 {
			B.pool = nil // y only reaches the cut-off member
			b := B.block(bx, mustHead(t, B, bx))
			if b.Header.Height != 130 || len(b.Transactions) == 0 {
				t.Fatalf("B's member %d did not build B130 with y (%d, %d txs)", p, b.Header.Height, len(b.Transactions))
			}
			r.oldB130 = b.ID()
		}
		if slot == 160 {
			if c := C.head(C.nodes[0]); c.Header.Height != 160 || refOf(c, shardcap.Left) != r.oldB130 {
				t.Fatal("C160 does not reference the minority B130")
			}
		}
	})
	if r.switchedAt == 0 || r.switchedAt > restoreAt+3 {
		t.Fatalf("C's view switched at %d", r.switchedAt)
	}
	if r.finalAtSwitch >= 160 {
		t.Fatalf("root finality %d covered the minority-dependent C160 before the switch", r.finalAtSwitch)
	}
	if len(C.lockHeld) != 0 {
		t.Fatalf("a rollback hit a lock target: %v", C.lockHeld)
	}
	if r.rolledAt == 0 || len(C.conflicts) != 0 || n.atHeight(s4C, 159) != r.c159 || n.atHeight(s4C, 160) == r.oldC160 {
		t.Fatalf("C did not return to 159 and rebuild (rolled %d, conflicts %d)", r.rolledAt, len(C.conflicts))
	}
	if n.atHeight(s4B, 130) == r.oldB130 {
		t.Fatal("the minority B130 is canonical")
	}
	for _, s := range []int{s4A, s4B, s4C, s4D} {
		for _, m := range n.shards[s].nodes {
			if m.online && n.shards[s].head(m).Header.Height != top {
				t.Fatalf("shard %d m%d at %d, want %d", s, m.index, n.shards[s].head(m).Header.Height, top)
			}
		}
		n.refsConsistent(s, top)
	}
	if h := n.includedAt(s4B, y, top); h != 0 {
		t.Logf("y re-included on B's majority chain at %d", h)
	}
	for h, id := range r.finalC {
		if n.atHeight(s4C, h) != id {
			t.Fatalf("root finalized %d off its chain", h)
		}
	}
	if len(n.syncs[s4C].Conflicts()) != 0 || len(n.syncs[s4B].Conflicts()) != 0 {
		t.Fatalf("alerts C %v B %v", alertKinds(n.syncs[s4C].Conflicts()), alertKinds(n.syncs[s4B].Conflicts()))
	}
	t.Logf("minority branch: C's view switched at %d (root final %d), C at 159 from %d; heads %d; root final %d; off-chain locks %d (first at %d)",
		r.switchedAt, r.finalAtSwitch, r.rolledAt, top, maxFinal(r.finalC), r.offChainLocks(), r.lockOffChainAt)
	for _, c := range []*cluster{A, B, C} {
		x := c.nodes[3]
		before := c.head(x).ID()
		c.crash(x)
		c.start(x)
		if c.head(x).ID() != before {
			t.Fatalf("shard %d head moved across a restart", c.shardID())
		}
		if e := x.store.VerifyAll(n.ctx); e != nil {
			t.Fatalf("shard %d ledger re-verification: %v", c.shardID(), e)
		}
	}
	for _, s := range []int{s4C, s4B, s4A} {
		n.sameViewsOffline(s)
		n.replay(s, top)
	}
}
