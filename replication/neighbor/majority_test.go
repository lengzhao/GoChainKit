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

// S5.6 (Rock's simplified direction): a shard follows a neighbor's branch
// change using only the neighbor's own signatures and its local chain,
// never a third shard. Self 1, neighbor B = 0 with 4 members, majority 3,
// K = 3.

type majFixture struct {
	b   *fakeChain
	v   fakeVerifier
	cfg Config
	b2  core.ID
}

func newMajFixture() *majFixture {
	b, gb := newFakeChain(nbr)
	f := &majFixture{b: b, v: fakeVerifier{genesis: map[uint32][]byte{nbr: gb}},
		cfg: Config{Self: self, Delay: 3, Neighbors: []Peer{{Shard: nbr, Majority: 3}}, Timeout: time.Second, Interval: time.Millisecond}}
	b1 := b.add(b.canon[0], msgs(1), blockOpt{signer: "s0", canonical: true})
	f.b2 = b.add(b1, msgs(2), blockOpt{signer: "s1", canonical: true})
	return f
}

// branch extends parent with one block per signer ("" = unsigned
// placeholder), the last one canonical at the provider when canonical.
func (f *majFixture) branch(parent core.ID, salt string, canonical bool, signers ...string) []core.ID {
	var out []core.ID
	for _, sg := range signers {
		p := f.b.byHash[parent]
		parent = f.b.add(parent, msgs(p.Height+1), blockOpt{signer: sg, salt: salt, canonical: canonical})
		out = append(out, parent)
	}
	return out
}

func (f *majFixture) open(t *testing.T, path string, providers ...Provider) (*Sync, func()) {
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

func (f *majFixture) provider() *node {
	return &node{name: "b", chains: map[uint32]Serving{nbr: f.b}, page: 2}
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

func kinds(cs []DependencyConflict) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Kind)
	}
	return out
}

// A minority-signed longer branch (a partitioned member alone) is replaced
// by a shorter branch once, and only once, the latter carries a direct
// signer majority above the fork. Order, duplicates and restart do not
// change the choice.
func TestShorterBranchNeedsSignerMajority(t *testing.T) {
	ctx := context.Background()
	f := newMajFixture()
	dir := t.TempDir()
	old := f.branch(f.b2, "minority", true, "s3", "", "", "s3", "", "") // 3..8, one signer
	s, closeS := f.open(t, filepath.Join(dir, "c.db"), f.provider())
	prefetch(t, s, 2)
	if h := headOf(t, s); h.ID != old[5] {
		t.Fatalf("old branch not followed: %d", h.Height)
	}
	// Two signers on the shorter branch: no evidence, no lower head.
	nw := f.branch(f.b2, "majority", true, "s0", "s1") // 3, 4
	prefetch(t, s, 2)
	if _, ok := s.header(nbr, nw[1]); !ok {
		t.Fatal("shorter branch not discovered")
	}
	if h := headOf(t, s); h.ID != old[5] || s.Stats().Lower != 0 {
		t.Fatalf("lower head without a signer majority: %d", h.Height)
	}
	// The third distinct signer: the shorter branch carries the majority.
	nw = append(nw, f.branch(nw[1], "majority", true, "s2")...) // 5
	prefetch(t, s, 1)
	if h := headOf(t, s); h.ID != nw[2] || h.Height != 5 {
		t.Fatalf("majority branch not followed: %d", h.Height)
	}
	if st := s.Stats(); st.Lower != 1 || st.Reorgs != 1 {
		t.Fatalf("stats %+v", st)
	}
	if e := s.VerifyReference(ctx, nbr, 3, old[0], f.b2); !errors.Is(e, shardcap.ErrDiverged) || !errors.Is(e, ErrNotCanonical) {
		t.Fatalf("old reference: %v", e)
	}
	if at, forked, e := s.Fork(ctx, nbr, old[5]); e != nil || !forked || at != 3 {
		t.Fatalf("fork %d %v %v", at, forked, e)
	}
	if _, e := s.Reference(ctx, nbr, 6); !errors.Is(e, ErrUnavailable) {
		t.Fatalf("slot 6 above the new head: %v", e)
	}
	// Duplicates.
	prefetch(t, s, 3)
	for _, id := range []core.ID{old[5], old[0], nw[2]} {
		if _, e := s.Header(ctx, nbr, id); e != nil {
			t.Fatal(e)
		}
	}
	if h := headOf(t, s); h.ID != nw[2] || s.Stats().Reorgs != 1 {
		t.Fatalf("duplicates moved the view: %d %+v", h.Height, s.Stats())
	}
	// Restart offline.
	closeS()
	off, closeOff := f.open(t, filepath.Join(dir, "c.db"))
	if h := headOf(t, off); h.ID != nw[2] {
		t.Fatalf("after restart %d", h.Height)
	}
	closeOff()
	// Out of order: majority branch first, the longer minority one by hash.
	o, closeO := f.open(t, filepath.Join(dir, "o.db"), f.provider())
	defer closeO()
	prefetch(t, o, 1)
	if _, e := o.Header(ctx, nbr, old[5]); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, o); h.ID != nw[2] {
		t.Fatalf("out of order: %d", h.Height)
	}
	if len(o.Conflicts()) != 0 {
		t.Fatalf("alerts %v", kinds(o.Conflicts()))
	}
}

// Both branches carry a signer majority (the C167 counterexample: the old
// branch was signed by B's members before B rebuilt): a temporary
// reselection never displaces history the majority signed first, even when
// the rebuilt branch becomes longer, so the dependent keeps its lock targets
// and anchors; DoubleMajority alerts.
func TestDoubleMajorityKeepsFirstSignedHistory(t *testing.T) {
	f := newMajFixture()
	old := f.branch(f.b2, "old", true, "s2", "s3", "s0", "s1", "s2") // 3..7, majority at 5
	s, closeS := f.open(t, filepath.Join(t.TempDir(), "c.db"), f.provider())
	defer closeS()
	prefetch(t, s, 2)
	// Rebuilt: placeholders where the members already signed, then signed
	// blocks above their old heights; longer and with a majority at 10.
	nw := f.branch(f.b2, "rebuilt", true, "", "", "", "", "", "s3", "s0", "s1", "s2") // 3..11
	prefetch(t, s, 3)
	if h := headOf(t, s); h.ID != old[4] {
		t.Fatalf("rebuilt branch displaced first-signed history: %d", h.Height)
	}
	cs := s.Conflicts()
	if len(cs) != 1 || cs[0].Kind != DoubleMajority || cs[0].Header.ID != old[4] || cs[0].Other.ID != nw[8] {
		t.Fatalf("alerts %+v", kinds(cs))
	}
	if s.Stats().Lower != 0 || s.Stats().Reorgs != 0 {
		t.Fatalf("stats %+v", s.Stats())
	}
	// Default (majority 0): the plain score follows the longer branch.
	f.cfg.Neighbors[0].Majority = 0
	d, closeD := f.open(t, filepath.Join(t.TempDir(), "d.db"), f.provider())
	defer closeD()
	prefetch(t, d, 2)
	if _, e := d.Header(context.Background(), nbr, old[4]); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, d); h.ID != nw[8] {
		t.Fatalf("default choice changed: %d", h.Height)
	}
}

// The neighbor's finality checkpoint bounds the choice: a majority branch
// that does not descend from it is never selected.
func TestSignerMajorityKeepsFinality(t *testing.T) {
	f := newMajFixture()
	old := f.branch(f.b2, "old", true, "s3", "")
	fin := f.b.add(old[1], msgs(5), blockOpt{signer: "s3", fin: old[0], finHeight: 3, canonical: true})
	s, closeS := f.open(t, filepath.Join(t.TempDir(), "c.db"), f.provider())
	defer closeS()
	prefetch(t, s, 2)
	f.branch(f.b2, "majority", true, "s0", "s1", "s2")
	prefetch(t, s, 3)
	if h := headOf(t, s); h.ID != fin {
		t.Fatalf("left the finalized branch: %d", h.Height)
	}
}

// The local chain is evidence about itself: a neighbor branch referencing a
// local block other than the local canonical one is invalid above the
// neighbor's checkpoint; at or below it the checkpoint stays and
// FinalizedDroppedRef alerts.
func TestLocalChainEvidence(t *testing.T) {
	ctx := context.Background()
	f := newMajFixture()
	f.cfg.Neighbors[0].Majority = 0
	local := map[uint64]core.ID{0: "l0", 1: "l1", 2: "l2", 3: "l3"}
	fn := func(_ context.Context, h uint64) (core.ID, bool, error) {
		id, ok := local[h]
		return id, ok, nil
	}
	b3 := f.b.add(f.b2, msgs(3), blockOpt{signer: "s2", canonical: true})
	// b4 references self@1 (slot 4 − K): the old branch the dropped x1.
	o4 := f.b.add(b3, msgs(4), blockOpt{signer: "s3", canonical: true, refs: map[uint32]core.ID{self: "x1"}})
	o5 := f.b.add(o4, msgs(5), blockOpt{signer: "s0", canonical: true, refs: map[uint32]core.ID{self: "x2"}})
	n4 := f.b.add(b3, msgs(4), blockOpt{salt: "rebuilt", refs: map[uint32]core.ID{self: "l1"}})
	s, closeS := f.open(t, filepath.Join(t.TempDir(), "c.db"), f.provider())
	defer closeS()
	prefetch(t, s, 2)
	if _, e := s.Header(ctx, nbr, n4); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, s); h.ID != o5 {
		t.Fatalf("without local evidence the longer branch wins: %d", h.Height)
	}
	if e := s.SetLocal(ctx, fn); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, s); h.ID != n4 || s.Stats().Lower != 1 {
		t.Fatalf("local evidence did not exclude the branch on x1: %d", h.Height)
	}
	if len(s.Conflicts()) != 0 {
		t.Fatal("alert without finality")
	}
	fin := f.b.add(o5, msgs(6), blockOpt{signer: "s1", canonical: true, fin: o5, finHeight: 5, refs: map[uint32]core.ID{self: "x3"}})
	prefetch(t, s, 2)
	if h := headOf(t, s); h.ID != fin && h.ID != o5 {
		t.Fatalf("finalized branch dropped: %d", h.Height)
	}
	cs := s.Conflicts()
	if len(cs) != 1 || cs[0].Kind != FinalizedDroppedRef || cs[0].Header.ID != o4 || cs[0].Local != "l1" {
		t.Fatalf("alerts %+v", cs)
	}
}
