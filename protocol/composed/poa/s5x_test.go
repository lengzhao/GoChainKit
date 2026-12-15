package poa

import (
	"testing"
)

// S5x experiment in the deterministic cluster: shard 0 (root) keeps 5/7-style
// FFG votes but gates them on the child's signer support; shard 1 (child)
// does not vote and finalizes by signer majority plus the root's finalized
// anchor. The one-way outage that stalls the frozen rules for good
// (TestNeighborUnavailableWaitsAndCatchesUp: 11/9 forever at K=3) recovers.
func TestS5xOneWayOutageRecovers(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	trackers := make([]*SupportFinality, len(child.nodes))
	for i, m := range child.nodes {
		tr, e := NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: n.syncs[1]})
		if e != nil {
			t.Fatal(e)
		}
		trackers[i] = tr
	}
	childFinal := func() uint64 {
		var lo uint64 = ^uint64(0)
		for _, tr := range trackers {
			h, _ := tr.Final()
			lo = min(lo, h)
		}
		return lo
	}
	for slot := uint64(1); slot <= 40; slot++ {
		if slot%3 == 1 {
			n.transfer()
		}
		switch slot {
		case 10:
			n.down[0].Store(true) // the child cannot read the root
		case 16:
			n.down[0].Store(false)
		}
		n.step()
		for _, tr := range trackers {
			if _, e := tr.Check(n.ctx); e != nil {
				t.Fatal(e)
			}
		}
		t.Logf("slot %2d: root head %2d fin %2d | child head %2d fin %2d", slot,
			n.shards[0].head(n.shards[0].nodes[0]).Header.Height, n.finalized(0),
			child.head(child.nodes[0]).Header.Height, childFinal())
	}
	rootHead := n.shards[0].head(n.shards[0].nodes[0]).Header.Height
	if f := n.finalized(0); f+3 < rootHead {
		t.Fatalf("root finality did not recover: %d at head %d", f, rootHead)
	}
	if f := childFinal(); f+nbrK+4 < rootHead {
		t.Fatalf("child finality did not recover: %d at head %d", f, rootHead)
	}
	// Every child member found the same final block at the same height.
	h0, id0 := trackers[0].Final()
	for i, tr := range trackers[1:] {
		h, id := tr.Final()
		if h == h0 && id != id0 {
			t.Fatalf("member %d finalized another block at %d", i+1, h)
		}
	}
}
