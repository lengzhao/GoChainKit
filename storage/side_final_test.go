package storage

import (
	"context"
	"path/filepath"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	"github.com/lengzhao/GoChainKit/internal/testprotocol"
)

// finalFormat lets a test choose the finalized block each block claims:
// final[id] when set, else def at the block's first evaluation (remembered,
// so re-verification derives the same claim).
type finalFormat struct {
	weightedFormat
	final map[core.ID]core.ID
	def   *core.ID
}

func newFinalFormat(name string) finalFormat {
	return finalFormat{weightedFormat{workFormat{testprotocol.New(name)}}, map[core.ID]core.ID{}, new(core.ID)}
}

func (p finalFormat) Finalized(ctx context.Context, _ core.ChainStore, b core.Block) (core.ID, error) {
	if _, ok := p.final[b.ID()]; !ok {
		p.final[b.ID()] = *p.def
	}
	return p.final[b.ID()], ctx.Err()
}

// S5.7: FinalForkDepth admits fork points below MaxForkDepth only when they
// are not below the head's finalized block, and only up to FinalForkDepth.
func TestSideBranchFinalForkDepth(t *testing.T) {
	p := newFinalFormat("side-final")
	path := filepath.Join(t.TempDir(), "final.db")
	c := newSideChain(t, p, path, SideBranchConfig{MaxForkDepth: 3, FinalForkDepth: 8})
	main := c.chain(c.g, 12, 1) // head m12; m(12-d) is at distance d

	// No finality yet: distances up to 8 admitted, 9 refused.
	c.add(main[8], 1) // distance 4: beyond MaxForkDepth
	c.add(main[4], 1) // distance 8
	c.refuse(main[3], 1, chaincap.SideForkDepth)
	c.refuse(c.g, 1, chaincap.SideForkDepth)

	// m13 finalizes m7 (distance 6 below m13).
	b, r := c.block(main[12], 1)
	p.final[b.ID()] = main[7]
	if _, e := c.s.Import(c.ctx, main[12], b, r); e != nil {
		t.Fatal(e)
	}
	main = append(main, b.ID())
	*p.def = main[7]                             // later blocks carry the same finality
	c.add(main[7], 1)                            // at the finalized block: admitted
	c.refuse(main[6], 1, chaincap.SideForkDepth) // distance 7 ≤ 8 but below finality
	c.add(main[10], 1)                           // distance 3: the MaxForkDepth window, unchanged

	// A heavier branch forked 6 deep (at the finalized block) reorganizes 6
	// canonical blocks, more than MaxForkDepth.
	side := c.chain(main[7], 7, 3)
	if h := c.head(); h != side[len(side)-1] {
		t.Fatalf("deep heavier branch not adopted")
	}
	// The window follows finality: once the new head finalizes side[5], a
	// fork at side[4] (distance 3, inside MaxForkDepth) is still admitted
	// as before, but nothing deeper is.
	b, r = c.block(side[7], 3)
	p.final[b.ID()] = side[5]
	if _, e := c.s.Import(c.ctx, side[7], b, r); e != nil {
		t.Fatal(e)
	}
	*p.def = side[5]
	c.add(side[5], 1)
	c.refuse(side[4], 1, chaincap.SideForkDepth)
	c.refuse(main[12], 1, chaincap.SideForkDepth) // the abandoned tip

	if e := c.s.VerifyAll(c.ctx); e != nil {
		t.Fatal(e)
	}
	head := c.head()
	if e := c.s.Stop(c.ctx); e != nil {
		t.Fatal(e)
	}
	s, e := NewKV(KVConfig{SideBranches: SideBranchConfig{MaxForkDepth: 3, FinalForkDepth: 8}}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Start(c.ctx); e != nil {
		t.Fatal(e)
	}
	defer s.Stop(c.ctx)
	if h, _ := s.Head(c.ctx); h != head {
		t.Fatal("head changed across restart")
	}
	if e = s.VerifyAll(c.ctx); e != nil {
		t.Fatal(e)
	}
}

// The extension never relaxes MaxBlocks, and it is off when MaxForkDepth is.
func TestSideBranchFinalForkDepthBounds(t *testing.T) {
	p := newFinalFormat("side-final-cap")
	c := newSideChain(t, p, filepath.Join(t.TempDir(), "cap.db"), SideBranchConfig{MaxForkDepth: 2, FinalForkDepth: 20, MaxBlocks: 3})
	defer c.s.Stop(c.ctx)
	main := c.chain(c.g, 10, 2)
	c.chain(main[2], 3, 1) // three light side blocks, 8 deep
	c.refuse(main[3], 1, chaincap.SideLimit)
	if l, _ := (SideBranchConfig{MaxForkDepth: -1, FinalForkDepth: 20}).limits(); l.final != 0 {
		t.Fatal("FinalForkDepth active without MaxForkDepth")
	}
	if l, _ := (SideBranchConfig{}).limits(); l.final != 0 || l.span() != DefaultMaxForkDepth {
		t.Fatal("default must keep the 64-block window")
	}
}
