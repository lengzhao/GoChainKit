package poa

import (
	"path/filepath"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5.2: deterministic placeholders under long and permanent absence, with a
// mandatory cross-shard transfer from the root to the child every slot.
// Shared checks: every placeholder is unsigned, has no producer, timeout
// certificate or transactions and keeps the view; every child height h > K
// references exactly the root's canonical block at h-K (continuous anchors)
// and credits exactly that block's transfers (each slot once, none twice);
// members that restarted, returned after the absence, or replay from the
// neighbor archive offline end on the same blocks and state roots.

// absenceNet is a two-shard placeholder network (root BS2P, child signer
// support) with a child SupportFinality tracker per member.
type absenceNet struct {
	*neighborNet
	trackers map[*clusterNode]*SupportFinality
	sent     int // transfers submitted on the root
}

func newAbsenceNet(t *testing.T, rootCap uint64) *absenceNet {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, rootCap: rootCap, k: nbrK, balances: []uint64{1_000_000, 0}})
	return &absenceNet{neighborNet: n, trackers: map[*clusterNode]*SupportFinality{}}
}

// tracker is m's child tracker, rebuilt on its current store (a restart
// resumes from the persisted floor).
func (a *absenceNet) tracker(m *clusterNode) *SupportFinality {
	tr := a.trackers[m]
	if tr == nil || tr.d.Ledger != m.store {
		var e error
		tr, e = NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: a.syncs[1]})
		if e != nil {
			a.t.Fatal(e)
		}
		a.trackers[m] = tr
	}
	return tr
}

// slot submits one transfer, advances both shards and runs every online
// child member's tracker once; it returns the largest single-Check advance.
func (a *absenceNet) slot() uint64 {
	a.transfer()
	a.sent++
	a.step()
	var adv uint64
	for _, m := range a.shards[1].nodes {
		if !m.online {
			continue
		}
		tr := a.tracker(m)
		h0, _ := tr.Final()
		h, e := tr.Check(a.ctx)
		if e != nil {
			a.t.Fatal(e)
		}
		if h < h0 {
			a.t.Fatalf("child m%02d finality regressed %d -> %d", m.index, h0, h)
		}
		adv = max(adv, h-h0)
	}
	return adv
}

// childFinal is the lowest child final height over online members.
func (a *absenceNet) childFinal() uint64 {
	lo := ^uint64(0)
	for _, m := range a.shards[1].nodes {
		if m.online {
			h, _ := a.tracker(m).Final()
			lo = min(lo, h)
		}
	}
	return lo
}

func (a *absenceNet) headOf(s int) uint64 {
	return a.shards[s].head(a.shards[s].nodes[0]).Header.Height
}

// checkUnsigned checks every block up to top: no timeout certificate
// anywhere; placeholders unsigned, producerless, without transactions and
// in the parent's view. It returns the placeholder count and longest run.
func checkUnsigned(t *testing.T, chain map[uint64]composed.Envelope, top uint64) (count, longest int) {
	t.Helper()
	run := 0
	for h := uint64(1); h <= top; h++ {
		b := chain[h]
		if len(b.Header.Timeout) != 0 {
			t.Fatalf("height %d: timeout certificate in placeholder mode", h)
		}
		if !composed.IsPlaceholder(b) {
			run = 0
			continue
		}
		count, run = count+1, run+1
		longest = max(longest, run)
		if len(b.Proof) != 0 || len(b.Header.Producer) != 0 || len(b.Transactions) != 0 || b.Header.View != chain[h-1].Header.View {
			t.Fatalf("height %d: placeholder signed, produced, carries transactions or changes the view", h)
		}
	}
	return
}

// checkSlotCredits checks the child chain against the root chain up to the
// child's height top: continuous anchors and per-slot credits; it returns
// the number of placeholders that credited a transfer.
func (a *absenceNet) checkSlotCredits(child, root map[uint64]composed.Envelope, top uint64) int {
	t := a.t
	t.Helper()
	k := a.k
	byPlaceholder := 0
	prev := a.account(1, child[0].ID(), a.user.addr).Balance
	var total uint64
	for h := uint64(1); h <= top; h++ {
		b := child[h]
		want := uint64(0)
		if h >= k {
			rb, ok := root[h-k]
			if !ok {
				t.Fatalf("child %d references root %d beyond the root chain", h, h-k)
			}
			if refOf(b, 0) != rb.ID() {
				t.Fatalf("child %d: anchor is not the root's canonical block at %d", h, h-k)
			}
			want = uint64(len(rb.Transactions))
		} else if len(b.Header.Links[0].Ref) != 0 {
			t.Fatalf("child %d references the root before K", h)
		}
		bal := a.account(1, b.ID(), a.user.addr).Balance
		if bal-prev != want {
			t.Fatalf("child %d credited %d, root %d sent %d", h, bal-prev, h-k, want)
		}
		if want > 0 && composed.IsPlaceholder(b) {
			byPlaceholder++
		}
		total += want
		prev = bal
	}
	if in := a.supply(1, child[top].ID()).In; in != total || prev != total {
		t.Fatalf("child balance %d, supply in %d, root sent %d", prev, in, total)
	}
	return byPlaceholder
}

// checkRootOnce checks no root transfer is included twice and none is lost:
// every submitted nonce is either on the root chain exactly once or still
// pooled.
func (a *absenceNet) checkRootOnce(root map[uint64]composed.Envelope, top uint64) int {
	t := a.t
	m := a.shards[0].nodes[0]
	seen := map[core.ID]bool{}
	for h := uint64(1); h <= top; h++ {
		blk, e := m.store.Block(a.ctx, root[h].ID())
		if e != nil {
			t.Fatal(e)
		}
		txs, e := m.p.Transactions(blk)
		if e != nil {
			t.Fatal(e)
		}
		for _, x := range txs {
			if seen[x.ID()] {
				t.Fatalf("root transfer %x included twice", x.ID())
			}
			seen[x.ID()] = true
		}
	}
	if len(seen) > a.sent {
		t.Fatalf("%d included, %d sent", len(seen), a.sent)
	}
	return len(seen)
}

// checkMembers checks every online member of shard s holds the same blocks
// as chain up to top and that its stored state for each equals the header's
// committed root.
func (a *absenceNet) checkMembers(s int, chain map[uint64]composed.Envelope, top uint64) {
	t := a.t
	t.Helper()
	c := a.shards[s]
	for _, m := range c.nodes {
		if !m.online {
			continue
		}
		mine := chainOf(t, c, m)
		for h := uint64(0); h <= top; h++ {
			b, ok := mine[h]
			if !ok || b.ID() != chain[h].ID() {
				t.Fatalf("shard %d m%02d differs at %d", s, m.index, h)
			}
			r, e := m.store.Snapshot(a.ctx, b.ID())
			if e != nil {
				t.Fatal(e)
			}
			if string(r.Root()) != string(b.Header.StateRoot) {
				t.Fatalf("shard %d m%02d: stored state at %d differs from the committed root", s, m.index, h)
			}
			r.Close()
		}
	}
}

// checkFinalSupport independently checks a child final block: at least 3
// distinct non-empty producers from it to the head (placeholders add none).
func checkFinalSupport(t *testing.T, chain map[uint64]composed.Envelope, final, top uint64) {
	t.Helper()
	signers := map[string]bool{}
	for h := final; h <= top; h++ {
		if p := chain[h].Header.Producer; len(p) != 0 {
			signers[string(p)] = true
		}
	}
	if len(signers) < 3 {
		t.Fatalf("child final %d has %d signers up to %d", final, len(signers), top)
	}
}

// Non-root, more than 2048 slots: two of the child's four members go
// offline (m02 for good). The two left (below the 3-signer support) keep
// every slot with placeholders and credit the root's transfer each slot,
// but child finality stops: placeholders carry no weight. A live member
// restarts mid-way from its own disk. After 2048+ slots m01 returns,
// re-executes the whole run and child finality catches up in batches of at
// most Depth (2048) anchors, verifying every height; m02's slots stay
// placeholders.
func TestPlaceholderChildAbsenceBeyondDepth(t *testing.T) {
	if testing.Short() {
		t.Skip("2200 slots on two PoA shards")
	}
	const outage = 2048 + 64
	a := newAbsenceNet(t, 0)
	child := a.shards[1]
	for range 32 {
		a.slot()
	}
	f0 := a.childFinal()
	if f0 == 0 {
		t.Fatal("no child finality before the outage")
	}
	back, gone := child.nodes[1], child.nodes[2]
	child.crash(back)
	child.crash(gone)
	// The highest block with 3 distinct signers at or above it: the last
	// one signed by m01 or m02 before they left. Placeholders add no
	// signer, so child finality may reach it (anchors arrive later) but
	// never pass it until m01 returns.
	var cap_ uint64
	for id := child.head(child.nodes[0]).ID(); ; {
		b := child.block(child.nodes[0], id)
		p := string(b.Header.Producer)
		if p == string(child.members[1].ID) || p == string(child.members[2].ID) {
			cap_ = b.Header.Height
			break
		}
		id = core.ID(string(b.Header.Parent))
	}
	for i := range outage {
		if i == outage/2 { // a live member restarts from its disk
			child.crash(child.nodes[3])
			a.slot()
			child.start(child.nodes[3])
		}
		a.slot()
		if f := a.childFinal(); f > cap_ {
			t.Fatalf("child finality %d passed %d, the last height with a signer majority", f, cap_)
		}
	}
	h1, f1 := a.headOf(1), a.childFinal()
	t.Logf("before: child final %d, last 3-signer height %d; %d slots with 2 of 4: child head %d final %d, root head %d final %d", f0, cap_, outage, h1, f1, a.headOf(0), a.finalized(0))
	if h1 < 32+outage {
		t.Fatalf("child slots not kept: head %d", h1)
	}
	child.start(back)
	var maxAdv uint64
	for range 40 {
		maxAdv = max(maxAdv, a.slot())
	}
	h2, f2 := a.headOf(1), a.childFinal()
	t.Logf("m01 back: child head %d final %d (largest single advance %d), root head %d final %d", h2, f2, maxAdv, a.headOf(0), a.finalized(0))
	if f2 <= f1+2048 || f2+nbrK+2*8+4 < h2 {
		t.Fatalf("child finality did not catch up: %d at head %d", f2, h2)
	}
	if maxAdv > 2048 {
		t.Fatalf("one Check advanced %d anchors, above Depth 2048", maxAdv)
	}
	cchain := chainOf(t, child, child.nodes[0])
	rchain := chainOf(t, a.shards[0], a.shards[0].nodes[0])
	top := h2
	phs, run := checkUnsigned(t, cchain, top)
	_, _ = checkUnsigned(t, rchain, a.headOf(0))
	checkPlaceholders(t, rchain)
	for h := uint64(36); h <= top; h += 4 { // m02's slots (h ≡ 3 mod 4) after the crash
		if !composed.IsPlaceholder(cchain[h-1]) {
			t.Fatalf("height %d of the offline m02 is not a placeholder", h-1)
		}
	}
	credited := a.checkSlotCredits(cchain, rchain, top)
	included := a.checkRootOnce(rchain, a.headOf(0))
	checkFinalSupport(t, cchain, f2, top)
	for _, m := range child.nodes {
		if m.online {
			if h, id := a.tracker(m).Final(); cchain[h].ID() != id {
				t.Fatalf("m%02d final %d is not on the canonical chain", m.index, h)
			}
		}
	}
	a.checkMembers(1, cchain, top)
	a.checkMembers(0, rchain, a.headOf(0))
	t.Logf("child: %d placeholders (longest run %d), %d crediting transfers; root: %d of %d transfers included once", phs, run, credited, included, a.sent)
	a.replay(1, top)
}

// rootOutage stops root members m01–m03 after a warm-up; with cap 2 the
// third consecutive missed slot (m03's) cannot be filled. It returns the
// stuck root height.
func rootOutage(t *testing.T, a *absenceNet) uint64 {
	root := a.shards[0]
	for range 29 { // the next root height, 30, is m01's
		a.slot()
	}
	for _, i := range []int{1, 2, 3} {
		root.crash(root.nodes[i])
	}
	for range 30 {
		a.slot()
	}
	stuck := a.headOf(0)
	if a.finalized(0) == 0 {
		t.Fatal("no root finality before the outage")
	}
	if b := root.head(root.nodes[0]); !composed.IsPlaceholder(b) || Proposer(stuck+1, 0, 4) != 3 {
		t.Fatalf("root head %d: want stuck below m03's slot after two placeholders", stuck)
	}
	if h := a.headOf(1); h > stuck+nbrK {
		t.Fatalf("child head %d beyond the stuck root %d + K", h, stuck)
	}
	return stuck
}

// Root over the cap, the slot's member returns: the root stops at the first
// over-cap slot (no other block may fill it) and the child waits at root+K.
// m03 and m01 return (3 of 4 online, m02 stays offline): m03 produces the
// stuck slot at its fixed timestamp, both chains catch up slot by slot,
// both finalities resume, every pooled transfer is included once and
// credited once at its slot+K, and restarted and replaying members agree.
func TestPlaceholderRootOverCapRecovers(t *testing.T) {
	if testing.Short() {
		t.Skip("PoA shards over the root placeholder cap")
	}
	a := newAbsenceNet(t, 2)
	root, child := a.shards[0], a.shards[1]
	stuck := rootOutage(t, a)
	rf0, cf0 := a.finalized(0), a.childFinal()
	t.Logf("root stuck at %d (final %d), child head %d final %d", stuck, rf0, a.headOf(1), cf0)
	root.start(root.nodes[3])
	root.start(root.nodes[1])
	root.syncAll() // both adopt the placeholder run first: no back-fill
	for range 40 {
		a.slot()
	}
	// Restarts after the recovery: a root and a child member from disk.
	root.crash(root.nodes[1])
	child.crash(child.nodes[3])
	a.slot()
	root.start(root.nodes[1])
	child.start(child.nodes[3])
	for range 24 {
		a.slot()
	}
	rh, ch := a.headOf(0), a.headOf(1)
	rf, cf := a.finalized(0), a.childFinal()
	t.Logf("m03, m01 back: root head %d final %d, child head %d final %d", rh, rf, ch, cf)
	if rh <= stuck+40 || rf+2*8+2 < rh || cf+nbrK+2*8+4 < ch {
		t.Fatalf("no recovery: root %d/%d, child %d/%d", rh, rf, ch, cf)
	}
	rchain := chainOf(t, root, root.nodes[0])
	cchain := chainOf(t, child, child.nodes[0])
	if b := rchain[stuck+1]; composed.IsPlaceholder(b) || string(b.Header.Producer) != string(root.members[3].ID) {
		t.Fatal("the stuck slot is not m03's normal block")
	}
	_, rrun := checkUnsigned(t, rchain, rh)
	checkPlaceholders(t, rchain)
	if rrun > 2 {
		t.Fatalf("root has %d consecutive placeholders, cap 2", rrun)
	}
	phs, _ := checkUnsigned(t, cchain, ch)
	credited := a.checkSlotCredits(cchain, rchain, ch)
	included := a.checkRootOnce(rchain, rh)
	if included+3 < a.sent-int(nbrK) {
		t.Fatalf("pooled transfers lost: %d of %d included", included, a.sent)
	}
	checkFinalSupport(t, cchain, cf, ch)
	a.checkMembers(0, rchain, rh)
	a.checkMembers(1, cchain, ch)
	t.Logf("root longest placeholder run %d; child %d placeholders, %d crediting; %d of %d transfers included once", rrun, phs, credited, included, a.sent)
	a.replay(1, ch)
}

// Root over the cap, the slot's member never returns: m01 and m02 come back
// (3 of 4 online, the BS2P quorum) and first sync the placeholder chain, so
// m03's slot cannot be filled and the root, its finality and the child (at
// root+K) stay stopped for good. Nothing forks, nothing is credited twice,
// the pooled transfers stay pooled. This is the open liveness gap of the
// cap; a 5/7-authorized substitute is only analyzed, not implemented.
//
// Existing-rule escape, shown for the analysis: the run's placeholders are
// never final (no block follows them), so if m01 and m02 re-produce their
// own missed slots late on the run's parent at the fixed timestamps, the
// normal blocks win the tie, the run resets and m03's slot takes a
// placeholder; both chains then recover (the child rolls back its links to
// the replaced root blocks). A single back-filled slot loses to the longer
// placeholder run.
func TestPlaceholderRootOverCapWithPermanentAbsence(t *testing.T) {
	if testing.Short() {
		t.Skip("PoA shards over the root placeholder cap")
	}
	a := newAbsenceNet(t, 2)
	root, child := a.shards[0], a.shards[1]
	stuck := rootOutage(t, a)
	rf0 := a.finalized(0)
	ch0, cf0 := a.headOf(1), a.childFinal()
	m1, m2 := root.nodes[1], root.nodes[2]
	root.start(m1)
	root.start(m2)
	root.syncAll() // they adopt the placeholder run before producing
	for range 60 {
		a.slot()
	}
	rh, rf, ch, cf := a.headOf(0), a.finalized(0), a.headOf(1), a.childFinal()
	t.Logf("3 of 4 online, m03 gone: root head %d final %d (stuck %d/%d), child head %d final %d (was %d/%d)", rh, rf, stuck, rf0, ch, cf, ch0, cf0)
	if rh != stuck || rf != rf0 || ch != ch0 || cf != cf0 {
		t.Fatal("expected a permanent stop at the first over-cap slot")
	}
	if len(root.heads()) != 1 || len(child.heads()) != 1 {
		t.Fatal("members disagree")
	}
	rchain := chainOf(t, root, root.nodes[0])
	cchain := chainOf(t, child, child.nodes[0])
	a.checkSlotCredits(cchain, rchain, ch)
	included := a.checkRootOnce(rchain, rh)
	t.Logf("stopped: %d of %d transfers included, %d pooled", included, a.sent, len(root.pool))
	a.checkMembers(0, rchain, rh)
	a.checkMembers(1, cchain, ch)

	// One back-filled slot loses to the longer run.
	base := rchain[stuck-2].ID() // the run is stuck-1, stuck
	b1, e := root.produceOn(m1, base)
	if e != nil {
		t.Fatalf("m01 back-fill: %v", e)
	}
	root.syncAll()
	if a.headOf(0) != stuck || root.head(root.nodes[0]).ID() != rchain[stuck].ID() {
		t.Fatal("a single back-filled slot replaced the longer placeholder run")
	}
	// Both run slots back-filled: the tie goes to normal blocks.
	if e = root.deliver(m2, b1); e != nil {
		t.Fatal(e)
	}
	if _, e = root.produceOn(m2, b1.ID()); e != nil {
		t.Fatalf("m02 back-fill: %v", e)
	}
	root.syncAll()
	for range 40 {
		a.slot()
	}
	rh, rf, ch, cf = a.headOf(0), a.finalized(0), a.headOf(1), a.childFinal()
	t.Logf("m01, m02 back-filled their slots: root head %d final %d, child head %d final %d", rh, rf, ch, cf)
	if rh <= stuck+30 || rf+2*8+2 < rh || cf+nbrK+2*8+4 < ch {
		t.Fatalf("no recovery after back-fill: root %d/%d, child %d/%d", rh, rf, ch, cf)
	}
	rchain = chainOf(t, root, root.nodes[0])
	cchain = chainOf(t, child, child.nodes[0])
	for h, who := range map[uint64]int{stuck - 1: 1, stuck: 2} {
		if b := rchain[h]; composed.IsPlaceholder(b) || string(b.Header.Producer) != string(root.members[who].ID) {
			t.Fatalf("root %d is not m%02d's back-filled block", h, who)
		}
	}
	if !composed.IsPlaceholder(rchain[stuck+1]) {
		t.Fatal("m03's slot did not take a placeholder after the run reset")
	}
	_, rrun := checkUnsigned(t, rchain, rh)
	checkPlaceholders(t, rchain)
	checkUnsigned(t, cchain, ch)
	credited := a.checkSlotCredits(cchain, rchain, ch)
	included = a.checkRootOnce(rchain, rh)
	checkFinalSupport(t, cchain, cf, ch)
	a.checkMembers(0, rchain, rh)
	a.checkMembers(1, cchain, ch)
	t.Logf("root longest run %d; child rewinds %v (deepest %d), %d placeholders crediting; %d of %d transfers included once", rrun, child.rewinds, child.deepest, credited, included, a.sent)
	a.replay(1, ch)
}

// addObserver starts a non-member full node of c in group, synced from src.
func (a *absenceNet) addObserver(c *cluster, src *clusterNode, group int, name string) *clusterNode {
	o := &clusterNode{index: 0, dir: filepath.Join(a.t.TempDir(), name), observer: true}
	c.start(o)
	c.sync(src, o)
	o.group = group
	c.nodes = append(c.nodes, o)
	return o
}

// Non-root, the whole member set offline for more than 2048 slots: members
// cannot fill anything, so the child's slots are kept by non-member full
// nodes (observers: no producer identity, never produce or vote), which
// build every slot's placeholder. Two observers in separate partitions build
// the run independently and end on the same head; one restarts from its
// disk mid-way. The run is > 2048 consecutive unsigned placeholders, each
// crediting the root's transfer of its slot; child finality cannot pass the
// last member-signed height. m00–m02 return (m03 never), re-execute the run
// from an observer, and child finality catches up in batches of at most
// Depth anchors.
func TestPlaceholderChildFullOutageObserversFill(t *testing.T) {
	if testing.Short() {
		t.Skip("2100 slots on two PoA shards")
	}
	const outage = 2048 + 52
	a := newAbsenceNet(t, 0)
	child := a.shards[1]
	for range 32 {
		a.slot()
	}
	f0 := a.childFinal()
	if f0 == 0 {
		t.Fatal("no child finality before the outage")
	}
	members := append([]*clusterNode(nil), child.nodes...)
	oa := a.addObserver(child, members[0], 0, "observer-a")
	ob := a.addObserver(child, members[0], 1, "observer-b")
	before := a.headOf(1)
	for _, m := range members {
		child.crash(m)
	}
	// Member-signed support ends at the last pre-outage block of the
	// fourth-to-last distinct signer; placeholders add none.
	cchain := chainOf(t, child, oa)
	signers := map[string]bool{}
	var cap_ uint64
	for h := before; h > 0 && len(signers) < 3; h-- {
		if p := cchain[h].Header.Producer; len(p) != 0 {
			signers[string(p)] = true
			cap_ = h
		}
	}
	for i := range outage {
		if i == outage/2 {
			child.crash(oa)
			a.slot()
			child.start(oa)
		}
		a.slot()
		if f := a.childFinal(); f > cap_ {
			t.Fatalf("child finality %d passed %d with every member offline", f, cap_)
		}
	}
	// Independently built: the same block at every common height (one may
	// trail by the slots its restart cost: the simulated clock stands still
	// within a slot, so a node builds at most one placeholder per slot).
	ha, hb := child.head(oa), child.head(ob)
	ca, cb := chainOf(t, child, oa), chainOf(t, child, ob)
	common := min(ha.Header.Height, hb.Header.Height)
	for h := uint64(0); h <= common; h++ {
		if ca[h].ID() != cb[h].ID() {
			t.Fatalf("independent observers diverged at %d", h)
		}
	}
	if common+4 < max(ha.Header.Height, hb.Header.Height) {
		t.Fatalf("observer heads %d and %d", ha.Header.Height, hb.Header.Height)
	}
	if oa.ph.Built == 0 || ob.ph.Built < outage/2 {
		t.Fatalf("observers built %d and %d placeholders", oa.ph.Built, ob.ph.Built)
	}
	h1, f1 := common, a.childFinal()
	t.Logf("before %d (final %d, last 3-signer %d); all members offline %d slots: observers agree up to %d (heads %d/%d, built %d since restart/%d), final %d; root head %d final %d", before, f0, cap_, outage, h1, ha.Header.Height, hb.Header.Height, oa.ph.Built, ob.ph.Built, f1, a.headOf(0), a.finalized(0))
	ob.group = 0
	child.sync(ob, oa)
	for _, m := range members[:3] {
		child.start(m)
		child.sync(ob, m) // a returning member syncs before it produces
	}
	var maxAdv uint64
	for range 40 {
		maxAdv = max(maxAdv, a.slot())
	}
	h2, f2 := a.headOf(1), a.childFinal()
	t.Logf("m00-m02 back: child head %d final %d (largest single advance %d), root head %d final %d", h2, f2, maxAdv, a.headOf(0), a.finalized(0))
	if f2 <= h1 || f2+nbrK+2*8+4 < h2 || maxAdv > 2048 {
		t.Fatalf("child finality did not catch up in batches: %d at head %d (advance %d)", f2, h2, maxAdv)
	}
	cchain = chainOf(t, child, members[0])
	rchain := chainOf(t, a.shards[0], a.shards[0].nodes[0])
	top := h2
	phs, run := checkUnsigned(t, cchain, top)
	if run <= 2048 {
		t.Fatalf("longest placeholder run %d, want > 2048", run)
	}
	credited := a.checkSlotCredits(cchain, rchain, top)
	included := a.checkRootOnce(rchain, a.headOf(0))
	checkFinalSupport(t, cchain, f2, top)
	a.checkMembers(1, cchain, top) // members, both observers
	a.checkMembers(0, rchain, a.headOf(0))
	t.Logf("child: %d placeholders, longest run %d, %d crediting; root: %d of %d transfers included once", phs, run, credited, included, a.sent)
	a.replay(1, top)
}

// Non-root, the whole shard down with no node of it running: nobody can
// build its slots (root members hold neither the child's state nor its
// rule's local view), so the child head stops and the root, which needs the
// child's reference at h-K, waits at child head + K. A returning member
// then builds the other members' missed slots as placeholders and its own
// as normal blocks; both chains move again.
func TestPlaceholderChildFullOutageNobodyFills(t *testing.T) {
	if testing.Short() {
		t.Skip("PoA shards with the child down")
	}
	a := newAbsenceNet(t, 0)
	child := a.shards[1]
	for range 32 {
		a.slot()
	}
	ch := a.headOf(1)
	for _, m := range child.nodes {
		child.crash(m)
	}
	for range 20 {
		a.transfer()
		a.sent++
		a.step()
	}
	rh := a.headOf(0)
	t.Logf("child down at %d: root head %d after 20 slots", ch, rh)
	if rh > ch+nbrK {
		t.Fatalf("root head %d beyond child %d + K", rh, ch)
	}
	child.start(child.nodes[0])
	for range 20 {
		a.slot()
	}
	ch2 := a.headOf(1)
	cchain := chainOf(t, child, child.nodes[0])
	phs, _ := checkUnsigned(t, cchain, ch2)
	t.Logf("m00 back: child head %d (%d placeholders built by m00), root head %d", ch2, child.nodes[0].ph.Built, a.headOf(0))
	if ch2 <= ch || phs == 0 || a.headOf(0) <= rh {
		t.Fatal("no progress after a member returned")
	}
	for h := ch + 1; h <= ch2; h++ {
		b := cchain[h]
		own := Proposer(h, 0, 4) == 0
		if own == composed.IsPlaceholder(b) {
			t.Fatalf("height %d: own slot %v, placeholder %v", h, own, composed.IsPlaceholder(b))
		}
	}
	a.checkSlotCredits(cchain, chainOf(t, a.shards[0], a.shards[0].nodes[0]), ch2)
}

// Root over the cap, back-fill by the run's last member alone: m03 (the
// over-cap slot's member) is gone for good; m02 returns, syncs the run and
// re-produces its own slot (the run's last) on the run's first placeholder
// at the fixed timestamp. The same height as the placeholder run, the tie
// goes to the normal block, the run shrinks to 1 and m03's slot takes a
// placeholder: the root moves again. (A back-fill by m01, the run's first
// slot, is one height short and loses: TestPlaceholderRootOverCapWithPermanentAbsence.)
// Nodes do not do this by themselves today (they adopt the run and wait).
func TestPlaceholderRootOverCapLastRunMemberBackfills(t *testing.T) {
	if testing.Short() {
		t.Skip("PoA shards over the root placeholder cap")
	}
	a := newAbsenceNet(t, 2)
	root, child := a.shards[0], a.shards[1]
	stuck := rootOutage(t, a)
	m1, m2 := root.nodes[1], root.nodes[2]
	root.start(m1)
	root.start(m2)
	root.syncAll()
	for range 10 {
		a.slot()
	}
	if a.headOf(0) != stuck {
		t.Fatal("root moved without a back-fill")
	}
	rchain := chainOf(t, root, root.nodes[0])
	if _, e := root.produceOn(m2, rchain[stuck-1].ID()); e != nil {
		t.Fatalf("m02 back-fill: %v", e)
	}
	root.syncAll()
	for range 40 {
		a.slot()
	}
	rh, rf, ch, cf := a.headOf(0), a.finalized(0), a.headOf(1), a.childFinal()
	t.Logf("m02 back-filled %d: root head %d final %d, child head %d final %d", stuck, rh, rf, ch, cf)
	if rh <= stuck+30 || rf+2*8+2 < rh || cf+nbrK+2*8+4 < ch {
		t.Fatalf("no recovery: root %d/%d, child %d/%d", rh, rf, ch, cf)
	}
	rchain = chainOf(t, root, root.nodes[0])
	cchain := chainOf(t, child, child.nodes[0])
	if !composed.IsPlaceholder(rchain[stuck-1]) || composed.IsPlaceholder(rchain[stuck]) || string(rchain[stuck].Header.Producer) != string(root.members[2].ID) || !composed.IsPlaceholder(rchain[stuck+1]) {
		t.Fatal("want m01's placeholder, m02's back-filled block, then a placeholder in m03's slot")
	}
	_, rrun := checkUnsigned(t, rchain, rh)
	checkPlaceholders(t, rchain)
	credited := a.checkSlotCredits(cchain, rchain, ch)
	included := a.checkRootOnce(rchain, rh)
	a.checkMembers(0, rchain, rh)
	a.checkMembers(1, cchain, ch)
	t.Logf("root longest run %d; child rewinds %v; %d placeholders crediting; %d of %d transfers included once", rrun, child.rewinds, credited, included, a.sent)
	a.replay(1, ch)
}
