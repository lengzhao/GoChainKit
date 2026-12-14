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

// S5 linked rollback (development-plan.md S5 必做故障演练, consensus.md
// CV-16, CV-17, CV-23): three real PoA shards B–A, B–C (B = 0 is the root,
// A = 1 and C = 2 its children), K = 30.

const (
	shardB = 0
	shardA = 1
	shardC = 2
)

// replace makes shard s replace its canonical block at height h: every
// member signs Timeout{h, view of h−1} and proposer(h, view+1) builds a
// fill block on h−1, which wins by its higher view while h is not
// justified. It returns the new block.
func (n *neighborNet) replace(s int, h uint64) composed.Envelope {
	n.t.Helper()
	c := n.shards[s]
	parent := c.block(c.nodes[0], n.atHeight(s, h-1))
	tc := TimeoutCertificate{Height: h, View: parent.Header.View, Signers: []byte{0}}
	for i, m := range c.nodes {
		sig, e := m.signer.Sign(n.ctx, TimeoutDomain(core.ID(string(parent.Header.Binding))), TimeoutPayload(h, parent.Header.View))
		if e != nil {
			n.t.Fatal(e)
		}
		tc.Signers[0] |= 0x80 >> i
		tc.Signatures = append(tc.Signatures, sig)
	}
	for _, m := range c.nodes {
		m.rule.AddTimeout(tc, 0)
	}
	who := c.nodes[Proposer(h, tc.View+1, len(c.nodes))]
	b, e := c.produceOn(who, parent.ID())
	if e != nil {
		n.t.Fatalf("shard %d fill at %d: %v", s, h, e)
	}
	c.syncAll()
	v, _ := composed.Unwrap(b)
	return v
}

// finalized is the finalized height at shard s's head on member 0.
func (n *neighborNet) finalized(s int) uint64 {
	f, e := HeaderFinality(n.shards[s].head(n.shards[s].nodes[0]))
	if e != nil {
		n.t.Fatal(e)
	}
	return f.Finalized.Height
}

func refOf(b composed.Envelope, d int) core.ID { return core.ID(string(b.Header.Links[d].Ref)) }

// A100 sends 30 to B; B130 credits it and in the same block forwards 25 to
// C; B131 spends the rest locally; C160 credits the 25 and C161 spends it.
// A then replaces A100 by A100′ without the transfer. B returns to 129 and
// C to 159, both rebuild under timeout certificates, A's own blocks that
// referenced the old B130 are rebuilt too, and every chain ends equal to a
// full replay of its new branch. Members crash before the rollback, between
// rewind and rebuild and after the rebuild.
func TestLinkedRollbackAcrossThreeShards(t *testing.T) {
	if testing.Short() {
		t.Skip("200 slots on three PoA shards")
	}
	const k = 30
	n := newNeighborNetWith(t, neighborSpec{k: k, shards: 3, balances: []uint64{7, 100, 0}, fees: []account.FeeTable{
		{{Transfer: 3, CrossTransfer: 3}},
		{{Transfer: 2, CrossTransfer: 2}},
		{{Transfer: 1, CrossTransfer: 1}},
	}})
	ctx := n.ctx
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	A, B, C := n.shards[shardA], n.shards[shardB], n.shards[shardC]
	var x, y, z, w core.Transaction
	var oldB130, oldB131 core.Block
	var oldA160, oldC160 core.ID
	var b129, c159 core.ID
	for slot := uint64(1); slot <= 215; slot++ {
		switch slot {
		case 95:
			A.mute = true // A100 must stay replaceable
		case 100:
			x = n.submit(shardA, xfer(shardA, shardB, 1, 30, 2, alice))
		case 130:
			y = n.submit(shardB, xfer(shardB, shardC, 1, 25, 3, alice)) // needs B130's credit
		case 131:
			z = n.submit(shardB, local(shardB, 2, 5, 3, bob))
		case 161:
			w = n.submit(shardC, local(shardC, 1, 10, 1, bob))
		case 162:
			// B learns of A's replacement; member 2 rewinds and crashes
			// before rebuilding, member 3 crashed before the rollback.
			if e := n.syncs[shardB].Prefetch(ctx); e != nil && !errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatal(e)
			}
			m2 := B.nodes[2]
			change, e := neighbor.Rewind(ctx, m2.p, m2.store)
			if e != nil || len(change.Detached) == 0 {
				t.Fatalf("rewind before crash: %+v %v", change, e)
			}
			if head, _ := m2.store.Head(ctx); head != b129 {
				t.Fatal("member did not rewind to B129")
			}
			// Repeated checks and notifications are no-ops.
			if again, e := neighbor.Rewind(ctx, m2.p, m2.store); e != nil || len(again.Detached) != 0 {
				t.Fatalf("second rewind: %+v %v", again, e)
			}
			B.crash(m2)
		case 166:
			B.start(B.nodes[2])
			B.start(B.nodes[3])
		case 185:
			C.crash(C.nodes[1])
		case 188:
			C.start(C.nodes[1])
		}
		n.step()
		if slot == 161 {
			b129, c159 = n.atHeight(shardB, 129), n.atHeight(shardC, 159)
			oldB130 = B.raw(B.nodes[0], n.atHeight(shardB, 130))
			oldB131 = B.raw(B.nodes[0], n.atHeight(shardB, 131))
			oldA160, oldC160 = n.atHeight(shardA, 160), n.atHeight(shardC, 160)
			n.checkBeforeReplacement(x, y, z, w)
			B.crash(B.nodes[3])
			fill := n.replace(shardA, 100)
			if len(fill.Header.Timeout) == 0 || len(fill.Transactions) != 0 || n.atHeight(shardA, 100) != fill.ID() {
				t.Fatal("A did not switch to the fill block A100′")
			}
			A.mute = false
		}
	}
	// Every shard converged: one head per shard, finality moving again.
	for s, c := range n.shards {
		if heads := c.heads(); len(heads) != 1 {
			t.Fatalf("shard %d members disagree: %v", s, heads)
		}
	}
	// Finality never moved backwards (cluster.check, every slot) and no
	// member finalized a replaced block: B stays below 130, C below 160.
	// Under consensus.md §5.1 (vote only for a settled head, never for an
	// ancestor) it does not recover here either: A's heads are beyond B's
	// finality + K and B's beyond A's, so each waits for the other. That
	// liveness gap of the frozen rules is reported, not papered over.
	// Finality recovers on the new branches (finality-liveness.md); under
	// the frozen rules it stalled at A 93 / B 122 / C 151.
	fa, fb, fc := n.finalized(shardA), n.finalized(shardB), n.finalized(shardC)
	t.Logf("finality A %d B %d C %d with heads at 215", fa, fb, fc)
	if fa < 210 || fb < 210 || fc < 210 {
		t.Fatalf("finality did not recover: A %d B %d C %d", fa, fb, fc)
	}
	// B back to 129, rebuilt from 130 by a fill block referencing A100′;
	// C back to 159 and rebuilt from 160; A's old A160 (on the old B130) is
	// gone and the new A160 references the new B130.
	if n.atHeight(shardB, 129) != b129 || n.atHeight(shardC, 159) != c159 {
		t.Fatal("blocks below the first affected slot changed")
	}
	b130 := B.block(B.nodes[0], n.atHeight(shardB, 130))
	if b130.ID() == oldB130.ID() || len(b130.Header.Timeout) == 0 || refOf(b130, shardcap.Left) != n.atHeight(shardA, 100) {
		t.Fatalf("B130 not rebuilt on A100′")
	}
	c160 := C.block(C.nodes[0], n.atHeight(shardC, 160))
	if c160.ID() == oldC160 || len(c160.Header.Timeout) == 0 || refOf(c160, shardcap.Parent) != b130.ID() {
		t.Fatal("C160 not rebuilt on the new B130")
	}
	a160 := A.block(A.nodes[0], n.atHeight(shardA, 160))
	if a160.ID() == oldA160 || refOf(a160, shardcap.Parent) != b130.ID() {
		t.Fatal("A160 does not reference the new B130")
	}
	for _, m := range append(B.nodes[:2:2], B.nodes[3]) {
		if B.rewinds[m.index] == 0 {
			t.Fatalf("B member %d never rolled back", m.index)
		}
	}
	for _, m := range C.nodes {
		if C.rewinds[m.index] == 0 {
			t.Fatalf("C member %d never rolled back", m.index)
		}
	}
	if B.deepest < 30 || C.deepest == 0 {
		t.Fatalf("rollback depths B %d C %d", B.deepest, C.deepest)
	}
	// The transfer, the forward and both dependent spends are undone and
	// never re-executed: nonces and balances are those of a chain that
	// never saw them; each chain charged only its own fees.
	for name, at := range map[string]struct {
		s  int
		tx core.Transaction
	}{"x": {shardA, x}, "y": {shardB, y}, "z": {shardB, z}, "w": {shardC, w}} {
		if h := n.includedAt(at.s, at.tx, 215); h != 0 {
			t.Fatalf("%s re-executed at %d", name, h)
		}
		if _, e := n.shards[at.s].nodes[0].store.Receipt(ctx, at.tx.ID()); !errors.Is(e, core.ErrNotFound) {
			t.Fatalf("%s receipt still queryable: %v", name, e)
		}
	}
	top := func(s int) core.ID { return n.atHeight(s, 215) }
	if a := n.account(shardA, top(shardA), alice); a.Balance != 100 || a.Nonce != 0 {
		t.Fatalf("Alice on A %+v", a)
	}
	if a := n.account(shardB, top(shardB), alice); a.Balance != 7 || a.Nonce != 0 {
		t.Fatalf("Alice on B %+v", a)
	}
	if a := n.account(shardC, top(shardC), alice); a.Balance != 0 || a.Nonce != 0 {
		t.Fatalf("Alice on C %+v", a)
	}
	for s := range n.shards {
		if b := n.account(s, top(s), bob); b.Balance != 0 {
			t.Fatalf("Bob on %d: %+v", s, b)
		}
		if f := n.supply(s, top(s)); f.Burned != 0 || f.In != 0 || f.Out != 0 {
			t.Fatalf("shard %d supply %+v", s, f)
		}
	}
	n.conserved(107, alice, bob)
	// The replaced branch cannot come back, however it scores: B's old
	// blocks reference a block A replaced after finalizing beyond it.
	m := B.nodes[0]
	if e := B.deliver(m, oldB130); e == nil {
		t.Fatal("old B130 accepted again")
	}
	if e := B.deliver(m, oldB131); e == nil {
		t.Fatal("old B131 accepted without its parent")
	}
	if head, _ := m.store.Head(ctx); head != top(shardB) {
		t.Fatal("re-delivery moved the head")
	}
	// Signing records never roll back: every member keeps a sealer
	// position at or above its old B130+ blocks or in a higher view.
	for _, m := range B.nodes {
		if v, h := m.sealer.Signed(); v == 0 && h < 130 {
			t.Fatalf("member %d sealer record %d/%d", m.index, v, h)
		}
	}
	// The finalized part is protected: rewinding below it is refused.
	if _, e := m.store.Rewind(ctx, n.atHeight(shardB, n.finalized(shardB)-1)); !errors.Is(e, chaincap.ErrBelowFinality) {
		t.Fatalf("rewind below finality: %v", e)
	}
	n.noEvidence()
	// Equal to a full replay of every new branch from the archive alone.
	for s := range n.shards {
		n.replay(s, 215)
	}
}

// raw returns the stored block id of member m.
func (c *cluster) raw(m *clusterNode, id core.ID) core.Block {
	b, e := m.store.Block(c.ctx, id)
	if e != nil {
		c.t.Fatal(e)
	}
	return b
}

// checkBeforeReplacement asserts the optimistic state at slot 161 and the
// vote gating of CV-16: B never voted at or above 130 (A100 not final), C
// never at or above 160.
func (n *neighborNet) checkBeforeReplacement(x, y, z, w core.Transaction) {
	t := n.t
	for name, at := range map[string]struct {
		s    int
		tx   core.Transaction
		want uint64
	}{"x": {shardA, x, 100}, "y": {shardB, y, 130}, "z": {shardB, z, 131}, "w": {shardC, w, 161}} {
		if got := n.includedAt(at.s, at.tx, 161); got != at.want {
			t.Fatalf("%s included at %d, want %d", name, got, at.want)
		}
	}
	if a := n.account(shardC, n.atHeight(shardC, 160), n.user.addr); a.Balance != 25 {
		t.Fatalf("C160 credit: %+v", a)
	}
	if fb, fc := n.finalized(shardB), n.finalized(shardC); fb >= 130 || fc >= 160 {
		t.Fatalf("finalized past unfinal references: B %d C %d", fb, fc)
	}
	for s, limit := range map[int]uint64{shardB: 130, shardC: 160} {
		for _, m := range n.shards[s].nodes {
			if target, _ := m.voter.Lock(); target >= limit {
				t.Fatalf("shard %d member %d voted for height %d", s, m.index, target)
			}
		}
	}
}

// Data unavailability (S5 演练 数据不可用, CV-21): while shard 0's data
// cannot be fetched, shard 1 builds on what it prefetched (the K-slot
// buffer), then waits at the first height needing missing data: no empty
// block, no timeout vote, no view change. Once the data is back it catches
// up slot by slot from the cache, and an offline replay from the archive
// alone reproduces the chain.
func TestNeighborUnavailableWaitsAndCatchesUp(t *testing.T) {
	n := newNeighborNet(t)
	src, dst := n.shards[0], n.shards[1]
	for slot := uint64(1); slot <= 22; slot++ {
		if slot%3 == 1 {
			n.transfer()
		}
		switch slot {
		case 10:
			n.down[0].Store(true)
		case 16:
			n.down[0].Store(false)
		}
		n.step()
		head := dst.head(dst.nodes[0])
		switch {
		case slot >= 12 && slot < 16:
			// Shard 0 up to 9 was prefetched: 9+K = 12 is buildable.
			if head.Header.Height != 12 {
				t.Fatalf("slot %d: shard 1 at %d, want to wait at 12", slot, head.Header.Height)
			}
			for _, m := range dst.nodes {
				if _, ok := m.rule.Timeout(13); ok {
					t.Fatalf("slot %d: member %d holds a timeout certificate", slot, m.index)
				}
				if own := m.voter.ownTimeout(); own != nil && own.Height == 13 {
					t.Fatalf("slot %d: member %d timed out while waiting for data", slot, m.index)
				}
			}
		case slot >= 16:
			if head.Header.Height != slot {
				t.Fatalf("slot %d: shard 1 did not catch up (%d)", slot, head.Header.Height)
			}
		}
		// Shard 0 in turn needs shard 1 at h−K: it waits at 15 for 13,
		// which shard 1 builds right after it in slot 16.
		want := slot
		if slot == 16 {
			want = 15
		}
		if got := src.head(src.nodes[0]).Header.Height; got != want {
			t.Fatalf("slot %d: shard 0 at %d, want %d", slot, got, want)
		}
	}
	// Every block waited for its own reference: nothing skipped or emptied.
	for h := uint64(nbrK + 1); h <= 22; h++ {
		b := dst.block(dst.nodes[0], n.atHeight(1, h))
		if refOf(b, shardcap.Parent) != n.atHeight(0, h-nbrK) || b.Header.View != 0 || len(b.Header.Timeout) != 0 {
			t.Fatalf("shard 1@%d: view %d, reference %x", h, b.Header.View, b.Header.Links[shardcap.Parent].Ref)
		}
	}
	if st := n.syncs[1].Stats(); st.Hits == 0 || st.Unavailable == 0 {
		t.Fatalf("cache and outage not both exercised: %+v", st)
	}
	// Finality keeps moving (finality-liveness.md): members vote for the
	// highest settled ancestor and J+1, so each shard's finality pulls the
	// other's forward. Under the frozen rules it stayed at 11/9 for good.
	// With K=3 each exchange gains at most about K−1 heights, below the
	// head's pace; the K=30 drill (TestLinkedRollbackAcrossThreeShards)
	// shows full recovery.
	f0, f1 := n.finalized(0), n.finalized(1)
	for range 8 {
		n.step()
	}
	g0, g1 := n.finalized(0), n.finalized(1)
	t.Logf("finality %d/%d → %d/%d over 8 slots", f0, f1, g0, g1)
	if g0 < f0+3 || g1 < f1+3 {
		t.Fatalf("finality does not advance after the outage: %d/%d → %d/%d", f0, f1, g0, g1)
	}
	n.noEvidence()
	n.replay(1, 30)
}

// Outage longer than K at the default K=30 (finality-liveness.md §4): shard
// 1 loses shard 0's data for 40 slots. Both keep producing up to what their
// dependencies allow, finality cannot cross the missing dependencies, and
// after the data returns both shards finalize back up to their heads. (The
// simulation also recovers under the frozen rules, because it votes between
// catch-up blocks; this guards the new rules against regressing it.)
func TestFinalityRecoversAfterOutageLongerThanK(t *testing.T) {
	if testing.Short() {
		t.Skip("130 slots on two PoA shards")
	}
	n := newNeighborNetWith(t, neighborSpec{k: 30, balances: []uint64{1_000_000, 0}})
	var stalled [2]uint64
	for slot := uint64(1); slot <= 130; slot++ {
		switch slot {
		case 40:
			n.down[0].Store(true)
		case 80:
			stalled = [2]uint64{n.finalized(0), n.finalized(1)}
			n.down[0].Store(false)
		}
		n.step()
	}
	for s := range 2 {
		head := n.shards[s].head(n.shards[s].nodes[0]).Header.Height
		f := n.finalized(s)
		t.Logf("shard %d: finalized %d (%d at the end of the outage), head %d", s, f, stalled[s], head)
		if head != 130 || f+3 < head {
			t.Fatalf("shard %d did not recover: finalized %d head %d", s, f, head)
		}
	}
	n.noEvidence()
}

// noEvidence asserts that no member saw a double or surround vote from any
// other member: the ancestor votes keep every FFG locking rule.
func (n *neighborNet) noEvidence() {
	n.t.Helper()
	for s, c := range n.shards {
		for _, m := range c.nodes {
			if m.online && len(m.voter.Evidence()) != 0 {
				n.t.Fatalf("shard %d member %d recorded vote evidence: %+v", s, m.index, m.voter.Evidence())
			}
		}
	}
}
