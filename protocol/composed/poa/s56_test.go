package poa

import (
	"errors"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

// s56Run is the S5.4×S5x cascade (see s54x) with dependency evidence on:
// every shard keeps its two-hop shards' verified headers, served by the
// middle shard's neighbor archive, and follows a neighbor's shorter rebuilt
// branch only on that evidence. evidenceAt withholds B's archive of A from
// C until that slot (0: never withheld).
type s56Run struct {
	restoreAt, evidenceAt, top uint64
	n                          *neighborNet
	// finalC[h] is the block the root ever finalized at h.
	finalC map[uint64]core.ID
	// views[slot] is C's view of B after the slot.
	views                     map[uint64]shardcap.NeighborHeader
	oldA100, oldB130, oldC160 core.ID
	b129, c159                core.ID
	x1, x2, y, z, w           core.Transaction
	switchedAt, rolledAt      uint64 // C's view left the old B branch; C below 160
	finalAtSwitch             uint64
}

func s56(t *testing.T, restoreAt, evidenceAt, top uint64, hook func(slot uint64, n *neighborNet)) *s56Run {
	const k = 30
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, deps: true, k: k, shards: 4,
		balances: []uint64{0, 7, 0, 100},
		fees: []account.FeeTable{
			{{Transfer: 1, CrossTransfer: 1}, {From: 150, Transfer: 2, CrossTransfer: 2}},
			{{Transfer: 3, CrossTransfer: 3}, {From: 131, Transfer: 4, CrossTransfer: 4}},
			{{Transfer: 1, CrossTransfer: 1}},
			{{Transfer: 2, CrossTransfer: 2}},
		}})
	r := &s56Run{restoreAt: restoreAt, evidenceAt: evidenceAt, top: top, n: n, finalC: map[uint64]core.ID{}, views: map[uint64]shardcap.NeighborHeader{}}
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	C.conflicts = map[int]error{}
	C.headLag = true
	m3 := A.nodes[3]
	if evidenceAt > 0 {
		n.archDown[s4B].Store(true)
	}
	for slot := uint64(1); slot <= top; slot++ {
		switch slot {
		case 100:
			m3.group = 1
			n.from[s4A].Store(3)
			r.x1 = n.submit(s4A, xfer(s4A, s4B, 1, 30, 2, alice))
			r.x2 = n.submit(s4A, xfer(s4A, s4C, 2, 40, 2, alice))
		case 130:
			r.y = n.submit(s4B, xfer(s4B, s4C, 1, 25, 3, alice))
		case 131:
			r.z = n.submit(s4B, local(s4B, 2, 5, 4, bob))
		case 140:
			A.crash(m3)
			n.down[s4A].Store(true)
		case 161:
			r.w = n.submit(s4C, local(s4C, 1, 10, 2, bob))
		case restoreAt:
			n.from[s4A].Store(0)
			n.down[s4A].Store(false)
		case restoreAt + 4:
			m3.group = 0
			A.start(m3)
		}
		if evidenceAt > 0 && slot == evidenceAt {
			n.archDown[s4B].Store(false)
		}
		if hook != nil {
			hook(slot, n)
		}
		n.step()
		if slot == 100 {
			A.pool = nil
			b := A.block(m3, mustHead(t, A, m3))
			if b.Header.Height != 100 || len(b.Transactions) == 0 {
				t.Fatalf("m3 did not build A100 with the transfers (%d)", b.Header.Height)
			}
			r.oldA100 = b.ID()
		}
		if slot == 161 {
			r.b129, r.c159 = n.atHeight(s4B, 129), n.atHeight(s4C, 159)
			r.oldB130, r.oldC160 = n.atHeight(s4B, 130), n.atHeight(s4C, 160)
			if refOf(B.block(B.nodes[0], r.oldB130), shardcap.Left) != r.oldA100 {
				t.Fatal("B130 does not reference m3's A100")
			}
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
		if slot%10 == 0 || (slot >= restoreAt-1 && slot <= restoreAt+12) || slot == evidenceAt {
			bh := B.head(B.nodes[0])
			t.Logf("slot %3d heads A %3d B %3d C %3d | final C %3d | C's view of B %3d %x (B's head %3d %x) | inv %d conflicts %d",
				slot, A.head(A.nodes[0]).Header.Height, bh.Header.Height, C.head(C.nodes[0]).Header.Height, n.finalized(s4C),
				v.Height, []byte(v.ID)[:4], bh.Header.Height, []byte(bh.ID())[:4], n.syncs[s4C].Stats().Invalidations, len(C.conflicts))
		}
	}
	return r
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

// S5.6: the S5.4×S5x cascade with dependency evidence. B returns to 129 and
// rebuilds a branch that is shorter than the one C references, with the
// same view. C follows it down on verified evidence (B's archive of A shows
// a3′ canonical, so the old B130 on A100 is invalid) before the root's
// finality crosses 160: C returns to 159, rebuilds, and all chains catch up.
// Members of B and C are killed and restarted during the rebuild.
func TestS56ShortBranchSyncUnderS5x(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards, 230 slots")
	}
	const top = 230
	r := s56(t, 170, 0, top, func(slot uint64, n *neighborNet) {
		B, C := n.shards[s4B], n.shards[s4C]
		switch slot {
		case 172:
			C.crash(C.nodes[2])
			B.crash(B.nodes[1])
		case 176:
			C.start(C.nodes[2])
			B.start(B.nodes[1])
		}
	})
	n := r.n
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	ctx := n.ctx
	// Not before the evidence, and inside the non-final zone.
	for slot := uint64(161); slot <= 171; slot++ {
		if a, ok := ancestorHeader(n, r.views[slot], 130); !ok || a != r.oldB130 {
			t.Fatalf("slot %d: C's view left the old B130 before B rebuilt", slot)
		}
	}
	if r.switchedAt == 0 || r.switchedAt > r.restoreAt+3 || r.finalAtSwitch >= 160 {
		t.Fatalf("C's view of B switched at %d with root finality %d", r.switchedAt, r.finalAtSwitch)
	}
	if maxFinal(r.finalC) >= 160 {
		t.Fatal("root finality crossed 160")
	}
	if r.rolledAt == 0 || len(C.conflicts) != 0 || n.atHeight(s4C, 159) != r.c159 || n.atHeight(s4B, 129) != r.b129 {
		t.Fatalf("C did not return to 159 (rolled %d, conflicts %d)", r.rolledAt, len(C.conflicts))
	}
	if st := n.syncs[s4C].Stats(); st.Invalidations == 0 {
		t.Fatalf("C's switch not recorded as evidence-driven: %+v", st)
	}
	// Caught up: every head at the top, C's view of B on B's chain.
	for _, s := range []int{s4A, s4B, s4C} {
		for _, m := range n.shards[s].nodes {
			if m.online && n.shards[s].head(m).Header.Height != top {
				t.Fatalf("shard %d m%d at %d, want %d", s, m.index, n.shards[s].head(m).Header.Height, top)
			}
		}
	}
	if v := r.views[top]; v.ID != n.atHeight(s4B, v.Height) || v.Height < top-1 {
		t.Fatalf("C's view of B %d is not B's chain", v.Height)
	}
	if !composed.IsPlaceholder(A.block(A.nodes[0], n.atHeight(s4A, 100))) || n.atHeight(s4A, 100) == r.oldA100 {
		t.Fatal("A100 is not the placeholder A100′")
	}
	if n.atHeight(s4B, 130) == r.oldB130 || n.atHeight(s4C, 160) == r.oldC160 {
		t.Fatal("old B130 or C160 still canonical")
	}
	for _, s := range []int{s4A, s4B, s4C, s4D} {
		n.refsConsistent(s, n.shards[s].head(n.shards[s].nodes[0]).Header.Height)
	}
	// Revoked: the transfers of the replaced A100 and every spend that
	// depended on them are on no rebuilt chain.
	for name, at := range map[string]struct {
		s  int
		tx core.Transaction
	}{"x1": {s4A, r.x1}, "x2": {s4A, r.x2}, "y": {s4B, r.y}, "z": {s4B, r.z}} {
		if h := n.includedAt(at.s, at.tx, top); h != 0 {
			t.Fatalf("%s on the rebuilt chain at %d", name, h)
		}
	}
	if a := n.account(s4C, n.atHeight(s4C, top), xsUser(0, 'n').addr); a.Balance != 0 {
		t.Fatalf("C credited the revoked transfers: %+v", a)
	}
	t.Logf("w (C161 on the old branch) on the rebuilt C at %d", n.includedAt(s4C, r.w, top))
	// Root finality: the checkpoint C159 never moved and is on the rebuilt
	// chain; the rebuilt branch is not finalized (gap, see below).
	for h, id := range r.finalC {
		if n.atHeight(s4C, h) != id {
			t.Fatalf("root finalized %d is off the rebuilt chain", h)
		}
	}
	m := C.nodes[1]
	floor, e := m.store.FinalityFloor(ctx)
	if e != nil {
		t.Fatal(e)
	}
	fb, e := m.store.Block(ctx, floor)
	if e != nil {
		t.Fatal(e)
	}
	fv, _ := composed.Unwrap(fb)
	if fv.Header.Height < 159 || n.atHeight(s4C, fv.Header.Height) != floor {
		t.Fatalf("root floor %d %x", fv.Header.Height, []byte(floor)[:4])
	}
	// Gap (S5.1, BS2P locks): every root member stays locked on a round
	// whose target is the old C167, removed by the linked rollback, so no
	// prepare proof forms on the rebuilt branch and root finality does not
	// pass its checkpoint. Asserted so a lock fix flips this test.
	stuck := 0
	for _, x := range C.nodes {
		l := x.bvoter.Lock()
		if l.Target.Height > 159 && n.atHeight(s4C, l.Target.Height) != core.ID(string(l.Target.ID)) {
			stuck++
		}
	}
	if top := maxFinal(r.finalC); top > 159 || stuck != len(C.nodes) {
		t.Fatalf("root finality %d, %d members locked off-chain: lock gap changed, update this test", top, stuck)
	}
	t.Logf("switch at %d (root final %d), C at 159 from %d; heads %d; root floor %d, %d/4 members locked on the removed C167",
		r.switchedAt, r.finalAtSwitch, r.rolledAt, top, fv.Header.Height, stuck)
	// Restart: a killed member reopens on the same head; ledgers re-derive
	// their canonical chains (VerifyAll is not relaxed).
	for _, c := range []*cluster{A, B, C} {
		x := c.nodes[3]
		before := c.head(x).ID()
		c.crash(x)
		c.start(x)
		if c.head(x).ID() != before {
			t.Fatalf("shard %d head moved across a restart", c.shardID())
		}
		if e := x.store.VerifyAll(ctx); e != nil {
			t.Fatalf("shard %d ledger re-verification: %v", c.shardID(), e)
		}
	}
	// The neighbor archive replays to the same views offline (dependency
	// chains included), and every chain equals a full replay.
	for _, s := range []int{s4C, s4B, s4A} {
		n.sameViewsOffline(s)
		n.replay(s, top)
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

// S5.6, no evidence then a finality conflict: B's archive of A is withheld
// from C until slot 200. Until then C keeps the longer old B branch (no
// lower head without evidence) and the root's finality crosses the old
// C160. When the evidence arrives C's view follows B down, but its linked
// rollback would drop finalized blocks: every root member refuses it
// (ErrFinalityConflict), the ledger is untouched and the conflict stays
// isolated — B does not build on the root's invalid branch (its view of C
// excludes C160, which references a B block B no longer has), and the
// root's canonical chain still fails offline re-derivation (VerifyAll is
// not relaxed to hide it).
func TestS56WithheldEvidenceIsolatesFinalityConflict(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards, 215 slots")
	}
	const top = 215
	r := s56(t, 170, 200, top, nil)
	n := r.n
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	for slot := uint64(170); slot < 200; slot++ {
		if a, ok := ancestorHeader(n, r.views[slot], 130); !ok || a != r.oldB130 || r.views[slot].Height < 167 {
			t.Fatalf("slot %d: C's view moved to B's shorter branch without evidence (%d)", slot, r.views[slot].Height)
		}
	}
	if r.switchedAt < 200 || r.switchedAt > 203 {
		t.Fatalf("C's view switched at %d, evidence from 200", r.switchedAt)
	}
	// Checkpoints are sparse (159, 167, …): the one above 160 is on the
	// old chain, so the old C160 is finalized.
	if r.finalAtSwitch < 160 || r.finalC[r.finalAtSwitch] != n.atHeight(s4C, r.finalAtSwitch) || n.atHeight(s4C, 160) != r.oldC160 {
		t.Fatalf("root finality %d at the switch did not cover the old C160", r.finalAtSwitch)
	}
	if len(C.conflicts) != len(C.nodes) {
		t.Fatalf("%d root members reported the finality conflict", len(C.conflicts))
	}
	for _, e := range C.conflicts {
		if !errors.Is(e, neighbor.ErrFinalityConflict) {
			t.Fatal(e)
		}
	}
	if n.atHeight(s4C, 160) != r.oldC160 || r.rolledAt != 0 {
		t.Fatal("the root dropped finalized blocks")
	}
	// Isolated: B never references the old C160 (its view of C excludes
	// it) and stops below 160+K; the root stops too.
	if h := B.head(B.nodes[0]).Header.Height; h > 160+30-1 {
		t.Fatalf("B at %d built on the root's invalid branch", h)
	}
	// B's view of C keeps the root's checkpoint (evidence never lowers
	// finality) and raises the dependency conflict: the finalized old C160
	// references the old B130, B's canonical 130 is the rebuilt one.
	cs := n.syncs[s4B].Conflicts()
	if len(cs) != 1 || cs[0].Shard != s4C || cs[0].Header.ID != r.oldC160 || cs[0].Local != n.atHeight(s4B, 130) {
		t.Fatalf("B's dependency conflict alert: %+v", cs)
	}
	if len(n.syncs[s4C].Conflicts()) != 0 || len(n.syncs[s4A].Conflicts()) != 0 {
		t.Fatal("conflict alert outside B's view of the root")
	}
	ch := C.head(C.nodes[0]).Header.Height
	if ch >= top-5 {
		t.Fatalf("root at %d kept producing on the conflicting branch", ch)
	}
	e := C.nodes[1].store.VerifyAll(n.ctx)
	if !errors.Is(e, chaincap.ErrDependency) {
		t.Fatalf("root ledger re-verification: %v", e)
	}
	t.Logf("withheld to 200: C's view held the old B %d until %d; root final %d (old C160) at the switch; %d/4 root members refused the rollback; heads A %d B %d C %d; root VerifyAll: %v; B alert: C%d references %x, B has %x",
		r.views[199].Height, r.switchedAt, r.finalAtSwitch, len(C.conflicts), A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, ch, e,
		cs[0].Header.Height, []byte(cs[0].Header.Refs[s4B])[:4], []byte(cs[0].Local)[:4])
}
