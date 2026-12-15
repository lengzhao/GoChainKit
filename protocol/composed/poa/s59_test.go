package poa

// S5.9 (isolated experiment, docs/sharding/s5-direct-neighbors.md): a child
// confirms its direct parent's anchor only from the parent's own signed
// declarations — 4 of 7 distinct same-epoch producers on one branch whose
// claimed final prefix covers the exact anchor. Four shards, 7 members each:
// root C = 0 (BS2P, 5/7), middle B = 1, leaf A = 3, idle D = 2. A's neighbor
// server serves only B, and every request is logged.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// requestLog counts neighbor API requests by target shard.
type requestLog struct {
	mu      sync.Mutex
	byShard map[uint32]int
	bytes   map[uint32]int
}

type countingWriter struct {
	http.ResponseWriter
	n int
}

func (w *countingWriter) Write(b []byte) (int, error) {
	n, e := w.ResponseWriter.Write(b)
	w.n += n
	return n, e
}

func (l *requestLog) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &countingWriter{ResponseWriter: w}
		h.ServeHTTP(cw, r)
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		shard := ^uint32(0)
		if len(parts) > 2 && parts[1] == "shards" {
			if v, e := strconv.ParseUint(parts[2], 10, 32); e == nil {
				shard = uint32(v)
			}
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.byShard == nil {
			l.byShard, l.bytes = map[uint32]int{}, map[uint32]int{}
		}
		l.byShard[shard]++
		l.bytes[shard] += cw.n
	})
}

func (l *requestLog) snapshot() (map[uint32]int, map[uint32]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, b := map[uint32]int{}, map[uint32]int{}
	for k, v := range l.byShard {
		a[k] = v
	}
	for k, v := range l.bytes {
		b[k] = v
	}
	return a, b
}

const (
	s9C, s9B, s9D, s9A = 0, 1, 2, 3
	s9K                = 10
	s9Need             = 4
)

var s9Parent = map[int]uint32{s9B: s9C, s9D: s9C, s9A: s9B}

// claimNet drives the network with one S5.9 tracker per online non-root
// member (rebuilt on the reopened ledger after a restart).
type claimNet struct {
	t *testing.T
	n *neighborNet
	// paused members keep their tracker (and so their declarations) frozen.
	paused map[*clusterNode]bool
	// noTrack skips whole shards' trackers (parent-never-waits check).
	noTrack map[int]bool
	tr      map[*clusterNode]*SupportFinality
	// final[s][h] is every block any member found final at h (safety).
	final map[int]map[uint64]core.ID
	// finalAt[s][h] is the first slot at which some member had h final.
	finalAt map[int]map[uint64]uint64
	slot    uint64
}

func newClaimNet(t *testing.T) *claimNet {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, claims: true, k: s9K, shards: 4, members: 7, childMajority: s9Need,
		balances: []uint64{0, 0, 0, 0}})
	x := &claimNet{t: t, n: n, paused: map[*clusterNode]bool{}, noTrack: map[int]bool{}, tr: map[*clusterNode]*SupportFinality{},
		final: map[int]map[uint64]core.ID{}, finalAt: map[int]map[uint64]uint64{}}
	for s := range 4 {
		x.final[s], x.finalAt[s] = map[uint64]core.ID{}, map[uint64]uint64{}
	}
	return x
}

func (x *claimNet) step() {
	x.t.Helper()
	x.slot++
	x.n.step()
	ctx := x.n.ctx
	for _, s := range []int{s9B, s9D, s9A} {
		if x.noTrack[s] {
			continue
		}
		c := x.n.shards[s]
		for _, m := range c.nodes {
			if !m.online || x.paused[m] {
				continue
			}
			tr := x.tr[m]
			if tr == nil || tr.d.Ledger != m.store {
				var e error
				if tr, e = NewSupportFinality(SupportFinalityConfig{Majority: s9Need, Parent: s9Parent[s], Declarations: s9Need},
					SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: x.n.syncs[s]}); e != nil {
					x.t.Fatal(e)
				}
				x.tr[m] = tr
			}
			if _, e := tr.Check(ctx); e != nil {
				x.t.Fatalf("slot %d shard %d m%d: %v", x.slot, s, m.index, e)
			}
			if tr.Conflict != nil {
				x.t.Fatalf("slot %d shard %d m%d isolation alarm: %v", x.slot, s, m.index, tr.Conflict)
			}
			x.record(s, m, tr)
		}
	}
	C := x.n.shards[s9C]
	for _, m := range C.nodes {
		if !m.online {
			continue
		}
		f, e := C.finality(C.head(m))
		if e != nil {
			x.t.Fatal(e)
		}
		// record the root's final chain down to the last record
		for cur, h := core.ID(string(f.Finalized.ID)), f.Finalized.Height; h > 0; h-- {
			if _, ok := x.final[s9C][h]; ok {
				x.note(s9C, h, cur)
				break
			}
			x.note(s9C, h, cur)
			cur = core.ID(string(C.block(m, cur).Header.Parent))
		}
	}
}

func (x *claimNet) note(s int, h uint64, id core.ID) {
	if h == 0 {
		return
	}
	if prior, ok := x.final[s][h]; ok && prior != id {
		x.t.Fatalf("slot %d: shard %d CONFLICTING FINALITY at %d", x.slot, s, h)
	}
	if _, ok := x.final[s][h]; !ok {
		x.final[s][h] = id
		x.finalAt[s][h] = x.slot
	}
}

// record notes the member's whole final chain down to the last record.
func (x *claimNet) record(s int, m *clusterNode, tr *SupportFinality) {
	h, id := tr.Final()
	for cur, hh := id, h; hh > 0; {
		if prior, ok := x.final[s][hh]; ok {
			if prior != cur {
				x.t.Fatalf("slot %d: shard %d CONFLICTING FINALITY at %d (m%d)", x.slot, s, hh, m.index)
			}
			break
		}
		x.note(s, hh, cur)
		b := x.n.shards[s].block(m, cur)
		cur, hh = core.ID(string(b.Header.Parent)), hh-1
	}
}

// finals returns the lowest and highest tracked final over online members.
func (x *claimNet) finals(s int) (lo, hi uint64) {
	lo = ^uint64(0)
	for _, m := range x.n.shards[s].nodes {
		tr := x.tr[m]
		if !m.online || tr == nil {
			continue
		}
		h, _ := tr.Final()
		lo, hi = min(lo, h), max(hi, h)
	}
	if lo > hi {
		lo = 0
	}
	return lo, hi
}

func (x *claimNet) rootFinal() uint64 {
	C := x.n.shards[s9C]
	f, e := C.finality(C.head(C.online()))
	if e != nil {
		x.t.Fatal(e)
	}
	return f.Finalized.Height
}

// declared is shard s's view of its parent: the highest declared height and
// the highest supported (S) one on the parent's canonical chain.
func (x *claimNet) declared(s int) uint64 {
	p := s9Parent[s]
	var top uint64
	for h := uint64(1); ; h++ {
		_, t, ok, e := x.n.syncs[s].Declared(p, h, s9Need)
		if e != nil {
			x.t.Fatal(e)
		}
		if !ok {
			return top
		}
		top = t.Height
		h = top
	}
}

// claims lists the declared heights of shard s's canonical blocks as seen
// by member m: (producer, claim height) per height; placeholders have none.
type claimRow struct {
	producer string
	claim    uint64
	size     int // bytes the claim adds to the header
}

func (x *claimNet) claims(s int, m *clusterNode) []claimRow {
	c := x.n.shards[s]
	chain := chainOf(x.t, c, m)
	out := make([]claimRow, len(chain))
	for h, b := range chain {
		if h == 0 {
			continue
		}
		cl, e := Claim(b)
		if e != nil {
			x.t.Fatal(e)
		}
		r := claimRow{producer: string(b.Header.Producer)}
		if cl != nil {
			r.claim = cl.Height
			no, e := withClaim(b.Header.Finality, nil)
			if e != nil {
				x.t.Fatal(e)
			}
			r.size = len(b.Header.Finality) - len(no)
		}
		out[h] = r
	}
	return out
}

func lags(x *claimNet, s int, from, to uint64) (median, worst uint64, n int) {
	var ls []uint64
	for h := from; h <= to; h++ {
		at, ok := x.finalAt[s][h]
		if !ok {
			continue
		}
		ls = append(ls, at-h)
	}
	if len(ls) == 0 {
		return 0, 0, 0
	}
	slices.Sort(ls)
	return ls[len(ls)/2], ls[len(ls)-1], len(ls)
}

// TestS59DirectParentDeclarationsThreeLevels: C→B→A under healthy
// operation plus member restarts. A confirms B's anchors only from B's
// declarations and B confirms C's only from C's; A never contacts C;
// declarations cost no extra signature; support always runs ahead of
// declarations (support alone never makes a parent anchor final).
func TestS59DirectParentDeclarationsThreeLevels(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	x := newClaimNet(t)
	B, A := x.n.shards[s9B], x.n.shards[s9A]
	supportAhead := 0
	var beforeB, beforeA uint64
	var beforeBID, beforeAID core.ID
	for x.slot < 90 {
		switch x.slot {
		case 40: // crash one member of B and of A
			beforeB, beforeBID = x.tr[B.nodes[2]].Final()
			beforeA, beforeAID = x.tr[A.nodes[2]].Final()
			B.crash(B.nodes[2])
			A.crash(A.nodes[2])
		case 50:
			B.start(B.nodes[2])
			A.start(A.nodes[2])
		}
		x.step()
		if x.slot == 51 {
			// Restart resumes from the persisted floor, not a suffix.
			for _, c := range []struct {
				s  int
				m  *clusterNode
				h  uint64
				id core.ID
			}{{s9B, B.nodes[2], beforeB, beforeBID}, {s9A, A.nodes[2], beforeA, beforeAID}} {
				h, _ := x.tr[c.m].Final()
				if h < c.h || x.final[c.s][c.h] != c.id {
					t.Fatalf("shard %d m2 restarted at %d below its floor %d", c.s, h, c.h)
				}
			}
		}
		// Support (S) of B as A sees it vs B's declarations (D).
		if x.slot%10 == 0 {
			d := x.declared(s9A)
			bh := B.head(B.online())
			if d < bh.Header.Height-1 {
				supportAhead++
			}
			t.Logf("slot %d: C final %d | B final %v declared-to-A %d | A final %v | B head %d", x.slot, x.rootFinal(), fmtFinals(x, s9B), d, fmtFinals(x, s9A), bh.Header.Height)
		}
	}
	cLo := x.rootFinal()
	bLo, _ := x.finals(s9B)
	aLo, _ := x.finals(s9A)
	if cLo < 60 || bLo < 50 || aLo < 40 {
		t.Fatalf("finality C %d B %d A %d, want progress at every level", cLo, bLo, aLo)
	}
	if supportAhead == 0 {
		t.Fatal("declarations never lagged the supported head: support and declaration not distinguished")
	}
	// Every A final block's anchor is declared by 4 distinct B signers.
	rows := x.claims(s9B, B.nodes[0])
	for h := uint64(1); h <= aLo; h++ {
		anchor := h + s9K
		signers := map[string]bool{}
		for _, r := range rows[anchor+1:] {
			if r.producer != "" && r.claim >= anchor {
				signers[r.producer] = true
			}
		}
		if len(signers) < s9Need {
			t.Fatalf("A%d final but anchor B%d declared by %d signers", h, anchor, len(signers))
		}
	}
	// Remote access: A asked only B, B only C and A, never A→C.
	for s, want := range map[int][]uint32{s9A: {s9B}, s9B: {s9C, s9A}} {
		got, bytes := x.n.served[s].snapshot()
		var keys []uint32
		for k := range got {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		slices.Sort(want)
		if !slices.Equal(keys, want) {
			t.Fatalf("shard %d requested shards %v, want only %v", s, keys, want)
		}
		t.Logf("shard %d remote requests %v, response bytes %v", s, got, bytes)
	}
	// Cost: declarations ride in existing signatures.
	var claimBytes, claimed, repeated, unsigned int
	var prev uint64
	for _, r := range rows[1:] {
		switch {
		case r.producer == "":
			unsigned++
		case r.size > 0:
			claimed++
			claimBytes += r.size
			if r.claim == prev {
				repeated++
			}
			prev = r.claim
		}
	}
	t.Logf("B: %d signed blocks with claims (+%d header bytes total, %.1f per block, 0 extra signatures), %d repeated an older claim, %d unsigned", claimed, claimBytes, float64(claimBytes)/float64(max(claimed, 1)), repeated, unsigned)
	for _, s := range []int{s9C, s9B, s9A} {
		md, w, n := lags(x, s, 1, 70)
		t.Logf("shard %d: confirmation lag (slots from block to first final) median %d worst %d over %d heights", s, md, w, n)
	}
}

func fmtFinals(x *claimNet, s int) string {
	lo, hi := x.finals(s)
	return fmt.Sprintf("%d..%d", lo, hi)
}

// TestS59ParentNeverWaitsForChild: the parent's own finality and signing do
// not depend on the child's finality or declarations. Two identical runs,
// one without any tracker on A (A never finalizes nor declares): B's and
// C's finality heights match slot by slot and B signs every slot.
func TestS59ParentNeverWaitsForChild(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards, twice")
	}
	run := func(trackA bool) (trace [][2]uint64, aFinal uint64, placeholders int) {
		x := newClaimNet(t)
		x.noTrack[s9A] = !trackA
		for x.slot < 60 {
			x.step()
			lo, _ := x.finals(s9B)
			trace = append(trace, [2]uint64{x.rootFinal(), lo})
		}
		aFinal, _ = x.finals(s9A)
		for _, r := range x.claims(s9B, x.n.shards[s9B].nodes[0])[1:] {
			if r.producer == "" {
				placeholders++
			}
		}
		return
	}
	with, aWith, phWith := run(true)
	without, aWithout, phWithout := run(false)
	if aWith == 0 || aWithout != 0 {
		t.Fatalf("A final %d with trackers, %d without", aWith, aWithout)
	}
	if !slices.Equal(with, without) {
		t.Fatalf("parent finality depends on the child:\nwith    %v\nwithout %v", with, without)
	}
	if phWith != 0 || phWithout != 0 {
		t.Fatalf("B left %d / %d slots unsigned", phWith, phWithout)
	}
	t.Logf("C/B finality identical over 60 slots with and without A finality (final C %d, B %d); A final %d vs 0", with[59][0], with[59][1], aWith)
}

// TestS59DeclarationLagThreeSignersAndRecovery: B keeps finalizing, but
// only 3 of its members update their declarations (the others repeat a
// stale claim): A's confirmation stops even though B is final, with no
// timeout escape. When a 4th member's declaration catches up, A recovers.
func TestS59DeclarationLagThreeSignersAndRecovery(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	x := newClaimNet(t)
	B, A := x.n.shards[s9B], x.n.shards[s9A]
	for x.slot < 55 {
		x.step()
	}
	for _, i := range []int{3, 4, 5, 6} {
		x.paused[B.nodes[i]] = true
	}
	stuckAt, _ := x.finals(s9A)
	var bAtStall uint64
	for x.slot < 75 {
		x.step()
	}
	aLo, aHi := x.finals(s9A)
	bFinal, _ := x.tr[B.nodes[0]].Final()
	// A may finish heights whose anchors the 4+ claims already covered at
	// the pause; then it must stop.
	if bFinal < aHi+s9K+10 {
		t.Fatalf("B final %d does not run ahead of A's anchors (A %d)", bFinal, aHi)
	}
	stall := aHi
	for x.slot < 95 {
		x.step()
		if _, hi := x.finals(s9A); hi != stall {
			t.Fatalf("slot %d: A advanced %d→%d on 3 fresh declarations", x.slot, stall, hi)
		}
	}
	bAtStall, _ = x.tr[B.nodes[0]].Final()
	t.Logf("pause at slot 55 (A final %d): A stays at %d..%d while B is final to %d", stuckAt, aLo, stall, bAtStall)
	// The 4th member catches up: its next signed block declares B's floor.
	delete(x.paused, B.nodes[3])
	resume := x.slot
	for x.slot < 130 {
		x.step()
		if lo, _ := x.finals(s9A); lo > stall {
			t.Logf("A recovered at slot %d (%d slots after the 4th declaration resumed): A %d", x.slot, x.slot-resume, lo)
			break
		}
	}
	if lo, _ := x.finals(s9A); lo <= stall {
		t.Fatalf("A did not recover after the 4th declaration: %d", lo)
	}
	_ = A
}

// liarLedger declares the head itself final (the "local head as final"
// fault): a strict ancestor of the new block, so the claim is well formed.
type liarLedger struct{ ClaimLedger }

func (l liarLedger) FinalityFloor(ctx context.Context) (core.ID, error) { return l.Head(ctx) }

// TestS59TwoForgersCannotDeclare: two of B's 7 members declare their head
// final from the start while honest declarations are frozen low: A never
// confirms an anchor above what honest members declared. With four forgers
// (beyond the 2-fault assumption) A does pass it — the model's false-head
// counterexample, reproduced with real signatures. A claim off the block's
// chain is invalid in B and refused by A's neighbor view.
func TestS59TwoForgersCannotDeclare(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	x := newClaimNet(t)
	B := x.n.shards[s9B]
	lie := func(i int) { B.nodes[i].claims.Bind(liarLedger{B.nodes[i].store}) }
	lie(5)
	lie(6)
	for x.slot < 55 {
		x.step()
	}
	for _, i := range []int{0, 1, 2, 3, 4} {
		x.paused[B.nodes[i]] = true
	}
	// honest top: the highest height 2 honest members declare
	honest := func() uint64 {
		var fs []uint64
		for _, i := range []int{0, 1, 2, 3, 4} {
			h, _ := x.tr[B.nodes[i]].Final()
			fs = append(fs, h)
		}
		sort.Slice(fs, func(i, j int) bool { return fs[i] > fs[j] })
		return fs[1]
	}
	for x.slot < 85 {
		x.step()
		_, aHi := x.finals(s9A)
		if aHi > 0 && aHi+s9K > honest() {
			t.Fatalf("slot %d: A final %d anchors B%d above honest declarations %d", x.slot, aHi, aHi+s9K, honest())
		}
	}
	rows := x.claims(s9B, B.nodes[0])
	lies := 0
	for _, r := range rows {
		if r.producer == string(B.members[5].ID) && r.claim > honest() {
			lies++
		}
	}
	if lies == 0 {
		t.Fatal("forgers never declared above the honest floor")
	}
	_, aHi := x.finals(s9A)
	t.Logf("2 forgers: %d forged claims above honest %d; A stays at %d (anchor B%d)", lies, honest(), aHi, aHi+s9K)
	// Beyond the assumption: 4 forgers.
	lie(3)
	lie(4)
	for x.slot < 110 {
		x.step()
	}
	if _, hi := x.finals(s9A); hi+s9K <= honest() {
		t.Fatalf("4 forgers: A at %d did not pass honest %d (counterexample not reproduced)", hi, honest())
	} else {
		t.Logf("4 forgers (beyond f=2): A reaches %d, anchor B%d above honest declarations %d — the false-head counterexample", hi, hi+s9K, honest())
	}
	// Off-chain claim: a forger signs a block declaring a side block.
	m := B.nodes[6]
	head := B.head(m)
	side := head.Header.Parent
	pb := B.block(m, core.ID(string(side)))
	bogus := Checkpoint{Height: pb.Header.Height, ID: append([]byte(nil), head.ID()...)}
	bogus.ID[0] ^= 1
	raw, _ := json.Marshal(Finality{Justified: Checkpoint{Height: 0, ID: []byte(B.genesis)}, Finalized: Checkpoint{Height: 0, ID: []byte(B.genesis)}, Claim: &bogus})
	draft := composed.Envelope{Header: head.Header}
	draft.Header.Finality = raw
	if e := B.nodes[0].claims.ValidateFinality(x.n.ctx, pb, draft); e == nil {
		t.Fatal("off-chain claim accepted by B")
	} else {
		t.Logf("off-chain claim rejected by B: %v", e)
	}
}
