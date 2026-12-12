package storage

import (
	"context"
	"errors"
	"math/big"
	"path/filepath"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

// weightedFormat derives block work from the first record's body length, so
// tests choose each block's work. Genesis has zero work.
type weightedFormat struct{ workFormat }

func (weightedFormat) Work(b core.Block) (*big.Int, error) {
	f := b.(testprotocol.Frame)
	if f.Revision == 0 {
		return big.NewInt(0), nil
	}
	if len(f.Records) == 0 {
		return big.NewInt(1), nil
	}
	return big.NewInt(int64(len(f.Records[0].Body))), nil
}

// evictableFormat additionally makes the side-branch pruning promise.
type evictableFormat struct{ weightedFormat }

func (evictableFormat) AllowsSideBranchPruning() bool { return true }

type sideChain struct {
	t   *testing.T
	ctx context.Context
	p   core.Protocol
	s   *KVStore
	g   core.ID
	seq int
}

func newSideChain(t *testing.T, p core.Protocol, path string, c SideBranchConfig) *sideChain {
	t.Helper()
	ctx := context.Background()
	s, e := NewKV(KVConfig{SideBranches: c}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(ctx); e != nil {
		t.Fatal(e)
	}
	g, e := s.Head(ctx)
	if e != nil {
		t.Fatal(e)
	}
	return &sideChain{t: t, ctx: ctx, p: p, s: s, g: g}
}

// block builds a child of parent whose work is the given weight.
func (c *sideChain) block(parent core.ID, weight int) (core.Block, core.ExecutionResult) {
	c.t.Helper()
	c.seq++
	pb, e := c.s.Block(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	body := make([]byte, weight)
	body[0] = byte(c.seq)
	f := c.p
	d, e := f.Draft(c.ctx, pb, []core.Transaction{testprotocol.Tx{Label: string(rune('a' + c.seq%26)), Body: body}})
	if e != nil {
		c.t.Fatal(e)
	}
	snap, e := c.s.Snapshot(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	r, e := (testprotocol.Executor{P: c.p}).Execute(c.ctx, snap, d)
	snap.Close()
	if e != nil {
		c.t.Fatal(e)
	}
	b, e := f.Finalize(c.ctx, d, r)
	if e != nil {
		c.t.Fatal(e)
	}
	r.BlockID = b.ID()
	return b, r
}

// add imports a child of parent and fails on any error.
func (c *sideChain) add(parent core.ID, weight int) core.ID {
	c.t.Helper()
	b, r := c.block(parent, weight)
	if e := c.s.AdmitBranch(c.ctx, parent, b); e != nil {
		c.t.Fatalf("admit: %v", e)
	}
	if _, e := c.s.Import(c.ctx, parent, b, r); e != nil {
		c.t.Fatalf("import: %v", e)
	}
	return b.ID()
}

// refuse expects both the pre-check and the import to refuse for reason.
func (c *sideChain) refuse(parent core.ID, weight int, reason string) {
	c.t.Helper()
	b, r := c.block(parent, weight)
	var side *chaincap.SideBranchError
	if e := c.s.AdmitBranch(c.ctx, parent, b); !errors.As(e, &side) || side.Reason != reason {
		c.t.Fatalf("admit: want %s, got %v", reason, e)
	}
	if _, e := c.s.Import(c.ctx, parent, b, r); !errors.As(e, &side) || side.Reason != reason {
		c.t.Fatalf("import: want %s, got %v", reason, e)
	}
	if _, e := c.s.Block(c.ctx, b.ID()); !errors.Is(e, core.ErrNotFound) {
		c.t.Fatalf("refused block stored: %v", e)
	}
}

func (c *sideChain) chain(parent core.ID, n, weight int) []core.ID {
	ids := []core.ID{parent}
	for i := 0; i < n; i++ {
		ids = append(ids, c.add(ids[len(ids)-1], weight))
	}
	return ids
}

func (c *sideChain) head() core.ID {
	c.t.Helper()
	h, e := c.s.Head(c.ctx)
	if e != nil {
		c.t.Fatal(e)
	}
	return h
}

func TestSideBranchForkDepthRejectedBeforeExecution(t *testing.T) {
	p := weightedFormat{workFormat{testprotocol.New("side-depth")}}
	c := newSideChain(t, p, filepath.Join(t.TempDir(), "depth.db"), SideBranchConfig{MaxForkDepth: 3})
	defer c.s.Stop(c.ctx)
	main := c.chain(c.g, 6, 1) // g m1..m6, head distance: m6=0 .. m3=3, m2=4
	c.refuse(main[2], 1, chaincap.SideForkDepth)
	c.refuse(c.g, 1, chaincap.SideForkDepth)
	side := c.add(main[3], 1) // fork at distance 3: inside the window
	c.add(side, 1)
	// Unknown parents remain unknown, not depth failures.
	b, _ := c.block(main[3], 1)
	if e := c.s.AdmitBranch(c.ctx, "missing", b); !errors.Is(e, core.ErrNotFound) {
		t.Fatalf("unknown parent: %v", e)
	}
}

func TestSideBranchWeakWorkRejected(t *testing.T) {
	p := weightedFormat{workFormat{testprotocol.New("side-weak")}}
	c := newSideChain(t, p, filepath.Join(t.TempDir(), "weak.db"), SideBranchConfig{})
	defer c.s.Stop(c.ctx)
	main := c.chain(c.g, 3, 8)                          // work 8 per block
	c.refuse(main[2], 1, chaincap.SideWeakBranch)       // 1 < 25% of 8
	c.refuse(main[1], 1, chaincap.SideWeakBranch)       // 1 < 25% of 8 at the same height
	weak := c.add(main[1], 2)                           // 2 = 25% of 8: admitted
	c.refuse(weak, 1, chaincap.SideWeakBranch)          // 3 < 25% of 16
	c.add(weak, 6)                                      // 8 >= 25% of 16
	if heavy := c.add(main[2], 20); c.head() != heavy { // the policy switches: exempt
		t.Fatal("heavier branch not canonical")
	}
}

func TestSideBranchCapacityRejectsWithoutEvictionPromise(t *testing.T) {
	p := weightedFormat{workFormat{testprotocol.New("side-cap")}}
	c := newSideChain(t, p, filepath.Join(t.TempDir(), "cap.db"), SideBranchConfig{MaxBlocks: 2, MaxForkDepth: 2})
	defer c.s.Stop(c.ctx)
	main := c.chain(c.g, 2, 4)
	c.add(main[1], 4)
	c.add(main[1], 4)
	c.refuse(main[1], 4, chaincap.SideLimit)
	// Blocks the policy would switch to and head extensions are not side blocks.
	heavy := c.add(main[1], 9)
	if c.head() != heavy {
		t.Fatal("heavier block not canonical")
	}
	// Branches left behind by the window are kept without the promise, so the
	// ledger stays full (the reorg detached m2: three side blocks).
	tip := c.chain(heavy, 4, 4)
	c.refuse(tip[3], 4, chaincap.SideLimit)
}

func TestSideBranchEvictsOnlyDeadBranchesAndSurvivesRestart(t *testing.T) {
	p := evictableFormat{weightedFormat{workFormat{testprotocol.New("side-evict")}}}
	path := filepath.Join(t.TempDir(), "evict.db")
	cfg := SideBranchConfig{MaxBlocks: 3, MaxForkDepth: 2}
	c := newSideChain(t, p, path, cfg)
	main := c.chain(c.g, 2, 4)               // g m1 m2
	old := c.chain(main[0], 2, 4)[1:]        // fork at g: o1 o2
	recent := c.add(main[1], 4)              // fork at m1
	c.refuse(main[1], 4, chaincap.SideLimit) // all three still live
	main = append(main, c.chain(main[2], 1, 4)[1:]...)
	// Head m3: g left the window (distance 3), so o1 and o2 are dead; m1's
	// branch is still live. Admission evicts the dead tree, nothing else.
	c.add(main[2], 4)
	for _, id := range old {
		if _, e := c.s.Block(c.ctx, id); !errors.Is(e, core.ErrNotFound) {
			t.Fatalf("dead side block kept: %v", e)
		}
	}
	for _, id := range append([]core.ID{recent}, main...) {
		if _, e := c.s.Block(c.ctx, id); e != nil {
			t.Fatalf("live or canonical block evicted: %v", e)
		}
	}
	head := c.head()
	if e := c.s.Stop(c.ctx); e != nil {
		t.Fatal(e)
	}
	c = newSideChain(t, p, path, cfg)
	c.seq = 100 // keep transactions distinct from those stored before restart
	defer c.s.Stop(c.ctx)
	if c.head() != head {
		t.Fatal("head changed across restart")
	}
	// The rebuilt index holds the two live side blocks; a third fills it and
	// nothing is evictable while every branch is inside the window.
	c.add(main[2], 4)
	c.refuse(main[2], 4, chaincap.SideLimit)
	// Without finality Prune prunes no state, but its sweep reclaims the tree
	// nodes only the evicted blocks referenced.
	before := countNodes(t, c.s)
	if e := c.s.Prune(c.ctx, 1); e != nil {
		t.Fatal(e)
	}
	if after := countNodes(t, c.s); after >= before {
		t.Fatalf("evicted nodes not swept: %d -> %d", before, after)
	}
	for _, id := range append([]core.ID{recent}, main...) {
		snap, e := c.s.Snapshot(c.ctx, id)
		if e != nil {
			t.Fatalf("retained state lost: %v", e)
		}
		snap.Close()
	}
	c.refuse(main[2], 4, chaincap.SideLimit)
}

func TestSideBranchFourBlockReorgWithinDefaultWindow(t *testing.T) {
	p := weightedFormat{workFormat{testprotocol.New("side-reorg")}}
	c := newSideChain(t, p, filepath.Join(t.TempDir(), "reorg.db"), SideBranchConfig{})
	defer c.s.Stop(c.ctx)
	main := c.chain(c.g, 4, 4)
	side := []core.ID{c.g}
	for i := 0; i < 4; i++ {
		side = append(side, c.add(side[len(side)-1], 4))
	}
	if c.head() != main[4] {
		t.Fatal("equal work switched head")
	}
	b, r := c.block(side[4], 4)
	if e := c.s.AdmitBranch(c.ctx, side[4], b); e != nil {
		t.Fatal(e)
	}
	change, e := c.s.Import(c.ctx, side[4], b, r)
	if e != nil {
		t.Fatal(e)
	}
	if len(change.Detached) != 4 || change.NewHead != b.ID() {
		t.Fatalf("reorg: detached %d new head %x", len(change.Detached), change.NewHead)
	}
	// The detached blocks are now side blocks of a live branch.
	c.add(main[4], 4)
}

func countNodes(t *testing.T, s *KVStore) int {
	t.Helper()
	n := 0
	if e := s.view(context.Background(), func(tx capstorage.Reader) error {
		return tx.Scan("nodes", nil, func(_, _ []byte) error { n++; return nil })
	}); e != nil {
		t.Fatal(e)
	}
	return n
}
