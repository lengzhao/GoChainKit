package poa

import (
	"errors"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5.4 under the S5x combination (isolated experiment, not the default
// protocol): the root finalizes with block-signature two-phase votes
// (BlockVotes, gated on neighbor signer support), every shard fills missed
// slots with deterministic placeholders (no timeout certificates), and
// non-root shards do not vote: SupportFinality makes a block final once it
// has a signer majority on its own chain and the parent's finalized chain
// anchors it at slot+K.
//
// The chain of the cascade needs a middle shard that both receives its
// parent's anchor and is referenced by a child: four shards, root C = 0,
// middle B = 1 (child of C), leaf A = 3 (child of B), idle leaf D = 2.
//
// Without timeout certificates A100 can only be replaced by a partition:
// A100's member (m3) is cut off from the other three of A from slot 96. It
// builds A100 with x1 (30 to B) and x2 (40 to C, two hops), and B reads A
// from m3; the majority fills slot 100 with the placeholder A100′. B130
// credits x1, forwards x2 and runs y (25 to C), B131 runs z; C160 credits
// y and x2, C161 runs w. m3 crashes at slot 140 (A unavailable to B), the
// majority, now longer, is what B reads from restoreAt on: B returns to 129,
// C to 159, both rebuild.
const (
	s4C = 0
	s4B = 1
	s4D = 2
	s4A = 3
)

type s54xRun struct {
	restoreAt uint64
	// final[s][h] is the block that any member's SupportFinality (A, B) or
	// root header finality (C) ever declared final at h.
	final map[int]map[uint64]core.ID
	// floors are the trackers of every online member of A and B.
	trackers map[*clusterNode]*SupportFinality
}

// Reproduction (restore at slot 170, top 215). What holds: B, the middle
// shard, receives the root's anchor and follows its child: it returns to
// 129, rebuilds on A100′ and its SupportFinality never covers the replaced
// B130 (floor 129, persisted, equal after a restart). The gaps, asserted so
// that a fix flips this test:
//  1. the leaf A never finalizes: B does not vote, its headers carry no
//     finality, so A has no parent anchor;
//  2. B's rebuilt branch keeps the view and is shorter than the abandoned
//     one, so C's neighbor view (score = justified, view, height) keeps the
//     abandoned branch: C does not roll back, and the root's BS2P finality
//     (gated only on B's own signer support) covers the old C160 and more;
//  3. once the rebuilt branch overtakes, C's linked rollback is refused
//     (ErrFinalityConflict) and C stops; B stops at 189 (B190 must reference
//     C160); the root's finalized canonical chain no longer re-derives
//     offline (VerifyAll: ErrDependency on C165).
func TestS54xRollbackUnderS5x(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards, 230 slots")
	}
	s54x(t, 170)
}

func s54x(t *testing.T, restoreAt uint64) {
	const k, top = 30, 215
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, k: k, shards: 4,
		balances: []uint64{0, 7, 0, 100},
		fees: []account.FeeTable{
			{{Transfer: 1, CrossTransfer: 1}, {From: 150, Transfer: 2, CrossTransfer: 2}},
			{{Transfer: 3, CrossTransfer: 3}, {From: 131, Transfer: 4, CrossTransfer: 4}},
			{{Transfer: 1, CrossTransfer: 1}},
			{{Transfer: 2, CrossTransfer: 2}},
		}})
	ctx := n.ctx
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	C.conflicts = map[int]error{}
	parentOf := map[int]uint32{s4A: s4B, s4B: s4C, s4D: s4C}
	run := &s54xRun{restoreAt: restoreAt, final: map[int]map[uint64]core.ID{s4A: {}, s4B: {}, s4C: {}}, trackers: map[*clusterNode]*SupportFinality{}}
	// track runs SupportFinality on every online member of A and B (a new
	// tracker after a restart, on the reopened ledger) and records every
	// final block; a second block at one height is a safety violation.
	track := func(slot uint64) {
		for _, s := range []int{s4A, s4B} {
			for _, m := range n.shards[s].nodes {
				if !m.online {
					continue
				}
				tr := run.trackers[m]
				if tr == nil || tr.d.Ledger != m.store {
					var e error
					if tr, e = NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: parentOf[s]}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: n.syncs[s]}); e != nil {
						t.Fatal(e)
					}
					run.trackers[m] = tr
				}
				if _, e := tr.Check(ctx); e != nil {
					t.Fatalf("slot %d shard %d m%d support finality: %v", slot, s, m.index, e)
				}
				h, id := tr.Final()
				if h == 0 {
					continue
				}
				// Record the whole final chain down to the previous record.
				for cur := id; ; {
					b := n.shards[s].block(m, cur)
					hh := b.Header.Height
					if prior, ok := run.final[s][hh]; ok {
						if prior != cur {
							t.Errorf("slot %d: shard %d CONFLICTING SUPPORT FINALITY at %d (m%d)", slot, s, hh, m.index)
						}
						break
					}
					run.final[s][hh] = cur
					if hh == 0 {
						break
					}
					cur = core.ID(string(b.Header.Parent))
				}
			}
		}
		f, e := C.finality(C.head(C.nodes[0]))
		if e != nil {
			t.Fatal(e)
		}
		if f.Finalized.Height > 0 {
			run.final[s4C][f.Finalized.Height] = core.ID(string(f.Finalized.ID))
		}
	}
	supportFinal := func(s int) uint64 {
		var lo uint64 = ^uint64(0)
		for m, tr := range run.trackers {
			if !m.online || !containsNode(n.shards[s], m) {
				continue
			}
			h, _ := tr.Final()
			lo = min(lo, h)
		}
		return lo
	}
	if p := Proposer(100, 0, len(A.nodes)); p != 3 {
		t.Fatalf("A100 proposer %d", p)
	}
	m3 := A.nodes[3]
	var x1, x2, y, z, w core.Transaction
	var oldA100, oldB130, oldC160 core.ID
	var b129, c159 core.ID
	for slot := uint64(1); slot <= top; slot++ {
		switch slot {
		case 100:
			m3.group = 1 // m3 alone from A100 on; B reads A from m3
			n.from[s4A].Store(3)
			x1 = n.submit(s4A, xfer(s4A, s4B, 1, 30, 2, alice))
			x2 = n.submit(s4A, xfer(s4A, s4C, 2, 40, 2, alice))
		case 130:
			y = n.submit(s4B, xfer(s4B, s4C, 1, 25, 3, alice))
		case 131:
			z = n.submit(s4B, local(s4B, 2, 5, 4, bob))
		case 140:
			A.crash(m3)
			n.down[s4A].Store(true)
		case 161:
			w = n.submit(s4C, local(s4C, 1, 10, 2, bob))
		case restoreAt:
			n.from[s4A].Store(0)
			n.down[s4A].Store(false)
		case restoreAt + 4:
			m3.group = 0
			A.start(m3)
		}
		n.step()
		if slot == 100 {
			A.pool = nil // x1, x2 only ever reach m3
		}
		track(slot)
		switch slot {
		case 100:
			if !m3.online {
				t.Fatal("m3 offline at 100")
			}
			b := A.block(m3, mustHead(t, A, m3))
			if b.Header.Height != 100 || len(b.Transactions) == 0 {
				t.Fatalf("m3 did not build A100 with the transfers (%d)", b.Header.Height)
			}
			oldA100 = b.ID()
		case 102:
			if mid := A.block(A.nodes[0], n.atHeight(s4A, 100)); !composed.IsPlaceholder(mid) {
				t.Fatal("A's majority did not fill slot 100 with a placeholder")
			}
		case 161:
			b129, c159 = n.atHeight(s4B, 129), n.atHeight(s4C, 159)
			oldB130, oldC160 = n.atHeight(s4B, 130), n.atHeight(s4C, 160)
			if refOf(B.block(B.nodes[0], oldB130), shardcap.Left) != oldA100 {
				t.Fatal("B130 does not reference m3's A100")
			}
			for name, at := range map[string]struct {
				s    int
				tx   core.Transaction
				want uint64
			}{"y": {s4B, y, 130}, "z": {s4B, z, 131}, "w": {s4C, w, 161}} {
				if got := n.includedAt(at.s, at.tx, 161); got != at.want {
					t.Fatalf("%s included at %d, want %d", name, got, at.want)
				}
			}
			if a := n.account(s4C, oldC160, alice); a.Balance != 65 {
				t.Fatalf("C160 credit: %+v", a)
			}
		}
		if slot%10 == 0 || slot == restoreAt || slot == restoreAt+1 {
			t.Logf("slot %3d heads A %3d B %3d C %3d | final A %3d B %3d C %3d | A majority %3d", slot,
				A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height,
				supportFinal(s4A), supportFinal(s4B), n.finalized(s4C), A.head(A.nodes[1]).Header.Height)
			if v, e := n.syncs[s4C].Head(s4B); e == nil {
				bh := B.head(B.nodes[0])
				t.Logf("          C's view of B: head %d %x (B's own head %d %x)", v.Height, []byte(v.ID)[:4], bh.Header.Height, []byte(bh.ID())[:4])
			}
		}
	}
	// Findings (see the doc comment of TestS54xRollbackUnderS5x).
	a100, b130 := n.atHeight(s4A, 100), n.atHeight(s4B, 130)
	if a100 == oldA100 || !composed.IsPlaceholder(A.block(A.nodes[0], a100)) {
		t.Fatal("A's canonical A100 is not the placeholder A100′")
	}
	// 1. B, the middle shard, followed A: back to 129, rebuilt on A100′,
	// and its SupportFinality never covered the replaced B130.
	if n.atHeight(s4B, 129) != b129 || b130 == oldB130 || refOf(B.block(B.nodes[0], b130), shardcap.Left) != a100 {
		t.Fatal("B did not return to 129 and rebuild on A100′")
	}
	if id, ok := run.final[s4B][130]; ok && id == oldB130 {
		t.Fatal("B finalized the replaced B130")
	}
	// 2. Gap: the leaf A, child of a non-voting middle shard, never had
	// finality: B's headers carry no finality, so A has no parent anchor.
	if len(run.final[s4A]) != 0 {
		t.Fatalf("leaf A finalized %d heights: gap fixed, update this test", len(run.final[s4A]))
	}
	// 3. Gap: the rebuilt B branch has the same view and fewer heights than
	// the abandoned one, so C's neighbor view (fork choice by score) kept
	// the abandoned B branch; C did not roll back and the root's BS2P
	// finality covered C160 that references the replaced B130 …
	if id := run.final[s4C][160]; id != "" && id != oldC160 {
		t.Fatal("root finalized a rebuilt C160: gap fixed, update this test")
	}
	if fc := n.finalized(s4C); fc < 160 || n.atHeight(s4C, 160) != oldC160 || n.atHeight(s4C, 159) != c159 {
		t.Fatalf("root finality %d did not cross the old C160", fc)
	}
	// … so once B's rebuilt branch overtakes, C's linked rollback is refused
	// (ErrFinalityConflict) on every member and C stays on the old branch.
	if len(C.conflicts) == 0 {
		t.Fatal("no finality conflict on the root")
	}
	if v, e := n.syncs[s4C].Head(s4B); e != nil || v.ID != B.head(B.nodes[0]).ID() {
		t.Logf("C's view of B %d %x vs B's head %d (%v)", v.Height, []byte(v.ID)[:4], B.head(B.nodes[0]).Header.Height, e)
	}
	// 4. Permanent stall: A follows B's rebuilt branch once it overtakes
	// (A's head reaches the top), but B stops at 160+K−1 = 189 because B190
	// must reference C160 and C's C160 is the old one (its reference is the
	// replaced B130), while C stops where its view of B switched.
	if h := A.head(A.nodes[0]).Header.Height; h != top {
		t.Fatalf("A at %d, want %d", h, top)
	}
	if h := B.head(B.nodes[0]).Header.Height; h != 160+k-1 {
		t.Fatalf("B at %d, want stalled at %d", h, 160+k-1)
	}
	if h := C.head(C.nodes[0]).Header.Height; h >= top-10 {
		t.Fatalf("root at %d: not stalled", h)
	}
	for name, at := range map[string]struct {
		s  int
		tx core.Transaction
	}{"x1": {s4A, x1}, "x2": {s4A, x2}, "y": {s4B, y}, "z": {s4B, z}} {
		if h := n.includedAt(at.s, at.tx, n.shards[at.s].head(n.shards[at.s].nodes[0]).Header.Height); h != 0 {
			t.Fatalf("%s still on the rebuilt chain at %d", name, h)
		}
	}
	if h := n.includedAt(s4C, w, 161); h != 161 {
		t.Fatalf("w on the root at %d (the root kept the old branch)", h)
	}
	fb, fc := supportFinal(s4B), n.finalized(s4C)
	t.Logf("restore@%d end: heads A %d B %d C %d; final A none, B %d (B130 rebuilt, not final), C %d (old C160 final); deepest rollback B %d, C conflicts %d",
		restoreAt, A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height, fb, fc, B.deepest, len(C.conflicts))
	// Finality on disk and across a restart: B's support floor and the
	// root's header finality.
	m := B.nodes[1]
	h, id := run.trackers[m].Final()
	floor, e := m.store.FinalityFloor(ctx)
	if e != nil || floor != id {
		t.Fatalf("B m1 floor %x, tracker %d/%x (%v)", floor, h, id, e)
	}
	B.crash(m)
	B.start(m)
	if again, e := m.store.FinalityFloor(ctx); e != nil || again != floor {
		t.Fatalf("B m1 floor after restart %x, want %x (%v)", again, floor, e)
	}
	fresh, e := NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: s4C}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: n.syncs[s4B]})
	if e != nil {
		t.Fatal(e)
	}
	if _, e := fresh.Check(ctx); e != nil {
		t.Fatal(e)
	}
	if h2, _ := fresh.Final(); h2 < h {
		t.Fatalf("B fresh tracker %d below the floor %d", h2, h)
	}
	if e := m.store.VerifyAll(ctx); e != nil {
		t.Fatalf("B ledger re-verification: %v", e)
	}
	t.Logf("B m1: floor %d %x persisted, equal after restart, ledger verifies", h, []byte(floor)[:4])
	m = C.nodes[1]
	before, _ := C.finality(C.head(m))
	C.crash(m)
	C.start(m)
	after, _ := C.finality(C.head(m))
	if after.Finalized.Height != before.Finalized.Height || string(after.Finalized.ID) != string(before.Finalized.ID) {
		t.Fatal("root finality changed across a restart")
	}
	// The root's own canonical, finalized chain no longer re-derives: its
	// blocks above 160 depend on B blocks that are not canonical.
	e = m.store.VerifyAll(ctx)
	if !errors.Is(e, chaincap.ErrDependency) {
		t.Fatalf("root ledger re-verification: %v", e)
	}
	t.Logf("C m1: finalized %d %x equal after restart; offline verify of the canonical chain fails: %v", after.Finalized.Height, after.Finalized.ID[:4], e)
	n.replay(s4B, B.head(B.nodes[0]).Header.Height)
	n.replay(s4A, top)
}

func containsNode(c *cluster, m *clusterNode) bool {
	for _, x := range c.nodes {
		if x == m {
			return true
		}
	}
	return false
}

func mustHead(t *testing.T, c *cluster, m *clusterNode) core.ID {
	id, e := m.store.Head(c.ctx)
	if e != nil {
		t.Fatal(e)
	}
	return id
}

// shardID is the cluster's shard, or -1 when unsharded.
func (c *cluster) shardID() int {
	if c.layout == nil {
		return -1
	}
	return int(c.layout.Shard)
}
