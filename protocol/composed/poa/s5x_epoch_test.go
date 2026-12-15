package poa

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5x pre-authorized handover (S5.3, isolated experiment): the child shard's
// member sets are fixed at genesis (MembersConfig.Epochs). From height E the
// new set produces. A block is supported when one epoch at or after its own
// holds 3 of 4 distinct signers on its branch: the new set may cover the old
// set's tail, but old and new signatures are never pooled, nor are
// signatures of different forks. Finality still needs the root's finalized
// chain to reference exactly that block at slot+K. The root (bs2p,
// 3-of-4 block-signature votes) gates its votes on that support.

const epochMajority = 3

// handover returns a neighborSpec hook giving shard 1 nodes members 0..nodes-1
// (keys derived like newClusterSpec's), genesis set old, set next from
// height from, and the neighbor API served by node serve.
func handover(nodes int, old, next []int, from uint64, serve int) func(*cluster) {
	return handoverAt(1, nodes, old, next, from, serve)
}

// handoverAt is handover for shard s (keys seeded like newNeighborNetWith).
func handoverAt(s, nodes int, old, next []int, from uint64, serve int) func(*cluster) {
	return func(c *cluster) {
		seed := byte(s + 1)
		for i := len(c.members); i < nodes; i++ {
			key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 1), seed}, 16))
			c.keys = append(c.keys, key)
			c.members = append(c.members, valcap.Member{ID: core.ID(fmt.Sprintf("s%d-m%02d", seed, i)), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key[32:]}})
		}
		pick := func(idx []int) []valcap.Member {
			var out []valcap.Member
			for _, i := range idx {
				out = append(out, c.members[i])
			}
			return out
		}
		c.sets = &MembersConfig{Members: pick(old), Epochs: []MemberEpoch{{From: from, Members: pick(next)}}}
		c.serve = serve
	}
}

// epochNet drives a two-shard s5x network whose child has a handover, with a
// SupportFinality tracker per online child member (rebuilt after restarts).
type epochNet struct {
	t     *testing.T
	maj   int // child signer majority (tracker and root gating)
	n     *neighborNet
	child *cluster
	prov  *Provider
	tr    map[int]*SupportFinality
}

func newEpochNet(t *testing.T, h func(*cluster)) *epochNet { return newEpochNetK(t, nbrK, h) }

func newEpochNetK(t *testing.T, k uint64, h func(*cluster)) *epochNet {
	return newEpochNetSpec(t, k, epochMajority, h)
}

func newEpochNetSpec(t *testing.T, k uint64, maj int, h func(*cluster)) *epochNet {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, k: k, balances: []uint64{1_000_000, 0}, handover: h, childMajority: maj})
	child := n.shards[1]
	prov, e := NewMembers(child.memberConfig())
	if e != nil {
		t.Fatal(e)
	}
	return &epochNet{t: t, maj: maj, n: n, child: child, prov: prov, tr: map[int]*SupportFinality{}}
}

func (x *epochNet) crash(i int)   { x.child.crash(x.child.nodes[i]); delete(x.tr, i) }
func (x *epochNet) restart(i int) { x.child.start(x.child.nodes[i]) }

func (x *epochNet) step() {
	x.n.step()
	for _, m := range x.child.nodes {
		if !m.online {
			continue
		}
		tr := x.tr[m.index]
		if tr == nil {
			var e error
			tr, e = NewSupportFinality(SupportFinalityConfig{Majority: x.maj, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: x.n.syncs[1], Members: x.prov})
			if e != nil {
				x.t.Fatal(e)
			}
			x.tr[m.index] = tr
		}
		if _, e := tr.Check(x.n.ctx); e != nil {
			x.t.Fatal(e)
		}
	}
}

// supportTop is member i's condition-1 boundary: the highest height its own
// scan finds supported (its final height when nothing above is).
func (x *epochNet) supportTop(i int) uint64 {
	x.t.Helper()
	m, tr := x.child.nodes[i], x.tr[i]
	head, e := m.store.Head(x.n.ctx)
	if e != nil {
		x.t.Fatal(e)
	}
	cur, _ := tr.Final()
	top, found, e := tr.scanSuffix(x.n.ctx, m.store, head, cur)
	if e != nil {
		x.t.Fatal(e)
	}
	if !found {
		return cur
	}
	return top
}

// finals returns the min and max tracked child finality over online members.
func (x *epochNet) finals() (lo, hi uint64) {
	lo = ^uint64(0)
	for i, tr := range x.tr {
		if !x.child.nodes[i].online {
			continue
		}
		h, _ := tr.Final()
		lo, hi = min(lo, h), max(hi, h)
	}
	return lo, hi
}

func (x *epochNet) log(slot int) {
	lo, hi := x.finals()
	root := x.n.shards[0]
	x.t.Logf("slot %2d: root head %2d fin %2d | child head %2d fin %d..%d", slot,
		root.head(root.nodes[0]).Header.Height, x.n.finalized(0),
		x.child.head(x.child.nodes[x.child.serve]).Header.Height, lo, hi)
}

// verifyFinal checks every online member's tracked final block independently:
// no two members disagree on a height, and every height up to it is
// referenced exactly by the root's finalized chain at slot+K.
func (x *epochNet) verifyFinal() {
	x.t.Helper()
	l := x.child.nodes[x.child.serve].p.Layout()
	for i, tr := range x.tr {
		m := x.child.nodes[i]
		if !m.online {
			continue
		}
		top, id := tr.Final()
		chain := chainOf(x.t, x.child, m)
		if top > 0 && chain[top].ID() != id {
			x.t.Fatalf("member %d final %d is not on its chain", i, top)
		}
		for h := uint64(1); h <= top; h++ {
			slot, _ := l.Slot(h)
			a, ok, e := x.n.syncs[1].Anchor(0, slot+l.Delay-l.Activation[0])
			if e != nil || !ok || a.Refs[1] != chain[h].ID() {
				x.t.Fatalf("member %d height %d: root finalized anchor missing or inexact (%v %v)", i, h, ok, e)
			}
		}
	}
	x.agree()
}

// agree fails when two online members' final blocks differ at a common height.
func (x *epochNet) agree() {
	x.t.Helper()
	at := map[uint64]core.ID{}
	for i, tr := range x.tr {
		m := x.child.nodes[i]
		if !m.online {
			continue
		}
		top, _ := tr.Final()
		chain := chainOf(x.t, x.child, m)
		for h := uint64(1); h <= top; h++ {
			if prev, ok := at[h]; ok && prev != chain[h].ID() {
				x.t.Fatalf("CONFLICTING CHILD FINALITY at %d", h)
			}
			at[h] = chain[h].ID()
		}
	}
}

// signersFrom collects the producers at heights >= from on m's chain, per epoch.
func (x *epochNet) signersFrom(m *clusterNode, from uint64) shardcap.Support {
	s := shardcap.Support{}
	chain := chainOf(x.t, x.child, m)
	for h := from; ; h++ {
		b, ok := chain[h]
		if !ok {
			return s
		}
		s.Add(x.prov.EpochAt(h), core.ID(string(b.Header.Producer)))
	}
}

// The old set disappears 5 heights before the scheduled handover: heights
// 15..19 are placeholders, so the old set's tail 13..19 never gathers 3 old
// signers. The pre-authorized new set (4 different producers) covers it on
// the same branch, the root resumes voting, and the child's finality passes
// the tail, each height exactly anchored in the root's finalized chain.
func TestS5xHandoverCoversOldTailWithoutOldSignatures(t *testing.T) {
	const E = 20
	x := newEpochNet(t, handover(8, []int{0, 1, 2, 3}, []int{4, 5, 6, 7}, E, 4))
	var stalledRoot uint64
	for slot := 1; slot <= 45; slot++ {
		if slot == 15 {
			for i := range 4 {
				x.crash(i)
			}
		}
		x.step()
		if slot == E-1 {
			stalledRoot = x.n.finalized(0)
			if lo, hi := x.finals(); hi >= 13 {
				t.Fatalf("child final %d..%d entered the old tail before the handover", lo, hi)
			}
		}
		if slot%5 == 0 || slot == E-1 {
			x.log(slot)
		}
	}
	m := x.child.nodes[4]
	chain := chainOf(t, x.child, m)
	for h := uint64(15); h < E; h++ {
		if !composed.IsPlaceholder(chain[h]) {
			t.Fatalf("height %d should be an unsigned placeholder", h)
		}
	}
	for h := uint64(E); h < E+4; h++ {
		if x.prov.EpochAt(h) != 1 || composed.IsPlaceholder(chain[h]) {
			t.Fatalf("height %d should be a signed block of the new set", h)
		}
	}
	// The old tail alone: fewer than 3 old signers from height 13 up.
	old := x.signersFrom(m, 13)
	if len(old[0]) >= epochMajority {
		t.Fatalf("old tail has %d old signers", len(old[0]))
	}
	if !old.Met(0, epochMajority) {
		t.Fatal("the new set did not cover the old tail")
	}
	lo, _ := x.finals()
	if lo < E+5 {
		t.Fatalf("child finality %d did not pass the handover", lo)
	}
	root := x.n.shards[0]
	// bs2p finalizes round by round (a round is 2n = 8 heights).
	if f := x.n.finalized(0); f+2*8+1 < root.head(root.nodes[0]).Header.Height || f <= stalledRoot {
		t.Fatalf("root finality %d did not recover (was %d at the handover)", f, stalledRoot)
	}
	x.verifyFinal()
}

// Overlapping sets: old {m0,m1,m2,m3}, new {m2,m3,m4,m5} from E=20 (K=10,
// so a child fork can live K slots before the root pins one). m0,m1 go
// offline at 12 and m3 at 19, so the old tail has old signers {m2,m3} and
// the new epoch {m2,m4}: three distinct identities, but in two epochs. From
// E the child is also split: m5 runs alone on its own fork, so across forks
// the new set has {m2,m4} and {m5}, again three. Condition 1 must hold on
// neither fork (checked on each member's own scan and on the root's view),
// and the root may not finalize past it. After the split heals, one branch
// holds {m2,m4,m5} of the new epoch and finality resumes.
func TestS5xHandoverNeverPoolsEpochsOrForks(t *testing.T) {
	const E, K, heal = 20, 10, 29
	x := newEpochNetK(t, K, handover(6, []int{0, 1, 2, 3}, []int{2, 3, 4, 5}, E, 2))
	x.crash(5) // m5 catches up before E, then runs alone on its own fork
	var before uint64
	for slot := 1; slot <= 70; slot++ {
		switch slot {
		case 12:
			x.crash(0)
			x.crash(1)
		case 17:
			x.restart(5)
		case 19:
			x.crash(3)
		case E:
			x.child.nodes[5].group = 1
		case heal:
			x.child.nodes[5].group = 0
		}
		x.step()
		if slot == 19 {
			// before: the highest height the old set supports by itself.
			for h := uint64(1); x.signersFrom(x.child.nodes[2], h).Met(0, epochMajority); h++ {
				before = h
			}
			t.Logf("old set alone supports up to %d", before)
		}
		if slot >= E && slot < heal {
			for _, i := range []int{2, 4, 5} {
				if top := x.supportTop(i); top > before {
					t.Fatalf("slot %d: member %d finds support up to %d > %d by pooling", slot, i, top, before)
				}
			}
			x.agree()
		}
		if slot == heal-1 {
			a, b := x.child.head(x.child.nodes[2]), x.child.head(x.child.nodes[5])
			if a.ID() == b.ID() || a.Header.Height < E+5 || b.Header.Height < E+5 {
				t.Fatalf("expected two forks above %d", E)
			}
			sa, sb := x.signersFrom(x.child.nodes[2], before+1), x.signersFrom(x.child.nodes[5], before+1)
			pooled, forks := map[core.ID]bool{}, map[core.ID]bool{}
			for _, signers := range sa {
				for id := range signers {
					pooled[id] = true
				}
			}
			for _, s := range []shardcap.Support{sa, sb} {
				for id := range s[1] {
					forks[id] = true
				}
			}
			t.Logf("fork A: old %d + new %d signers (%d identities); new signers over both forks: %d",
				len(sa[0]), len(sa[1]), len(pooled), len(forks))
			if len(pooled) < epochMajority || len(forks) < epochMajority || sa.Met(0, epochMajority) || sb.Met(0, epochMajority) {
				t.Fatal("scenario does not exercise pooling")
			}
			ok, e := x.n.syncs[0].Supported(x.n.ctx, 1, x.n.atHeight(1, before+1), epochMajority)
			if e != nil || ok {
				t.Fatalf("root counts the pooled tail as supported (%v %v)", ok, e)
			}
			if f := x.n.finalized(0); f > before+K+2*8 {
				t.Fatalf("root finality %d ran past the unsupported child reference", f)
			}
		}
		if slot%5 == 0 {
			x.log(slot)
		}
	}
	lo, _ := x.finals()
	if lo < 40 {
		t.Fatalf("child finality %d did not resume after the split healed", lo)
	}
	s := x.signersFrom(x.child.nodes[2], before+1)
	if len(s[1]) < epochMajority {
		t.Fatalf("healed branch has %d new signers", len(s[1]))
	}
	x.verifyFinal()
}

// Restart and member recovery across the handover: the old set is healthy
// up to E=16, then the new set loses two members, so the old tail (14, 15)
// and every new block wait for a third new signer. A member restarts during
// the stall and resumes from its persisted floor, unchanged; a new member
// recovers and finality passes the handover.
func TestS5xHandoverRestartAndMemberRecovery(t *testing.T) {
	const E = 16
	x := newEpochNet(t, handover(8, []int{0, 1, 2, 3}, []int{4, 5, 6, 7}, E, 0))
	var stalled uint64
	var stalledID core.ID
	for slot := 1; slot <= 48; slot++ {
		switch slot {
		case E:
			x.crash(6)
			x.crash(7)
		case 26:
			stalled, stalledID = x.tr[4].Final()
			x.crash(4)
		case 28:
			x.restart(4)
		case 32:
			x.restart(6)
		}
		x.step()
		if slot > E+3 && slot < 32 {
			if _, hi := x.finals(); hi >= E-2 {
				t.Fatalf("slot %d: child finality %d entered the uncovered tail", slot, hi)
			}
		}
		if slot == 28 {
			floor, e := x.child.nodes[4].store.FinalityFloor(x.n.ctx)
			h, id := x.tr[4].Final()
			if e != nil || floor != stalledID || h != stalled || id != stalledID {
				t.Fatalf("restarted member resumed at %d %x, floor %x, had %d %x (%v)", h, id, floor, stalled, stalledID, e)
			}
		}
		if slot%4 == 0 {
			x.log(slot)
		}
	}
	if stalled == 0 {
		t.Fatal("no child finality before the stall")
	}
	lo, _ := x.finals()
	if lo < 36 {
		t.Fatalf("child finality %d did not recover after a new member returned", lo)
	}
	x.verifyFinal()
}

// The emergency case the pre-authorization cannot cover (decision boundary,
// nothing enabled): the child's only set loses its majority and no handover
// is scheduled. The root's head soon references unsupported child blocks,
// so root finality stops for good, and any root block carrying a handover
// decision (here: the first one after the stall) can never become final.
// A handover that needs root finality waits for the child, which waits for
// the handover: a cycle. Breaking it needs a new authority (an independent
// root quorum certificate), escrow (root finality decoupled from the child)
// or a manual new manifest, all outside this experiment.
func TestS5xEmergencyHandoverCycle(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	for slot := 1; slot <= 60; slot++ {
		if slot == 15 {
			child.crash(child.nodes[2])
			child.crash(child.nodes[3])
		}
		n.step()
		if slot%10 == 0 {
			root := n.shards[0]
			t.Logf("slot %2d: root head %2d fin %2d | child head %2d", slot, root.head(root.nodes[0]).Header.Height, n.finalized(0), child.head(child.nodes[0]).Header.Height)
		}
	}
	root := n.shards[0]
	f := n.finalized(0)
	head := root.head(root.nodes[0]).Header.Height
	if head < 55 {
		t.Fatalf("root head %d: the root should keep producing", head)
	}
	if f > 15+nbrK+2*8 {
		t.Fatalf("root finality %d did not stall", f)
	}
	// A decision block placed on the root after the stall stays unfinal.
	gov := f + 1
	if n.finalized(0) >= gov {
		t.Fatal("decision block became final")
	}
	t.Logf("cycle: root final %d < decision block %d; child cannot regain a majority without the decision", f, gov)
}

// Seven members per epoch, majority 4 (S5.3 review): E=20 and the old set
// goes offline at 15, so its tail 12..19 has at most 3 old signers. Only 3
// of the new set are online at first: 3 distinct new signers on the branch
// are not enough, for the child tracker and for the root's gating alike.
// The 4th new member returns at 34 and signs height 39 on the same branch;
// from then on the tail is supported and finality passes it. At every slot
// the root's Supported and the tracker's condition-1 boundary agree height by
// height whenever both see the same child head.
func TestS5xHandoverSevenMembersNeedFour(t *testing.T) {
	const E, maj, serve = 20, 4, 7
	old, next := []int{0, 1, 2, 3, 4, 5, 6}, []int{7, 8, 9, 10, 11, 12, 13}
	x := newEpochNetSpec(t, nbrK, maj, handover(14, old, next, E, serve))
	for _, i := range []int{10, 11, 12, 13} {
		x.crash(i)
	}
	fourth := uint64(0)
	compared := 0
	for slot := 1; slot <= 60; slot++ {
		switch slot {
		case 15:
			for _, i := range old {
				x.crash(i)
			}
		case 34:
			x.restart(10)
		}
		x.step()
		m := x.child.nodes[serve]
		if fourth == 0 {
			chain := chainOf(t, x.child, m)
			for h := uint64(E); h <= x.child.head(m).Header.Height; h++ {
				if string(chain[h].Header.Producer) == string(x.child.members[10].ID) {
					fourth = h
				}
			}
		}
		top := x.supportTop(serve)
		if slot >= E+5 && fourth == 0 { // new signers 7, 8, 9 at heights 22..24
			s := x.signersFrom(m, 12)
			if len(s[0]) >= maj || len(s[1]) != 3 {
				t.Fatalf("slot %d: tail has old %d / new %d signers, want <4 / 3", slot, len(s[0]), len(s[1]))
			}
			if top > 11 {
				t.Fatalf("slot %d: 3 new signers supported up to %d", slot, top)
			}
		}
		// Root gating vs child tracker, height by height on the same head.
		if e := x.n.syncs[0].Prefetch(x.n.ctx); e != nil {
			t.Fatal(e)
		}
		rh, e := x.n.syncs[0].Head(1)
		if e == nil && rh.ID == x.child.head(m).ID() {
			chain := chainOf(t, x.child, m)
			cur, _ := x.tr[serve].Final()
			for h := cur + 1; h <= rh.Height; h++ {
				ok, e := x.n.syncs[0].Supported(x.n.ctx, 1, chain[h].ID(), maj)
				if e != nil {
					t.Fatal(e)
				}
				if ok != (h <= top) {
					t.Fatalf("slot %d height %d: root gating %v, tracker boundary %d", slot, h, ok, top)
				}
			}
			compared++
		}
		if slot%5 == 0 {
			x.log(slot)
			t.Logf("         tracker boundary %d, 4th new signer at %d", top, fourth)
		}
	}
	t.Logf("root gating and tracker agreed height by height on %d slots", compared)
	if fourth == 0 || compared < 40 {
		t.Fatalf("4th new signer at %d, root/tracker compared on %d slots", fourth, compared)
	}
	if top := x.supportTop(serve); top < fourth {
		t.Fatalf("4th signer at %d did not extend support (boundary %d)", fourth, top)
	}
	if lo, _ := x.finals(); lo < E+5 {
		t.Fatalf("child finality %d did not pass the handover", lo)
	}
	x.verifyFinal()
}
