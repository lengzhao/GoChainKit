package poa

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5.5 (isolated experiment, not the default protocol): the minimal fix for
// the A→B→C counterexample of 93a3b98 (TestS54xRollbackUnderS5x).
//
// Upward, support: a non-root member signs a block only when its references
// to child shards carry Majority distinct signers there (Sealer
// SupportMajority). A middle shard's signature therefore attests its
// child's support, and the root's existing gate (the target's references
// need Majority signers) transitively covers the whole subtree. It never
// consults finality and never looks at the parent.
//
// Downward, finality: a non-voting shard serves FinalityProofs (its own
// signer segment plus the parent's re-verifiable path up to the root's
// block-signature commit quorum); its child's SupportFinality accepts a
// parent anchor only with a verified proof (ProofParent).

func s55Spec() neighborSpec {
	return neighborSpec{s5x: true, bs2p: true, placeholders: true, k: 30, shards: 4, signGate: 3,
		balances: []uint64{0, 7, 0, 100},
		fees: []account.FeeTable{
			{{Transfer: 1, CrossTransfer: 1}, {From: 150, Transfer: 2, CrossTransfer: 2}},
			{{Transfer: 3, CrossTransfer: 3}, {From: 131, Transfer: 4, CrossTransfer: 4}},
			{{Transfer: 1, CrossTransfer: 1}},
			{{Transfer: 2, CrossTransfer: 2}},
		}}
}

// s55Finality runs SupportFinality on A (through B's proofs) and B (through
// its neighbor view of the root) and records every final block.
type s55Finality struct {
	t        *testing.T
	n        *neighborNet
	trackers map[*clusterNode]*SupportFinality
	parents  map[*clusterNode]*ProofParent
	verifier *ProofVerifier
	final    map[int]map[uint64]core.ID
	// proofs off: A's fetch reports the proof unavailable.
	off      bool
	maxProof [2]int // headers, bytes
	verifyNS time.Duration
	verifies int
}

func newS55Finality(t *testing.T, n *neighborNet) *s55Finality {
	v, e := NewProofVerifier(ProofVerifierConfig{Majority: 3, Root: s4C, RootMembers: len(n.shards[s4C].members),
		Parents: map[uint32]uint32{s4B: s4C}, Layout: n.layouts[s4A]},
		map[uint32]HeaderVerifier{s4B: n.vs[s4A], s4C: n.vs[s4B]})
	if e != nil {
		t.Fatal(e)
	}
	return &s55Finality{t: t, n: n, trackers: map[*clusterNode]*SupportFinality{}, parents: map[*clusterNode]*ProofParent{},
		verifier: v, final: map[int]map[uint64]core.ID{s4A: {}, s4B: {}, s4C: {}}}
}

// source is the ProofSource of an online B member with a tracker.
func (f *s55Finality) source(m *clusterNode) *ProofSource {
	tr := f.trackers[m]
	if tr == nil || !m.online || tr.d.Ledger != m.store {
		return nil
	}
	return &ProofSource{Protocol: m.p, Ledger: m.store, Tracker: tr, Majority: 3, Parent: s4C, Paths: f.n.syncs[s4B]}
}

// fetch asks the B members in turn, as A's neighbor client would.
func (f *s55Finality) fetch(ctx context.Context, shard uint32, height uint64) (FinalityProof, error) {
	if f.off || shard != s4B {
		return FinalityProof{}, shardcap.ErrUnavailable
	}
	var last error = shardcap.ErrUnavailable
	for _, m := range f.n.shards[s4B].nodes {
		src := f.source(m)
		if src == nil {
			continue
		}
		p, e := src.Proof(ctx, height)
		if e != nil {
			last = e
			continue
		}
		if h, b := p.Size(); h > f.maxProof[0] {
			f.maxProof = [2]int{h, b}
		}
		return p, nil
	}
	return FinalityProof{}, last
}

func (f *s55Finality) check(slot uint64) {
	n, ctx := f.n, f.n.ctx
	for _, s := range []int{s4B, s4A} {
		for _, m := range n.shards[s].nodes {
			if !m.online {
				continue
			}
			tr := f.trackers[m]
			if tr == nil || tr.d.Ledger != m.store {
				var parent ParentView = n.syncs[s]
				p := uint32(s4C)
				if s == s4A {
					pp := &ProofParent{Fetch: f.fetch, Verifier: f.verifier}
					f.parents[m], parent, p = pp, pp, s4B
				}
				var e error
				if tr, e = NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: p}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: parent}); e != nil {
					f.t.Fatal(e)
				}
				f.trackers[m] = tr
			}
			start := time.Now()
			_, e := tr.Check(ctx)
			if s == s4A {
				f.verifyNS += time.Since(start)
				f.verifies++
			}
			if e != nil && !errors.Is(e, ErrProof) {
				f.t.Fatalf("slot %d shard %d m%d support finality: %v", slot, s, m.index, e)
			}
			if e != nil {
				f.t.Fatalf("slot %d shard %d m%d: honest proof rejected: %v", slot, s, m.index, e)
			}
			h, id := tr.Final()
			if h == 0 {
				continue
			}
			for cur := id; ; {
				b := n.shards[s].block(m, cur)
				hh := b.Header.Height
				if prior, ok := f.final[s][hh]; ok {
					if prior != cur {
						f.t.Errorf("slot %d: shard %d CONFLICTING FINALITY at %d (m%d)", slot, s, hh, m.index)
					}
					break
				}
				f.final[s][hh] = cur
				if hh == 0 {
					break
				}
				cur = core.ID(string(b.Header.Parent))
			}
		}
	}
	C := n.shards[s4C]
	for _, m := range C.nodes {
		if !m.online {
			continue
		}
		fc, e := C.finality(C.head(m))
		if e != nil {
			f.t.Fatal(e)
		}
		// Record the whole finalized chain down to the previous record.
		for cur := core.ID(string(fc.Finalized.ID)); fc.Finalized.Height > 0; {
			b := C.block(m, cur)
			hh := b.Header.Height
			if prior, ok := f.final[s4C][hh]; ok {
				if prior != cur {
					f.t.Errorf("slot %d: ROOT CONFLICTING FINALITY at %d (m%d)", slot, hh, m.index)
				}
				break
			}
			f.final[s4C][hh] = cur
			if hh == 0 {
				break
			}
			cur = core.ID(string(b.Header.Parent))
		}
	}
}

func (f *s55Finality) low(s int) uint64 {
	lo := ^uint64(0)
	for m, tr := range f.trackers {
		if !m.online || !containsNode(f.n.shards[s], m) {
			continue
		}
		h, _ := tr.Final()
		lo = min(lo, h)
	}
	if lo == ^uint64(0) {
		return 0
	}
	return lo
}

func (f *s55Finality) high(s int) uint64 {
	var hi uint64
	for h := range f.final[s] {
		hi = max(hi, h)
	}
	return hi
}

func refused(c *cluster) (n int) {
	for _, m := range c.nodes {
		if m.sealer != nil {
			n += m.sealer.Refused
		}
	}
	return
}

// TestS55CounterexampleUnderSignedSupport replays the 93a3b98 counterexample
// (A100 by m3 alone, B reads m3, m3 crashes at 140, B switches to A's
// majority at 170) with signed child support and finality proofs:
//   - B's members never sign a block referencing m3's A100 branch (support
//     1 < 3): B130… on the old branch are unsigned placeholders;
//   - so the root never gets B support for C160's reference and never
//     finalizes the old C160; no ErrFinalityConflict, no stall;
//   - after B rebuilds on A100′ the rebuilt branch carries signatures, C
//     rolls back (C160 was never final), and A100′, B130′, C160′ all become
//     final; the leaf A finalizes through verified proofs of B's finality.
func TestS55CounterexampleUnderSignedSupport(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards")
	}
	const top = 260
	n := newNeighborNetWith(t, s55Spec())
	ctx := n.ctx
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	C.conflicts, B.conflicts = map[int]error{}, map[int]error{}
	fin := newS55Finality(t, n)
	m3 := A.nodes[3]
	var x1, x2, y, z, w core.Transaction
	var oldA100, oldB130, oldC160, b129, c159 core.ID
	var oldBRaw, oldCRaw [][]byte // the abandoned branches, for splice cases
	var maxCBeforeRestore uint64
	for slot := uint64(1); slot <= top; slot++ {
		switch slot {
		case 100:
			m3.group = 1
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
		case 170:
			n.from[s4A].Store(0)
			n.down[s4A].Store(false)
		case 174:
			m3.group = 0
			A.start(m3)
		}
		n.step()
		if slot == 100 {
			A.pool = nil
		}
		fin.check(slot)
		switch slot {
		case 100:
			b := A.block(m3, mustHead(t, A, m3))
			if b.Header.Height != 100 || len(b.Transactions) == 0 {
				t.Fatalf("m3 did not build A100 with the transfers (%d)", b.Header.Height)
			}
			oldA100 = b.ID()
		case 135:
			// Support of m3's A100 in B's view: only m3 signs that branch.
			if ok, e := n.syncs[s4B].Supported(ctx, s4A, oldA100, 3); e != nil || ok {
				t.Fatalf("old A100 has support in B's view (%v %v)", ok, e)
			}
			if ok, e := n.syncs[s4B].Supported(ctx, s4A, oldA100, 1); e != nil || !ok {
				t.Fatalf("old A100 not in B's view (%v %v)", ok, e)
			}
		case 165:
			b129, c159 = n.atHeight(s4B, 129), n.atHeight(s4C, 159)
			oldB130, oldC160 = n.atHeight(s4B, 130), n.atHeight(s4C, 160)
			ob := B.block(B.nodes[0], oldB130)
			if refOf(ob, shardcap.Left) != oldA100 {
				t.Fatal("B130 does not reference m3's A100")
			}
			for h := uint64(129); h <= 135; h++ {
				oldBRaw = append(oldBRaw, rawAt(t, n, s4B, h))
			}
			for h := uint64(159); h <= 164; h++ {
				oldCRaw = append(oldCRaw, rawAt(t, n, s4C, h))
			}
			// Every B block on the old branch from 130 is unsigned.
			for h := uint64(130); h <= B.head(B.nodes[0]).Header.Height; h++ {
				if b := B.block(B.nodes[0], n.atHeight(s4B, h)); !composed.IsPlaceholder(b) {
					t.Fatalf("B%d on m3's branch is signed by %s", h, b.Header.Producer)
				}
			}
			if refused(B) == 0 {
				t.Fatal("no B member refused to sign")
			}
			for name, at := range map[string]struct {
				s    int
				tx   core.Transaction
				want uint64
			}{"w": {s4C, w, 161}} {
				if got := n.includedAt(at.s, at.tx, 165); got != at.want {
					t.Fatalf("%s included at %d, want %d", name, got, at.want)
				}
			}
			_, _ = y, z // B placeholders carry no transactions: y, z wait in the pool
		}
		if slot < 170 {
			maxCBeforeRestore = max(maxCBeforeRestore, fin.high(s4C))
		}
		if slot%10 == 0 || slot == 170 || slot == 171 {
			t.Logf("slot %3d heads A %3d B %3d C %3d | final A %3d B %3d C %3d | refused B %d A %d",
				slot, A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height,
				fin.low(s4A), fin.low(s4B), n.finalized(s4C), refused(B), refused(A))
		}
	}
	// 1. Before the restore, the root never finalized past C159 (C160
	// references B130, which has no signers).
	if maxCBeforeRestore >= 160 {
		t.Fatalf("root finalized %d before B's rebuild", maxCBeforeRestore)
	}
	if id, ok := fin.final[s4C][160]; ok && id == oldC160 {
		t.Fatal("root finalized the old C160")
	}
	if len(C.conflicts) != 0 || len(B.conflicts) != 0 {
		t.Fatalf("finality conflicts: C %v B %v", C.conflicts, B.conflicts)
	}
	// 2. Rebuilt and final everywhere: A100′, B130′, C160′.
	a100, b130, c160 := n.atHeight(s4A, 100), n.atHeight(s4B, 130), n.atHeight(s4C, 160)
	if a100 == oldA100 || !composed.IsPlaceholder(A.block(A.nodes[0], a100)) {
		t.Fatal("A100 is not the placeholder A100′")
	}
	if n.atHeight(s4B, 129) != b129 || b130 == oldB130 || refOf(B.block(B.nodes[0], b130), shardcap.Left) != a100 {
		t.Fatal("B did not return to 129 and rebuild on A100′")
	}
	if n.atHeight(s4C, 159) != c159 || c160 == oldC160 || refOf(C.block(C.nodes[0], c160), shardcap.Left) != b130 {
		t.Fatalf("C did not return to 159 and rebuild on B130′ (C160 %x old %x)", []byte(c160)[:4], []byte(oldC160)[:4])
	}
	for s, want := range map[int]struct {
		h  uint64
		id core.ID
	}{s4A: {100, a100}, s4B: {130, b130}, s4C: {160, c160}} {
		if got := fin.final[s][want.h]; got != want.id {
			t.Fatalf("shard %d: final at %d is %x, want the rebuilt %x (final top %d)", s, want.h, []byte(got), []byte(want.id)[:4], fin.high(s))
		}
	}
	// The dependent spends are undone: x1, x2 are gone with m3's A100, so
	// y, z (B) never execute and w (C, spending the old C160 credit) left
	// the root with the old C161.
	for name, at := range map[string]struct {
		s  int
		tx core.Transaction
	}{"x1": {s4A, x1}, "x2": {s4A, x2}, "y": {s4B, y}, "z": {s4B, z}, "w": {s4C, w}} {
		if h := n.includedAt(at.s, at.tx, n.shards[at.s].head(n.shards[at.s].nodes[0]).Header.Height); h != 0 {
			t.Fatalf("%s on the rebuilt chain at %d", name, h)
		}
	}
	if a := n.account(s4C, n.atHeight(s4C, C.head(C.nodes[0]).Header.Height), alice); a.Balance != 0 {
		t.Fatalf("alice on C after the rebuild: %+v", a)
	}
	t.Logf("end: heads A %d B %d C %d; final A %d B %d C %d; refused signatures B %d; proof max %d headers / %d bytes; A checks %d, avg %v",
		A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height,
		fin.low(s4A), fin.low(s4B), n.finalized(s4C), refused(B), fin.maxProof[0], fin.maxProof[1], fin.verifies, fin.verifyNS/time.Duration(max(fin.verifies, 1)))
	// 3. Restart consistency of the leaf's proof-based floor and the root.
	m := A.nodes[1]
	h, id := fin.trackers[m].Final()
	floor, e := m.store.FinalityFloor(ctx)
	if e != nil || floor != id {
		t.Fatalf("A m1 floor %x, tracker %d (%v)", floor, h, e)
	}
	A.crash(m)
	A.start(m)
	if again, e := m.store.FinalityFloor(ctx); e != nil || again != floor {
		t.Fatalf("A m1 floor after restart %x (%v)", again, e)
	}
	for _, s := range []int{s4A, s4B, s4C} {
		if e := n.shards[s].nodes[1].store.VerifyAll(ctx); e != nil {
			t.Fatalf("shard %d ledger re-verification: %v", s, e)
		}
	}
	n.replay(s4A, A.head(A.nodes[0]).Header.Height)
	n.replay(s4B, B.head(B.nodes[0]).Header.Height)
	// 4. Proof rejection on real data from this run.
	s55Rejections(t, n, fin, oldBRaw, oldCRaw)
}

func rawAt(t *testing.T, n *neighborNet, s int, h uint64) []byte {
	t.Helper()
	c := n.shards[s]
	raw, e := composed.EncodeNeighbor(c.block(c.online(), n.atHeight(s, h)))
	if e != nil {
		t.Fatal(e)
	}
	return raw
}

// s55Rejections builds an honest proof of B130′ and checks the verifier
// against missing, spliced and forged variants.
func s55Rejections(t *testing.T, n *neighborNet, fin *s55Finality, oldB, oldC [][]byte) {
	ctx := n.ctx
	good, e := fin.fetch(ctx, s4B, 130)
	if e != nil {
		t.Fatal(e)
	}
	h, e := fin.verifier.Verify(ctx, s4B, 130, good)
	if e != nil || h.ID != n.atHeight(s4B, 130) {
		t.Fatalf("honest proof of B130′: %v", e)
	}
	hc, bc := good.Size()
	t.Logf("honest proof of B130′: B %d headers, C %d headers, %d bytes", len(good.Segments[0].Headers), len(good.Segments[1].Headers), bc)
	_ = hc
	clone := func() FinalityProof {
		var p FinalityProof
		for _, s := range good.Segments {
			p.Segments = append(p.Segments, ProofSegment{Shard: s.Shard, Headers: append([][]byte(nil), s.Headers...)})
		}
		return p
	}
	cases := map[string]func() (FinalityProof, uint64){}
	// Missing evidence.
	cases["missing root segment"] = func() (FinalityProof, uint64) { p := clone(); p.Segments = p.Segments[:1]; return p, 130 }
	cases["no segments"] = func() (FinalityProof, uint64) { return FinalityProof{}, 130 }
	cases["root path cut before the commit quorum"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[1].Headers = p.Segments[1].Headers[:len(p.Segments[1].Headers)-1]
		return p, 130
	}
	cases["root path without the anchor height"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[1].Headers = p.Segments[1].Headers[2:]
		return p, 130
	}
	cases["B support cut to one signer"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[0].Headers = p.Segments[0].Headers[:2]
		return p, 130
	}
	cases["header dropped mid root path"] = func() (FinalityProof, uint64) {
		p := clone()
		hs := p.Segments[1].Headers
		p.Segments[1].Headers = append(hs[:3:3], hs[4:]...)
		return p, 130
	}
	cases["wrong claimed height"] = func() (FinalityProof, uint64) { return clone(), 131 }
	cases["segments swapped"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[0], p.Segments[1] = p.Segments[1], p.Segments[0]
		return p, 130
	}
	// Cross-fork splices with the abandoned branches (B129 and C159 are
	// common ancestors, old B130… and old C160… the other fork).
	cases["B segment continues on the old fork"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[0].Headers = append([][]byte{p.Segments[0].Headers[0], p.Segments[0].Headers[1]}, oldB[2:]...)
		return p, 130
	}
	cases["old B130 claimed with the new root path"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[0].Headers = oldB
		return p, 130
	}
	cases["root path continues on the old fork"] = func() (FinalityProof, uint64) {
		p := clone()
		hs := p.Segments[1].Headers
		p.Segments[1].Headers = append(append([][]byte(nil), hs[:2]...), append(oldC[2:], hs[len(oldC):]...)...)
		return p, 130
	}
	cases["root path of the old fork"] = func() (FinalityProof, uint64) {
		p := clone()
		p.Segments[1].Headers = oldC
		return p, 130
	}
	cases["proof of another B height"] = func() (FinalityProof, uint64) {
		other, e := fin.fetch(ctx, s4B, 140)
		if e != nil {
			t.Fatal(e)
		}
		p := clone()
		p.Segments[1] = other.Segments[1]
		return p, 130
	}
	// Forgery.
	cases["flipped signature bit in a B header"] = func() (FinalityProof, uint64) {
		p := clone()
		env, e := composed.DecodeNeighbor(p.Segments[0].Headers[2])
		if e != nil {
			t.Fatal(e)
		}
		env.Proof = append([]byte(nil), env.Proof...)
		env.Proof[0] ^= 1
		if p.Segments[0].Headers[2], e = composed.EncodeNeighbor(env); e != nil {
			t.Fatal(e)
		}
		return p, 130
	}
	cases["root anchor reference rewritten (re-signed if signed)"] = func() (FinalityProof, uint64) {
		p := clone()
		hs := p.Segments[1].Headers
		env, e := composed.DecodeNeighbor(hs[1])
		if e != nil {
			t.Fatal(e)
		}
		for _, link := range env.Header.Links {
			if link != nil && string(link.Ref) == string(n.atHeight(s4B, 130)) {
				link.Ref = []byte(n.atHeight(s4B, 131))
			}
		}
		raw, e := composed.EncodeNeighbor(env)
		if e != nil {
			t.Fatal(e)
		}
		hs[1] = s55Forge(t, n, s4C, raw, nil, nil)
		return p, 130
	}
	cases["root commit tally forged and re-signed by its producer"] = func() (FinalityProof, uint64) {
		p := clone()
		hs := p.Segments[1].Headers
		last := len(hs) - 1
		hs[last] = s55Forge(t, n, s4C, hs[last], func(f *BlockFinality) {
			for i := range f.Commits {
				f.Commits[i] = 0xff
			}
		}, nil)
		return p, 130
	}
	cases["B header re-signed by an outsider"] = func() (FinalityProof, uint64) {
		p := clone()
		_, outsider, _ := ed25519.GenerateKey(nil)
		p.Segments[0].Headers[2] = s55Forge(t, n, s4B, p.Segments[0].Headers[2], nil, outsider)
		return p, 130
	}
	for name, mk := range cases {
		p, at := mk()
		if _, e := fin.verifier.Verify(ctx, s4B, at, p); !errors.Is(e, ErrProof) {
			t.Errorf("%s: accepted or wrong error: %v", name, e)
		} else {
			t.Logf("rejected %-55s %v", name+":", e)
		}
	}
}

// s55Forge decodes a neighbor header, optionally edits its BS2P field, and
// re-signs it with its producer's key (or key when set).
func s55Forge(t *testing.T, n *neighborNet, s int, raw []byte, edit func(*BlockFinality), key ed25519.PrivateKey) []byte {
	t.Helper()
	env, e := composed.DecodeNeighbor(raw)
	if e != nil {
		t.Fatal(e)
	}
	c := n.shards[s]
	if key == nil {
		for i, m := range c.members {
			if string(m.ID) == string(env.Header.Producer) {
				key = c.keys[i]
			}
		}
	}
	if key == nil && len(env.Header.Producer) == 0 {
		return raw // an unsigned placeholder: the edit stands unsigned
	}
	if key == nil {
		t.Fatal("no key to forge with")
	}
	if edit != nil {
		f, e := BlockVotesState(env)
		if e != nil {
			t.Fatal(e)
		}
		edit(&f)
		if env.Header.Finality, e = json.Marshal(f); e != nil {
			t.Fatal(e)
		}
	}
	domain, payload, e := Signing(env.Header)
	if e != nil {
		t.Fatal(e)
	}
	keys := keystore.NewMemory()
	if e := keys.Create(n.ctx, "forge", key); e != nil {
		t.Fatal(e)
	}
	sg, e := custody.New(custody.Config{KeyID: "forge"}, custody.Deps{Store: keys})
	if e != nil {
		t.Fatal(e)
	}
	if env.Proof, e = sg.Sign(n.ctx, domain, payload); e != nil {
		t.Fatal(e)
	}
	out, e := composed.EncodeNeighbor(env)
	if e != nil {
		t.Fatal(e)
	}
	return out
}

// TestS55SupportIsNotFinality: support flows up, finality flows down, and
// neither waits on the other direction. With the leaf's proofs withheld
// (A can never finalize), B's signing and the root's finality proceed
// exactly as usual; B's blocks are supported long before they are final;
// once proofs flow, A catches up without any change upstream.
func TestS55SupportIsNotFinality(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards")
	}
	n := newNeighborNetWith(t, s55Spec())
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	fin := newS55Finality(t, n)
	fin.off = true
	var sawSupportedNotFinal bool
	for slot := uint64(1); slot <= 150; slot++ {
		if slot == 110 {
			fin.off = false
		}
		n.step()
		fin.check(slot)
		if slot == 100 {
			if fa := fin.high(s4A); fa != 0 {
				t.Fatalf("A finalized %d without proofs", fa)
			}
			if fb, fc := fin.low(s4B), n.finalized(s4C); fb < 40 || fc < 70 {
				t.Fatalf("B %d / C %d did not finalize while A could not", fb, fc)
			}
			if r := refused(B) + refused(A) + refused(n.shards[s4D]); r != 0 {
				t.Fatalf("%d refused signatures on a healthy net", r)
			}
		}
		// A B block referenced by C's head has signer support but is not
		// yet final in B: the root votes on support, never on finality.
		if slot > 60 {
			hb := B.head(B.nodes[0])
			fb := fin.low(s4B)
			if hb.Header.Height > fb+3 {
				id := n.atHeight(s4B, fb+3)
				if ok, _ := n.syncs[s4C].Supported(n.ctx, s4B, id, 3); ok {
					sawSupportedNotFinal = true
				}
			}
		}
		if slot%25 == 0 {
			t.Logf("slot %3d heads A %3d B %3d C %3d | final A %3d B %3d C %3d | proofs off %v", slot,
				A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height,
				fin.low(s4A), fin.low(s4B), n.finalized(s4C), fin.off)
		}
	}
	if !sawSupportedNotFinal {
		t.Fatal("never saw a supported but not final B block")
	}
	if fa := fin.low(s4A); fa < 40 {
		t.Fatalf("A finalized only %d after proofs resumed", fa)
	}
	t.Logf("A final %d (proof max %d headers / %d bytes)", fin.low(s4A), fin.maxProof[0], fin.maxProof[1])
}

var _ = fmt.Sprintf

// TestS55DelayedRevealSupportedThenReplaced is the case the new rules do NOT
// exclude (owner question on S5.5; S5.6's lock on the old C167). From slot
// 100 A splits: X = {m3, m1, m2} signs A100 (m3, with x1) … A120 normally,
// so A100 has a genuine signer majority; Y = {m0} fills its missed slots
// with placeholders (A100′ …). B reads X. At 121 all of X stops (crash),
// at 124 m1, m2 restart with m0: Y is higher by then and wins. B already referenced X with full support, so B's members signed on
// it, the root's gate passed and the root locked on the old C167. At
// restoreAt B reads Y: B and C roll back below the lock. Signed support is
// not irreversibility in a non-voting child: placeholders let a branch grow
// without signers, and a member may sign on both branches at different
// heights. The test asserts the gap (flip it when fixed); locks are never
// cleared.
func TestS55DelayedRevealSupportedThenReplaced(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards")
	}
	const top, restoreAt = 280, 195
	n := newNeighborNetWith(t, s55Spec())
	ctx := n.ctx
	alice := n.user.addr
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	C.conflicts, B.conflicts = map[int]error{}, map[int]error{}
	C.regressions = map[int]string{}
	fin := newS55Finality(t, n)
	m3, m1, m2 := A.nodes[3], A.nodes[1], A.nodes[2]
	var oldA100, oldC160, oldC167 core.ID
	var x1 core.Transaction
	lockedOld := map[int]bool{}
	for slot := uint64(1); slot <= top; slot++ {
		switch slot {
		case 100:
			m3.group, m1.group, m2.group = 1, 1, 1
			n.from[s4A].Store(3)
			x1 = n.submit(s4A, xfer(s4A, s4B, 1, 30, 2, alice))
		case 121:
			A.crash(m3)
			A.crash(m1)
			A.crash(m2)
			n.down[s4A].Store(true)
		case 124:
			m1.group, m2.group = 0, 0
			A.start(m1)
			A.start(m2)
		case restoreAt:
			n.from[s4A].Store(0)
			n.down[s4A].Store(false)
		case restoreAt + 4:
			m3.group = 0
			A.start(m3)
		}
		n.step()
		if slot == 100 {
			A.pool = nil
		}
		fin.check(slot)
		switch slot {
		case 100:
			oldA100 = mustHead(t, A, m3)
		case 130:
			for _, m := range []*clusterNode{A.nodes[0], m1, m2} {
				h := A.head(m)
				id, e := m.store.AncestorAt(ctx, h.ID(), 100)
				if e != nil || id == oldA100 || !composed.IsPlaceholder(A.block(m, id)) {
					t.Fatalf("A m%d (head %d) is not on Y (A100′) after 124 (%v)", m.index, h.Header.Height, e)
				}
			}
		case 140:
			if ok, e := n.syncs[s4B].Supported(ctx, s4A, oldA100, 3); e != nil || !ok {
				t.Fatalf("old A100 lacks support in B's view (%v %v): not the delayed-reveal case", ok, e)
			}
		case restoreAt - 1:
			oldC160, oldC167 = n.atHeight(s4C, 160), n.atHeight(s4C, 167)
			for _, m := range C.nodes {
				if l := m.bvoter.Lock(); l.Target.Height == 167 && core.ID(string(l.Target.ID)) == oldC167 {
					lockedOld[m.index] = true
				}
			}
		}
		if slot%10 == 0 || slot == restoreAt+1 {
			var locks []string
			for _, m := range C.nodes {
				l := m.bvoter.Lock()
				locks = append(locks, fmt.Sprintf("m%d:T%d/P%d", m.index, l.Target.Height, l.PreparedTarget.Height))
			}
			t.Logf("slot %3d heads A %3d B %3d C %3d | final A %3d B %3d C %3d | refused B %3d | root locks %v",
				slot, A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height,
				fin.low(s4A), fin.low(s4B), n.finalized(s4C), refused(B), locks)
		}
	}
	a100, b130, c160 := n.atHeight(s4A, 100), n.atHeight(s4B, 130), n.atHeight(s4C, 160)
	t.Logf("end: A100 replaced %v, B130 rebuilt on it %v, C160 rebuilt %v; old C167 locked by %v; root final %d (old C160 final %v); heads A %d B %d C %d; C conflicts %v; head finality regressions %v",
		a100 != oldA100, refOf(B.block(B.nodes[0], b130), shardcap.Left) == a100, c160 != oldC160, lockedOld,
		n.finalized(s4C), fin.final[s4C][160] == oldC160,
		A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height, C.conflicts, C.regressions)
	// The gap, asserted so that a fix flips this test.
	// 1. A's canonical chain replaced the supported A100 …
	if a100 == oldA100 || !composed.IsPlaceholder(A.block(A.nodes[0], a100)) {
		t.Fatal("A100 was not replaced: not the delayed-reveal case")
	}
	if h := n.includedAt(s4A, x1, A.head(A.nodes[0]).Header.Height); h != 0 {
		t.Fatalf("x1 on A's canonical chain at %d", h)
	}
	// Both branches reached a signer majority (two-majority side switch):
	// X = {m3, m1, m2} at 100…120, Y from A100′ = {m0, m1, m2} after 124;
	// m1 and m2 signed on both, at different heights (no double signature
	// at one position, so the sealer guard allows it).
	ySigners := map[string]bool{}
	for h := uint64(100); h <= A.head(A.nodes[0]).Header.Height; h++ {
		if p := A.block(A.nodes[0], s55At(t, A, A.nodes[0], h)).Header.Producer; len(p) != 0 {
			ySigners[string(p)] = true
		}
	}
	if !ySigners[string(A.members[1].ID)] || !ySigners[string(A.members[2].ID)] || len(ySigners) < 3 {
		t.Fatalf("Y branch signers %d (m1 %v m2 %v): not a two-majority switch", len(ySigners), ySigners[string(A.members[1].ID)], ySigners[string(A.members[2].ID)])
	}
	// 2. … but every root member locked on the old C167, the root
	// finalized it, and B's support finality covers the old B130 that
	// references the abandoned A100: finality above a non-final child
	// branch, which no rollback may undo (locks are not cleared).
	if len(lockedOld) != len(C.nodes) {
		t.Fatalf("old C167 locked by %v only", lockedOld)
	}
	if fin.final[s4C][167] != oldC167 || fin.final[s4C][160] != oldC160 {
		t.Fatal("root did not finalize the old C160/C167: gap fixed, update this test")
	}
	if id := fin.final[s4B][130]; id == "" || refOf(B.block(B.nodes[0], id), shardcap.Left) != oldA100 {
		t.Fatal("B's finality does not cover the old B130 on the abandoned A100")
	}
	// 3. Permanent stall: A cannot reference B's (final) old branch, B
	// cannot follow A back below its floor, C waits for B.
	if A.head(A.nodes[0]).Header.Height >= top-50 || B.head(B.nodes[0]).Header.Height >= top-50 || C.head(C.nodes[0]).Header.Height >= top-50 {
		t.Fatal("no stall: gap fixed, update this test")
	}
	if fa := fin.high(s4A); fa >= 100 {
		t.Fatalf("A finalized %d: its own finality never covered either A100", fa)
	}
}

// s55Spec7: seven members per shard, child support 4 (a majority of 7) for
// the non-root sealers and the root's gate, root finality 5 of 7 (BS2P
// quorum of 7).
func s55Spec7() neighborSpec {
	sp := s55Spec()
	sp.members, sp.signGate, sp.childMajority = 7, 4, 4
	return sp
}

// signedBy is the producer of a signed block ("" for a placeholder).
func signedBy(c *cluster, m *clusterNode, id core.ID) string {
	return string(c.block(m, id).Header.Producer)
}

// TestS55FaultySignedBlockCannotHidePlaceholders (7 members, support 4,
// root 5): from slot 11 only 3 of A's 7 members are up, so A11… have 3
// signers: not enough. B41 is a placeholder (its honest producer refuses),
// B42 is signed by a faulty B member that skips the check, and the honest
// producer of B43 must still refuse: its own reference A13 descends from
// A11 (reference continuity, checked on import of B41 and B42), so A13's
// support (3) bounds A11's. The root never finalizes a target referencing
// B41…, a restart of B43's producer before its turn changes nothing (no
// state), and once a
// fourth A member returns (4 signers) B signs again and the root finalizes
// past it. Nothing ever reads A's finality.
func TestS55FaultySignedBlockCannotHidePlaceholders(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards of seven")
	}
	n := newNeighborNetWith(t, s55Spec7())
	ctx := n.ctx
	A, B, C := n.shards[s4A], n.shards[s4B], n.shards[s4C]
	p41, pf, p43 := B.nodes[Proposer(41, 0, 7)], B.nodes[Proposer(42, 0, 7)], B.nodes[Proposer(43, 0, 7)]
	pf.sealer.need = 0 // faulty: signs without checking child support
	var refused43 int
	var rootBefore uint64
	for slot := uint64(1); slot <= 130; slot++ {
		switch slot {
		case 11:
			for _, i := range []int{3, 4, 5, 6} {
				A.crash(A.nodes[i])
			}
		case 40:
			B.crash(p43) // restart before its turn: the check keeps no state
			B.start(p43)
		case 50:
			A.start(A.nodes[3]) // a fourth signer: support 4
		}
		n.step()
		if slot < 50 {
			rootBefore = max(rootBefore, n.finalized(s4C))
		}
		if slot == 49 {
			b41, b42, b43 := s55At(t, B, p43, 41), s55At(t, B, p43, 42), s55At(t, B, p43, 43)
			if signedBy(B, p43, b41) != "" || signedBy(B, p43, b43) != "" {
				t.Fatalf("B41 signed by %q, B43 by %q", signedBy(B, p43, b41), signedBy(B, p43, b43))
			}
			if signedBy(B, p43, b42) != string(B.members[pf.index].ID) {
				t.Fatalf("B42 not signed by the faulty member: %q", signedBy(B, p43, b42))
			}
			if refused43 = p43.sealer.Refused; refused43 == 0 {
				t.Fatal("B43's honest (restarted) producer signed")
			}
			// Continuity on A: B43's reference descends from B42's and B41's.
			r41, r42, r43 := refOf(B.block(p43, b41), shardcap.Left), refOf(B.block(p43, b42), shardcap.Left), refOf(B.block(p43, b43), shardcap.Left)
			if core.ID(string(A.block(A.nodes[0], r43).Header.Parent)) != r42 || core.ID(string(A.block(A.nodes[0], r42).Header.Parent)) != r41 {
				t.Fatal("B41..B43 references are not one A chain")
			}
			for _, r := range []core.ID{r41, r42, r43} {
				if ok, _ := n.syncs[s4B].Supported(ctx, s4A, r, 4); ok {
					t.Fatalf("A ref %x has 4 signers with 3 A members up", []byte(r)[:4])
				}
				if ok, _ := n.syncs[s4B].Supported(ctx, s4A, r, 3); !ok {
					t.Fatalf("A ref %x lacks the 3 signers of the members up", []byte(r)[:4])
				}
			}
			signed := 0 // by honest members
			for h := uint64(41); h <= B.head(p43).Header.Height; h++ {
				if p := signedBy(B, p43, s55At(t, B, p43, h)); p != "" && p != string(B.members[pf.index].ID) {
					signed++
				}
			}
			t.Logf("slot 49: B41 placeholder, B42 signed by faulty m%d, B43 placeholder (its producer, restarted at 40, refused %d); honest signed B blocks 41..%d: %d; A refs supported by 3 not 4",
				pf.index, refused43, B.head(p43).Header.Height, signed)
			if signed != 0 {
				t.Fatalf("%d honest signed B blocks from 41 with 3 A signers", signed)
			}
		}
		if slot%10 == 0 {
			t.Logf("slot %3d heads A %3d B %3d C %3d | root final %3d | refused B %d", slot,
				A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, C.head(C.nodes[0]).Header.Height, n.finalized(s4C), refused(B))
		}
	}
	// The root (5 of 7) never finalized C71 (references B41) while A had
	// 3 signers; it does once 4 do.
	if rootBefore >= 71 {
		t.Fatalf("root finalized %d before A had 4 signers", rootBefore)
	}
	if f := n.finalized(s4C); f < 80 {
		t.Fatalf("root finality %d did not pass C71 with 4 A signers", f)
	}
	signed := 0
	for h := uint64(60); h <= B.head(p43).Header.Height; h++ {
		if signedBy(B, p43, s55At(t, B, p43, h)) != "" {
			signed++
		}
	}
	if signed < 30 {
		t.Fatalf("only %d signed B blocks after the fourth A signer", signed)
	}
	_ = p41
}

// TestS55SupportNeverPoolsEpochs (7 members per set, support 4): A hands
// over from set {0..6} to set {7..13} at height 20. Only 3 old members sign
// from A12 and only 3 new ones after the handover: 6 distinct signers, but
// no epoch holds 4, so B refuses to sign references into that span. When a
// fourth new member starts, the new epoch covers the old tail and B signs.
func TestS55SupportNeverPoolsEpochs(t *testing.T) {
	if testing.Short() {
		t.Skip("four PoA shards of seven")
	}
	const E = 20
	sp := s55Spec7()
	sp.handoverShard = s4A
	sp.handover = handoverAt(s4A, 14, []int{0, 1, 2, 3, 4, 5, 6}, []int{7, 8, 9, 10, 11, 12, 13}, E, 0)
	n := newNeighborNetWith(t, sp)
	ctx := n.ctx
	A, B := n.shards[s4A], n.shards[s4B]
	for _, i := range []int{10, 11, 12, 13} {
		A.crash(A.nodes[i])
	}
	var a15 core.ID
	for slot := uint64(1); slot <= 110; slot++ {
		switch slot {
		case 12:
			for _, i := range []int{3, 4, 5, 6} {
				A.crash(A.nodes[i])
			}
		case 60:
			A.start(A.nodes[10])
		}
		n.step()
		if slot == 55 {
			a15 = s55At(t, A, A.nodes[0], 15)
			// Distinct signers from A15 on: 3 old + 3 new.
			sup := shardcap.Support{}
			old, nw := map[string]bool{}, map[string]bool{}
			for h := uint64(15); h <= A.head(A.nodes[0]).Header.Height; h++ {
				p := signedBy(A, A.nodes[0], s55At(t, A, A.nodes[0], h))
				if p == "" {
					continue
				}
				ep := uint32(0)
				if h >= E {
					ep = 1
					nw[p] = true
				} else {
					old[p] = true
				}
				sup.Add(ep, core.ID(p))
			}
			if len(old) != 3 || len(nw) != 3 || sup.Met(0, 4) {
				t.Fatalf("setup: old %d new %d signers, met %v", len(old), len(nw), sup.Met(0, 4))
			}
			if ok, _ := n.syncs[s4B].Supported(ctx, s4A, a15, 4); ok {
				t.Fatal("B's view pooled the epochs: A15 supported by 4")
			}
			for h := uint64(42); h <= B.head(B.nodes[0]).Header.Height; h++ {
				if p := signedBy(B, B.nodes[0], s55At(t, B, B.nodes[0], h)); p != "" {
					t.Fatalf("B%d signed by %s over a pooled-only reference", h, p)
				}
			}
			t.Logf("slot 55: A15.. signers old %d + new %d = 6 distinct, no epoch with 4; B refused %d, B42..%d all placeholders", len(old), len(nw), refused(B), B.head(B.nodes[0]).Header.Height)
		}
		if slot%10 == 0 {
			t.Logf("slot %3d heads A %3d B %3d | root final %3d | refused B %d", slot,
				A.head(A.nodes[0]).Header.Height, B.head(B.nodes[0]).Header.Height, n.finalized(s4C), refused(B))
		}
	}
	if ok, _ := n.syncs[s4B].Supported(ctx, s4A, a15, 4); !ok {
		t.Fatal("A15 not supported once the new epoch has 4 signers")
	}
	signed := 0
	for h := uint64(70); h <= B.head(B.nodes[0]).Header.Height; h++ {
		if signedBy(B, B.nodes[0], s55At(t, B, B.nodes[0], h)) != "" {
			signed++
		}
	}
	if signed < 20 {
		t.Fatalf("only %d signed B blocks after the fourth new signer", signed)
	}
}

// s55At is member m's canonical block at height h.
func s55At(t *testing.T, c *cluster, m *clusterNode, h uint64) core.ID {
	t.Helper()
	id, e := m.store.AncestorAt(c.ctx, c.head(m).ID(), h)
	if e != nil {
		t.Fatal(e)
	}
	return id
}
