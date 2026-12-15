package neighbor

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// es is one signer of a member-set epoch ("" signer: placeholder).
type es struct {
	signer string
	epoch  uint32
}

func (f *majFixture) epochBranch(parent core.ID, salt string, signers ...es) []core.ID {
	var out []core.ID
	for _, x := range signers {
		p := f.b.byHash[parent]
		parent = f.b.add(parent, msgs(p.Height+1), blockOpt{signer: x.signer, epoch: x.epoch, salt: salt})
		out = append(out, parent)
	}
	return out
}

func newMaj7() *majFixture {
	f := newMajFixture()
	f.cfg.Neighbors[0].Majority = 4 // 7 members per epoch
	return f
}

// Majority is counted per member-set epoch: three signers of the old set
// and three of the new one are no majority of either, so they never justify
// a lower head; four of the new set do.
func TestMajorityCountedPerEpoch(t *testing.T) {
	ctx := context.Background()
	f := newMaj7()
	long := f.epochBranch(f.b2, "long", es{"o6", 0}, es{}, es{}, es{}, es{}, es{}, es{}, es{})                          // 3..10, one signer
	mixed := f.epochBranch(f.b2, "mixed", es{"o0", 0}, es{"o1", 0}, es{"o2", 0}, es{"n0", 1}, es{"n1", 1}, es{"n2", 1}) // 3..8
	s, closeS := f.open(t, filepath.Join(t.TempDir(), "c.db"), f.provider())
	defer closeS()
	for _, id := range []core.ID{long[7], mixed[5]} {
		if _, e := s.Header(ctx, nbr, id); e != nil {
			t.Fatal(e)
		}
	}
	if h := headOf(t, s); h.ID != long[7] || s.Stats().Lower != 0 {
		t.Fatalf("old 3 + new 3 lowered the head to %d", h.Height)
	}
	// The same six signers in one epoch would be a majority: the count is
	// per epoch, not merely per signer.
	same := f.epochBranch(f.b2, "same", es{"o0", 0}, es{"o1", 0}, es{"o2", 0}, es{"o3", 0})
	if _, e := s.Header(ctx, nbr, same[3]); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, s); h.ID != same[3] {
		t.Fatalf("four signers of one epoch did not reselect: %d", h.Height)
	}
	// Four of the new set on the mixed branch: it reselects too, and
	// reached its majority (height 9) later than "same" (height 6).
	more := f.epochBranch(mixed[5], "mixed", es{"n3", 1})
	if _, e := s.Header(ctx, nbr, more[0]); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, s); h.ID != same[3] {
		t.Fatalf("earlier per-epoch majority not kept: %d", h.Height)
	}
	// Without "same", the new set's fourth signer makes the mixed branch win.
	g := newMaj7()
	gl := g.epochBranch(g.b2, "long", es{"o6", 0}, es{}, es{}, es{}, es{}, es{}, es{}, es{})
	gm := g.epochBranch(g.b2, "mixed", es{"o0", 0}, es{"o1", 0}, es{"o2", 0}, es{"n0", 1}, es{"n1", 1}, es{"n2", 1})
	r, closeR := g.open(t, filepath.Join(t.TempDir(), "r.db"), g.provider())
	defer closeR()
	for _, id := range []core.ID{gl[7], gm[5]} {
		if _, e := r.Header(ctx, nbr, id); e != nil {
			t.Fatal(e)
		}
	}
	if headOf(t, r).ID != gl[7] {
		t.Fatal("3+3 switched")
	}
	gn := g.epochBranch(gm[5], "mixed", es{"n3", 1})
	if _, e := r.Header(ctx, nbr, gn[0]); e != nil {
		t.Fatal(e)
	}
	if h := headOf(t, r); h.ID != gn[0] || r.Stats().Lower != 1 {
		t.Fatalf("new-epoch 4 did not reselect: %d", h.Height)
	}
}

func permutations(n int) [][]int {
	if n == 1 {
		return [][]int{{0}}
	}
	var out [][]int
	for _, p := range permutations(n - 1) {
		for i := 0; i <= len(p); i++ {
			q := append(append(append([]int{}, p[:i]...), n-1), p[i:]...)
			out = append(out, q)
		}
	}
	return out
}

// Three branches with different fork points, replayed in every order of
// arrival (branch by branch, and header by header round-robin), select the
// same head, also after duplicates and an offline restart:
//
//	X: from b2, heights 3..10, one signer (longest)
//	Y: from X3, heights 4..7, four signers of epoch 1 (majority at 7)
//	Z: from X4, heights 5..10, three of epoch 0 and three of epoch 1
//
// Y wins: it is the only branch with a per-epoch majority above any fork.
func TestThreeBranchesEveryOrder(t *testing.T) {
	ctx := context.Background()
	f := newMaj7()
	x := f.epochBranch(f.b2, "X", es{"m6", 0}, es{}, es{}, es{}, es{}, es{}, es{}, es{})
	y := f.epochBranch(x[0], "Y", es{"n0", 1}, es{"n1", 1}, es{"n2", 1}, es{"n3", 1})
	z := f.epochBranch(x[1], "Z", es{"o0", 0}, es{"o1", 0}, es{"o2", 0}, es{"n4", 1}, es{"n5", 1}, es{"n6", 1})
	branches := [][]core.ID{x, y, z}
	want := y[3]
	dir := t.TempDir()
	run := 0
	check := func(name string, deliver func(s *Sync)) {
		run++
		path := filepath.Join(dir, fmt.Sprintf("%d.db", run))
		s, closeS := f.open(t, path, f.provider())
		deliver(s)
		deliver(s) // duplicates
		if h := headOf(t, s); h.ID != want {
			t.Fatalf("%s: head %d %x", name, h.Height, h.ID[:4])
		}
		closeS()
		off, closeOff := f.open(t, path)
		if h := headOf(t, off); h.ID != want {
			t.Fatalf("%s after restart: head %d", name, h.Height)
		}
		closeOff()
	}
	for _, order := range permutations(3) {
		// Branch by branch: each tip by hash (ancestors fetched first).
		check(fmt.Sprint("tips ", order), func(s *Sync) {
			for _, i := range order {
				b := branches[i]
				if _, e := s.Header(ctx, nbr, b[len(b)-1]); e != nil {
					t.Fatal(e)
				}
			}
		})
		// Header by header, round-robin over the branches in this order.
		check(fmt.Sprint("interleaved ", order), func(s *Sync) {
			for k := 0; k < 8; k++ {
				for _, i := range order {
					if b := branches[i]; k < len(b) {
						if _, e := s.Header(ctx, nbr, b[k]); e != nil {
							t.Fatal(e)
						}
					}
				}
			}
		})
	}
	if run != 12 {
		t.Fatalf("%d runs", run)
	}
}

// Rollback never deletes a lock target (a lock is not finality: nothing is
// finalized by it and the neighbor view is free to move, but the ledger
// keeps the target and its head until a safe path exists).
type rbBlock struct{ id, parent core.ID }

func (b rbBlock) ID() core.ID { return b.id }

type rbLedger struct {
	head    core.ID
	blocks  map[core.ID]rbBlock
	rewinds int
}

func (l *rbLedger) Protocol() core.ProtocolDescriptor     { return core.ProtocolDescriptor{} }
func (l *rbLedger) Head(context.Context) (core.ID, error) { return l.head, nil }
func (l *rbLedger) Block(_ context.Context, id core.ID) (core.Block, error) {
	b, ok := l.blocks[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	return b, nil
}
func (l *rbLedger) Receipt(context.Context, core.ID) (core.Receipt, error) {
	return core.Receipt{}, core.ErrNotFound
}
func (l *rbLedger) Rewind(_ context.Context, to core.ID) (chaincap.BranchChange, error) {
	ch := chaincap.BranchChange{OldHead: l.head, NewHead: to}
	for id := l.head; id != to; {
		b := l.blocks[id]
		ch.Detached = append(ch.Detached, b)
		delete(l.blocks, id)
		id = b.parent
	}
	l.head = to
	l.rewinds++
	return ch, nil
}

type rbProto struct{ stale core.ID }

func (p rbProto) Stale(context.Context, core.ChainStore, core.ID) (core.ID, error) {
	return p.stale, nil
}
func (rbProto) Settled(context.Context, core.Block) error           { return nil }
func (rbProto) Parent(b core.Block) (core.ID, error)                { return b.(rbBlock).parent, nil }
func (rbProto) Transactions(core.Block) ([]core.Transaction, error) { return nil, nil }

type rbLocks struct{ ids []core.ID }

func (l *rbLocks) LockTargets(context.Context) ([]core.ID, error) { return l.ids, nil }

type rbPool struct{ core.Mempool }

var _ shardcap.Revalidator = rbProto{}

func TestRollbackKeepsLockTarget(t *testing.T) {
	ctx := context.Background()
	newLedger := func() *rbLedger {
		l := &rbLedger{blocks: map[core.ID]rbBlock{}}
		parent := core.ID("")
		for h := 0; h <= 10; h++ {
			id := core.ID(fmt.Sprintf("c%d", h))
			l.blocks[id] = rbBlock{id, parent}
			parent, l.head = id, id
		}
		return l
	}
	p := rbProto{stale: "c6"} // C6 references the losing neighbor branch
	// Lock target above the stale block: refused, ledger untouched.
	l := newLedger()
	ch, e := Rewind(ctx, p, l, "c8")
	if !errors.Is(e, ErrLockConflict) || l.rewinds != 0 || l.head != "c10" || len(ch.Detached) != 0 {
		t.Fatalf("lock target deleted: %v rewinds %d head %s", e, l.rewinds, l.head)
	}
	// The stale block itself is the target: refused too.
	if _, e := Rewind(ctx, p, l, "c6"); !errors.Is(e, ErrLockConflict) {
		t.Fatal(e)
	}
	// A target below the stale block survives the rollback: allowed.
	if ch, e := Rewind(ctx, p, l, "c5"); e != nil || l.head != "c5" || len(ch.Detached) != 5 {
		t.Fatalf("safe rollback refused: %v head %s", e, l.head)
	}
	// The worker reports and retries, and proceeds once the lock moves to a
	// safe target (S5.9 decides when that is).
	l = newLedger()
	locks := &rbLocks{ids: []core.ID{"c9"}}
	w, e := NewRollback(RollbackConfig{}, RollbackDeps{Protocol: p, Ledger: l, Pool: rbPool{}, Locks: locks})
	if e != nil {
		t.Fatal(e)
	}
	for range 2 {
		if _, e := w.Check(ctx); !errors.Is(e, ErrLockConflict) {
			t.Fatal(e)
		}
	}
	if st := w.Stats(); st.LockHeld == "" || st.Halted != "" || st.Rewinds != 0 || l.head != "c10" {
		t.Fatalf("stats %+v head %s", st, l.head)
	}
	locks.ids = []core.ID{"c4"}
	if ch, e := w.Check(ctx); e != nil || len(ch.Detached) != 5 {
		t.Fatalf("after the lock moved: %v", e)
	}
	if st := w.Stats(); st.LockHeld != "" || st.Rewinds != 1 {
		t.Fatalf("stats %+v", st)
	}
}
