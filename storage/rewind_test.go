package storage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

// Rewind (dependency invalidation): the head moves back to an ancestor, the
// detached blocks and every side block above them are deleted with their
// confirmed index entries, other side branches stay, and the result
// survives a restart's branch validation.
func TestRewindDropsInvalidatedBlocks(t *testing.T) {
	p := weightedFormat{workFormat{testprotocol.New("rewind")}}
	path := filepath.Join(t.TempDir(), "rewind.db")
	c := newSideChain(t, p, path, SideBranchConfig{})
	main := c.chain(c.g, 5, 4) // g m1 … m5
	above := c.add(main[3], 1) // weak side block on m3, above the cut
	below := c.add(main[1], 1) // weak side block on m1, below the cut
	txs := func(id core.ID) []core.Transaction {
		b, e := c.s.Block(c.ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		out, e := p.Transactions(b)
		if e != nil {
			t.Fatal(e)
		}
		return out
	}
	moved := txs(main[3])
	kept := txs(main[2])
	if _, e := c.s.Transaction(c.ctx, moved[0].ID()); e != nil {
		t.Fatalf("transaction of m3 not indexed before the rewind: %v", e)
	}
	if _, e := c.s.Rewind(c.ctx, below); e == nil {
		t.Fatal("rewind onto a side block accepted")
	}
	if ch, e := c.s.Rewind(c.ctx, main[5]); e != nil || ch.OldHead != ch.NewHead || len(ch.Detached) != 0 {
		t.Fatalf("rewind to the head: %+v %v", ch, e)
	}
	ch, e := c.s.Rewind(c.ctx, main[2])
	if e != nil {
		t.Fatal(e)
	}
	if ch.NewHead != main[2] || len(ch.Detached) != 3 || ch.Detached[0].ID() != main[5] || ch.Detached[2].ID() != main[3] || len(ch.Attached) != 0 {
		t.Fatalf("change %+v", ch)
	}
	check := func() {
		t.Helper()
		if c.head() != main[2] {
			t.Fatal("head not rewound")
		}
		for _, id := range []core.ID{main[3], main[4], main[5], above} {
			if _, e := c.s.Block(c.ctx, id); !errors.Is(e, core.ErrNotFound) {
				t.Fatalf("invalidated block kept: %v", e)
			}
		}
		if _, e := c.s.Block(c.ctx, below); e != nil {
			t.Fatalf("unrelated side block dropped: %v", e)
		}
		if _, e := c.s.Transaction(c.ctx, moved[0].ID()); !errors.Is(e, core.ErrNotFound) {
			t.Fatalf("detached transaction still indexed: %v", e)
		}
		if _, e := c.s.Transaction(c.ctx, kept[0].ID()); e != nil {
			t.Fatalf("canonical transaction lost: %v", e)
		}
	}
	check()
	if e := c.s.Stop(c.ctx); e != nil {
		t.Fatal(e)
	}
	c = newSideChain(t, p, path, SideBranchConfig{})
	c.seq = 100
	defer c.s.Stop(c.ctx)
	check()
	// The chain grows again from the rewound head.
	next := c.add(main[2], 4)
	if c.head() != next {
		t.Fatal("chain does not extend the rewound head")
	}
}

// A rewind must not forget finality the old head observed: when the block
// that carried the certificate finalizing B128 (here "certify" at 130) is
// invalidated and the head returns to B129, whose own record finalizes less,
// B128 stays a persisted lower bound. Conflicting branches from below it are
// never adopted, a further rewind below it fails, also after a restart.
func TestRewindKeepsObservedFinality(t *testing.T) {
	ctx := context.Background()
	p := linearFormat{testprotocol.New("rewind-floor")}
	policy := delayedFinalityPolicy{heightPolicy{p: p}}
	path := filepath.Join(t.TempDir(), "floor.db")
	open := func() *KVStore {
		v, e := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p, Policy: policy})
		if e != nil {
			t.Fatal(e)
		}
		if e = v.Start(ctx); e != nil {
			t.Fatal(e)
		}
		return v
	}
	s := open()
	defer func() { s.Stop(ctx) }()
	build := func(parent core.ID, label string) core.ID {
		t.Helper()
		pb, _ := s.Block(ctx, parent)
		d, _ := p.Draft(ctx, pb, []core.Transaction{testprotocol.Tx{Label: label}})
		snap, _ := s.Snapshot(ctx, parent)
		r, e := (testprotocol.Executor{P: p}).Execute(ctx, snap, d)
		snap.Close()
		if e != nil {
			t.Fatal(e)
		}
		b, _ := p.Finalize(ctx, d, r)
		r.BlockID = b.ID()
		if _, e = s.Import(ctx, parent, b, r); e != nil {
			t.Fatal(e)
		}
		return b.ID()
	}
	g, _ := s.Head(ctx)
	b127 := build(g, "b127")
	b128 := build(b127, "b128")
	b129 := build(b128, "b129")
	b130 := build(b129, "certify") // finalizes b128
	build(b130, "b131")
	if _, e := s.Rewind(ctx, b129); e != nil {
		t.Fatal(e)
	}
	head := func() core.ID { h, _ := s.Head(ctx); return h }
	conflict := func(tag string, want core.ID) {
		t.Helper()
		id := b127
		for i := range 6 {
			id = build(id, fmt.Sprint(tag, i))
		}
		if head() != want {
			t.Fatalf("%s: a branch without the observed final B128 was adopted", tag)
		}
	}
	conflict("y", b129)
	// Continuous rewinds: down to B128 itself is fine, below it is not.
	if _, e := s.Rewind(ctx, b128); e != nil {
		t.Fatal(e)
	}
	if e := s.CheckRewind(ctx, b127); !errors.Is(e, chaincap.ErrBelowFinality) {
		t.Fatalf("check below the observed final: %v", e)
	}
	if _, e := s.Rewind(ctx, b127); !errors.Is(e, chaincap.ErrBelowFinality) {
		t.Fatalf("rewind below the observed final: %v", e)
	}
	if e := s.CheckRewind(ctx, b128); e != nil || head() != b128 {
		t.Fatalf("check at the bound: %v", e)
	}
	s.Stop(ctx)
	s = open()
	if head() != b128 {
		t.Fatal("head changed across restart")
	}
	conflict("z", b128)
	if _, e := s.Rewind(ctx, b127); !errors.Is(e, chaincap.ErrBelowFinality) {
		t.Fatalf("restart forgot the bound: %v", e)
	}
	// The chain still grows on top of the bound.
	if next := build(b128, "b129'"); head() != next {
		t.Fatal("chain does not extend above the bound")
	}
}

// The floor is never silently dropped: a corrupt record stops imports,
// switches, rewinds and start-up without moving the head, and a floor that
// is not an ancestor of the head refuses start-up.
func TestFinalityFloorFailuresStopTheLedger(t *testing.T) {
	ctx := context.Background()
	p := linearFormat{testprotocol.New("floor-failures")}
	policy := delayedFinalityPolicy{heightPolicy{p: p}}
	path := filepath.Join(t.TempDir(), "floor.db")
	open := func() (*KVStore, error) {
		v, e := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p, Policy: policy})
		if e != nil {
			t.Fatal(e)
		}
		return v, v.Start(ctx)
	}
	s, e := open()
	if e != nil {
		t.Fatal(e)
	}
	block := func(parent core.ID, label string) (core.Block, core.ExecutionResult) {
		pb, _ := s.Block(ctx, parent)
		d, _ := p.Draft(ctx, pb, []core.Transaction{testprotocol.Tx{Label: label}})
		snap, _ := s.Snapshot(ctx, parent)
		r, e := (testprotocol.Executor{P: p}).Execute(ctx, snap, d)
		snap.Close()
		if e != nil {
			t.Fatal(e)
		}
		b, _ := p.Finalize(ctx, d, r)
		r.BlockID = b.ID()
		return b, r
	}
	build := func(parent core.ID, label string) core.ID {
		b, r := block(parent, label)
		if _, e := s.Import(ctx, parent, b, r); e != nil {
			t.Fatal(e)
		}
		return b.ID()
	}
	g, _ := s.Head(ctx)
	b1 := build(g, "b1")
	b2 := build(b1, "b2")
	b3 := build(b2, "b3")
	b4 := build(b3, "certify") // finalizes b2
	build(b4, "b5")
	side := build(b1, "side") // lower score: stays a side block
	if _, e := s.Rewind(ctx, b3); e != nil {
		t.Fatal(e)
	}
	setFloor := func(raw []byte) {
		t.Helper()
		if e := s.db.Update(ctx, func(tx capstorage.Writer) error { return tx.Put("meta", []byte(floorKey), raw) }); e != nil {
			t.Fatal(e)
		}
	}
	head := func() core.ID { h, _ := s.Head(ctx); return h }
	// Corrupt record: nothing moves.
	setFloor([]byte{0xff, 0x01})
	if b, r := block(b3, "b4'"); func() error { _, e := s.Import(ctx, b3, b, r); return e }() == nil {
		t.Fatal("import with an unreadable floor accepted")
	}
	if _, e := s.Rewind(ctx, b2); e == nil {
		t.Fatal("rewind with an unreadable floor accepted")
	}
	if head() != b3 {
		t.Fatal("head moved while the floor was unreadable")
	}
	s.Stop(ctx)
	if s, e = open(); e == nil {
		s.Stop(ctx)
		t.Fatal("start-up with an unreadable floor accepted")
	}
	// A floor off the head's chain.
	raw, e := encode(side)
	if e != nil {
		t.Fatal(e)
	}
	db, e := testbackend.Bolt(t, path).Open(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = db.Update(ctx, func(tx capstorage.Writer) error { return tx.Put("meta", []byte(floorKey), raw) }); e != nil {
		t.Fatal(e)
	}
	db.Close()
	if s, e = open(); e == nil || !strings.Contains(e.Error(), "not an ancestor") {
		if e == nil {
			s.Stop(ctx)
		}
		t.Fatalf("start-up with a non-ancestor floor: %v", e)
	}
}
