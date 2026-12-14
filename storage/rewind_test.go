package storage

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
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
