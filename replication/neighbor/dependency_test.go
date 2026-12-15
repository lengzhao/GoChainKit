package neighbor

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
)

// S5.6: dependency evidence for a neighbor's shorter rebuilt branch. Self
// C = 1 has neighbor B = 0; B references A = 2, which C never neighbors.
// A replaces a3x (m3's) by a3′; B rebuilds from b3 on a3′, a branch
// shorter than its abandoned one (same view, no timeout certificate). C may
// follow B down only on verified evidence: A's headers, served by B's
// neighbor archive, selecting a3′ over the a3x the old b3 references.
const depA = uint32(2)

type unavailable struct{}

func (unavailable) Height(context.Context, uint64) (Candidate, error) {
	return Candidate{}, ErrUnavailable
}
func (unavailable) Block(context.Context, core.ID) ([]byte, error) { return nil, ErrUnavailable }
func (unavailable) Outbox(context.Context, core.ID, uint32) ([][]byte, error) {
	return nil, ErrUnavailable
}

type depFixture struct {
	a, b                *fakeChain
	v                   fakeVerifier
	cfg                 Config
	a3x, a3, a4         core.ID
	oldB3, oldTop       core.ID
	newB3, newTop, b2ID core.ID
}

// newDepFixture builds A (a1, a2, then m3's a3x beside the majority's
// a3′..a5′) and B (b1, b2, the old b3..b8 on a3x). The rebuilt branch is
// added by rebuild.
func newDepFixture() *depFixture {
	a, ga := newFakeChain(depA)
	b, gb := newFakeChain(nbr)
	f := &depFixture{a: a, b: b, v: fakeVerifier{genesis: map[uint32][]byte{nbr: gb, depA: ga}},
		cfg: Config{Self: self, Delay: 3, Neighbors: []Peer{{Shard: nbr}}, Dependencies: []Dependency{{Shard: depA, Via: nbr}}, Timeout: time.Second, Interval: time.Millisecond}}
	a1 := a.add(a.canon[0], nil, blockOpt{signer: "a1", canonical: true})
	a2 := a.add(a1, nil, blockOpt{signer: "a2", canonical: true})
	f.a3x = a.add(a2, nil, blockOpt{signer: "m3", salt: "m3"})
	f.a3 = a.add(a2, nil, blockOpt{salt: "placeholder", canonical: true})
	f.a4 = a.add(f.a3, nil, blockOpt{signer: "a4", canonical: true})
	a.add(f.a4, nil, blockOpt{signer: "a5", canonical: true})
	b1 := b.add(b.canon[0], msgs(1), blockOpt{signer: "b1", canonical: true, refs: map[uint32]core.ID{depA: a1}})
	f.b2ID = b.add(b1, msgs(2), blockOpt{signer: "b2", canonical: true, refs: map[uint32]core.ID{depA: a2}})
	f.oldB3 = b.add(f.b2ID, msgs(3), blockOpt{signer: "b3", canonical: true, refs: map[uint32]core.ID{depA: f.a3x}})
	f.oldTop = f.oldB3
	for h := uint64(4); h <= 8; h++ {
		f.oldTop = b.add(f.oldTop, msgs(h), blockOpt{signer: "b", canonical: true})
	}
	return f
}

// rebuild adds B's rebuilt b3′, b4′ on a3′ and makes it B's canonical chain.
func (f *depFixture) rebuild() {
	f.newB3 = f.b.add(f.b2ID, msgs(3), blockOpt{salt: "rebuilt", canonical: true, refs: map[uint32]core.ID{depA: f.a3}})
	f.newTop = f.b.add(f.newB3, msgs(4), blockOpt{salt: "rebuilt", canonical: true, refs: map[uint32]core.ID{depA: f.a4}})
}

func (f *depFixture) provider(name string, withA bool) *node {
	var a Serving = unavailable{}
	if withA {
		a = f.a
	}
	return &node{name: name, chains: map[uint32]Serving{nbr: f.b, depA: a}, page: 2}
}

func (f *depFixture) open(t *testing.T, path string, providers ...Provider) (*Sync, func()) {
	t.Helper()
	db, e := testbackend.Bolt(t, path).Open(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	st, e := NewStore(context.Background(), db)
	if e != nil {
		t.Fatal(e)
	}
	s, e := New(context.Background(), f.cfg, f.v, st, providers...)
	if e != nil {
		t.Fatal(e)
	}
	return s, func() { db.Close() }
}

func headOf(t *testing.T, s *Sync) Header {
	t.Helper()
	h, e := s.Head(nbr)
	if e != nil {
		t.Fatal(e)
	}
	return h
}

func prefetch(t *testing.T, s *Sync, rounds int) {
	t.Helper()
	for range rounds {
		if e := s.Prefetch(context.Background()); e != nil && !errors.Is(e, ErrUnavailable) {
			t.Fatal(e)
		}
	}
}

func TestDependencyEvidenceSelectsShorterRebuiltBranch(t *testing.T) {
	ctx := context.Background()
	f := newDepFixture()
	dir := t.TempDir()
	s, closeS := f.open(t, filepath.Join(dir, "c.db"), f.provider("b-no-a", false))
	prefetch(t, s, 2)
	if h := headOf(t, s); h.ID != f.oldTop || h.Height != 8 {
		t.Fatalf("old branch not followed: %d", h.Height)
	}
	f.rebuild()

	// 1. No evidence, no lower head: B's rebuilt branch is known (the
	// provider's head reveals it) but A's data is unavailable.
	prefetch(t, s, 3)
	if h := headOf(t, s); h.ID != f.oldTop {
		t.Fatalf("switched to the shorter branch without evidence: %d", h.Height)
	}
	if _, ok := s.header(nbr, f.newTop); !ok {
		t.Fatal("rebuilt branch not discovered")
	}
	if st := s.Stats(); st.Invalidations != 0 {
		t.Fatalf("invalidations without evidence: %+v", st)
	}
	// A two-hop shard is never a neighbor: no reference, header or archive
	// query answers for it.
	if _, e := s.Head(depA); e == nil {
		t.Fatal("dependency shard answered as a neighbor")
	}
	if _, e := s.Serving(depA); e == nil {
		t.Fatal("dependency shard re-served")
	}

	// 2. Evidence arrives through B's archive of A: a3′ is canonical in A,
	// so b3 (on a3x) and its descendants are invalid; C follows b4′ down.
	s.srcs = []source{{p: f.provider("b", true)}}
	prefetch(t, s, 1)
	if h := headOf(t, s); h.ID != f.newTop || h.Height != 4 {
		t.Fatalf("evidence did not move the view to the rebuilt b4′: %d %x", h.Height, h.ID)
	}
	st := s.Stats()
	if st.Invalidations != 1 || st.Reorgs != 1 {
		t.Fatalf("stats %+v", st)
	}
	// The old references are diverged (revocable), and linked rollback
	// finds the change at b3 by hash, as for any reorg.
	if e := s.VerifyReference(ctx, nbr, 3, f.oldB3, f.b2ID); !errors.Is(e, shardcap.ErrDiverged) || !errors.Is(e, ErrNotCanonical) {
		t.Fatalf("old b3 reference: %v", e)
	}
	if at, forked, e := s.Fork(ctx, nbr, f.oldTop); e != nil || !forked || at != 3 {
		t.Fatalf("fork of the old top: %d %v %v", at, forked, e)
	}
	if e := s.VerifyReference(ctx, nbr, 3, f.newB3, f.b2ID); e != nil {
		t.Fatalf("rebuilt b3′: %v", e)
	}
	// Above the rebuilt head C waits; it never reads the abandoned b5.
	if _, e := s.Reference(ctx, nbr, 5); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("slot 5 above the rebuilt head: %v", e)
	}

	// 3. Duplicates: repeated rounds and re-delivered headers change nothing.
	prefetch(t, s, 3)
	for _, id := range []core.ID{f.oldTop, f.newTop, f.oldB3} {
		if _, e := s.Header(ctx, nbr, id); e != nil {
			t.Fatal(e)
		}
	}
	if h := headOf(t, s); h.ID != f.newTop || s.Stats().Reorgs != 1 {
		t.Fatalf("duplicate delivery moved the view: %d %+v", h.Height, s.Stats())
	}

	// 4. Restart offline: the archive replays B and A (A after B) and the
	// choice is the same.
	closeS()
	off, closeOff := f.open(t, filepath.Join(dir, "c.db"))
	if h := headOf(t, off); h.ID != f.newTop {
		t.Fatalf("after restart: %d %x", h.Height, h.ID)
	}
	if e := off.VerifyReference(ctx, nbr, 3, f.oldB3, f.b2ID); !errors.Is(e, shardcap.ErrDiverged) {
		t.Fatalf("after restart old b3: %v", e)
	}
	closeOff()

	// 5. Out of order: a node that first sees the rebuilt branch, then the
	// abandoned one by hash (no evidence yet: the longer branch wins), then
	// the evidence, ends on the same head.
	o, closeO := f.open(t, filepath.Join(dir, "o.db"), f.provider("b", true))
	defer closeO()
	prefetch(t, o, 1)
	if h := headOf(t, o); h.ID != f.newTop {
		t.Fatalf("out of order, first view: %d", h.Height)
	}
	if _, e := o.Header(ctx, nbr, f.oldTop); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, o); h.ID != f.oldTop {
		t.Fatalf("a longer branch without dependency evidence must win: %d", h.Height)
	}
	prefetch(t, o, 1)
	if h := headOf(t, o); h.ID != f.newTop {
		t.Fatalf("out of order, final view: %d", h.Height)
	}

	// 6. Evidence is not sticky: when A's own choice returns to m3's branch,
	// b3 is valid again and the longer branch is followed again.
	x := f.a3x
	for range 4 {
		x = f.a.add(x, nil, blockOpt{signer: "m3", canonical: true})
	}
	prefetch(t, o, 1)
	if h := headOf(t, o); h.ID != f.oldTop {
		t.Fatalf("A back on a3x, B view %d", h.Height)
	}
}

// Evidence never lowers the neighbor's finality checkpoint: a header at or
// below it is not judged, so a finalized block on the abandoned branch keeps
// that branch (the conflict is the neighbor's, reported by its finality, not
// resolved by C).
func TestDependencyEvidenceKeepsFinality(t *testing.T) {
	f := newDepFixture()
	// b9 on the old branch finalizes b4 (above the disputed b3).
	old4 := f.b.canon[4]
	f.b.add(f.oldTop, msgs(9), blockOpt{signer: "b", fin: old4, finHeight: 4, canonical: true})
	s, closeS := f.open(t, filepath.Join(t.TempDir(), "c.db"), f.provider("b", true))
	defer closeS()
	prefetch(t, s, 2)
	f.rebuild()
	prefetch(t, s, 3)
	if h := headOf(t, s); h.Height != 9 {
		t.Fatalf("evidence dropped below the finality checkpoint: head %d", h.Height)
	}
	if !fin(s, old4) {
		t.Fatal("b4 not finalized")
	}
	if s.Stats().Invalidations != 0 {
		t.Fatalf("stats %+v", s.Stats())
	}
}

// The local chain is evidence about itself: a neighbor branch referencing a
// local block other than the local canonical one at that height is invalid
// above the neighbor's checkpoint; at or below it the choice keeps the
// checkpoint and Conflicts raises the alert.
func TestLocalChainEvidence(t *testing.T) {
	ctx := context.Background()
	b, gb := newFakeChain(nbr)
	cfg := Config{Self: self, Delay: 3, Neighbors: []Peer{{Shard: nbr}}, Timeout: time.Second, Interval: time.Millisecond}
	v := fakeVerifier{genesis: map[uint32][]byte{nbr: gb}}
	// Local canonical blocks of self by height; "x" is a block self dropped.
	local := map[uint64]core.ID{0: "l0", 1: "l1", 2: "l2", 3: "l3"}
	fn := func(_ context.Context, h uint64) (core.ID, bool, error) {
		id, ok := local[h]
		return id, ok, nil
	}
	// b4 references self@1 (slot 4 − K): on the old branch the dropped x1.
	var top core.ID = b.canon[0]
	for h := uint64(1); h <= 3; h++ {
		top = b.add(top, msgs(h), blockOpt{signer: "b", canonical: true})
	}
	b3 := top
	old := b.add(b3, msgs(4), blockOpt{signer: "b", canonical: true, refs: map[uint32]core.ID{self: "x1"}})
	old = b.add(old, msgs(5), blockOpt{signer: "b", canonical: true, refs: map[uint32]core.ID{self: "x2"}})
	b.add(b3, msgs(4), blockOpt{salt: "rebuilt", refs: map[uint32]core.ID{self: "l1"}})
	st, _ := NewStore(ctx, nil)
	s, e := New(ctx, cfg, v, st, &node{name: "b", chains: map[uint32]Serving{nbr: b}, page: 2})
	if e != nil {
		t.Fatal(e)
	}
	prefetch(t, s, 2)
	if _, e := s.Header(ctx, nbr, b.raws2id(b3, "rebuilt")); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, s); h.ID != old {
		t.Fatalf("without local evidence the longer branch wins: %d", h.Height)
	}
	if e := s.SetLocal(ctx, fn); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, s); h.Height != 4 || h.Refs[self] != "l1" {
		t.Fatalf("local evidence did not exclude the branch on x1: %d", h.Height)
	}
	if len(s.Conflicts()) != 0 {
		t.Fatal("conflict without finality")
	}
	// Finality covering the old b5 keeps it (checkpoint not lowered) and
	// raises the conflict on the lowest finalized mismatch, b4 on x1.
	fin5 := b.add(old, msgs(6), blockOpt{signer: "b", canonical: true, fin: old, finHeight: 5, refs: map[uint32]core.ID{self: "x3"}})
	prefetch(t, s, 2)
	if h := headOf(t, s); h.ID != fin5 && h.ID != old {
		t.Fatalf("finalized branch dropped: %d", h.Height)
	}
	cs := s.Conflicts()
	if len(cs) != 1 || cs[0].Header.Height != 4 || cs[0].Header.Refs[self] != "x1" || cs[0].Local != "l1" {
		t.Fatalf("conflicts %+v", cs)
	}
}

// raws2id finds the child of parent with salt.
func (c *fakeChain) raws2id(parent core.ID, salt string) core.ID {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, f := range c.byHash {
		if core.ID(f.Parent) == parent && f.Salt == salt {
			return id
		}
	}
	return ""
}
