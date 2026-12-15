package poa

import (
	"sync"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// faultyParent wraps the parent view: hidden parent heights have no anchor
// (a gap), forked ones reference another child block.
type faultyParent struct {
	inner  ParentView
	mu     sync.Mutex
	hide   map[uint64]bool
	forked map[uint64]bool
}

func (f *faultyParent) Anchor(shard uint32, h uint64) (shardcap.NeighborHeader, bool, error) {
	f.mu.Lock()
	hide, fork := f.hide[h], f.forked[h]
	f.mu.Unlock()
	if hide {
		return shardcap.NeighborHeader{}, false, nil
	}
	a, ok, e := f.inner.Anchor(shard, h)
	if fork && ok {
		refs := map[uint32]core.ID{}
		for k, v := range a.Refs {
			refs[k] = v + "-fork"
		}
		a.Refs = refs
	}
	return a, ok, e
}

func (f *faultyParent) clear() {
	f.mu.Lock()
	f.hide, f.forked = map[uint64]bool{}, map[uint64]bool{}
	f.mu.Unlock()
}

// S5x tracker resume: Depth bounds the anchors one Check verifies (default
// 2048; 4 here so a lag of more than ten batches takes 40 slots). The tracker
// falls far behind, restarts from the persisted floor and catches up batch by
// batch without skipping a height; an anchor gap or a forked anchor stops it
// exactly below the bad height until the parent's view is good again.
func TestS5xTrackerResumesInBatchesWithoutSkipping(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	m := child.nodes[0]
	l := m.p.Layout()
	parent := &faultyParent{inner: n.syncs[1]}
	parent.clear()
	track := func(depth int, p ParentView) *SupportFinality {
		tr, e := NewSupportFinality(SupportFinalityConfig{Majority: 3, Parent: 0, Depth: depth}, SupportFinalityDeps{Protocol: m.p, Ledger: m.store, Parent: p})
		if e != nil {
			t.Fatal(e)
		}
		return tr
	}
	// parentHeight maps a child height to the parent height of its anchor.
	parentHeight := func(h uint64) uint64 {
		slot, _ := l.Slot(h)
		return slot + l.Delay - l.Activation[0]
	}
	// verify checks every height up to the tracker's final against the
	// unfaulted parent view: the tracker must never be above an unanchored one.
	verify := func(tr *SupportFinality) {
		t.Helper()
		h, id := tr.Final()
		head := child.head(m).ID()
		for x := uint64(1); x <= h; x++ {
			if slot, _ := l.Slot(x); slot+l.Delay < l.Activation[0] {
				continue
			}
			bid, e := m.store.AncestorAt(n.ctx, head, x)
			if e != nil {
				t.Fatal(e)
			}
			a, ok, e := n.syncs[1].Anchor(0, parentHeight(x))
			if e != nil || !ok || a.Refs[1] != bid {
				t.Fatalf("final %d is above height %d, which has no exact anchor (%v %v)", h, x, ok, e)
			}
			if x == h && bid != id {
				t.Fatalf("final id %x is not the canonical block at %d", id, h)
			}
		}
	}

	// Phase 1: a short warm-up, then 40 slots with no tracker running.
	tr := track(4, parent)
	for range 6 {
		n.step()
		if _, e := tr.Check(n.ctx); e != nil {
			t.Fatal(e)
		}
	}
	h0, _ := tr.Final()
	for range 40 {
		n.step()
	}
	// Restart: a new tracker resumes from the persisted floor.
	tr = track(4, parent)
	if h, _ := tr.Check(n.ctx); h > h0+4 {
		t.Fatalf("first batch after restart jumped from %d to %d (Depth 4)", h0, h)
	}
	if h, _ := tr.Final(); h < h0 {
		t.Fatalf("restart lost the floor: %d < %d", h, h0)
	}
	verify(tr)
	// Gap and fork further up: hide the anchor of child height g, fork g+6.
	full := track(1<<20, n.syncs[1])
	if _, e := full.Check(n.ctx); e != nil {
		t.Fatal(e)
	}
	target, _ := full.Final()
	g, _ := tr.Final()
	gap := g + 8
	if gap+8 > target {
		t.Fatalf("test needs more lag: tracker %d, reachable %d", g, target)
	}
	parent.mu.Lock()
	parent.hide[parentHeight(gap)] = true
	parent.forked[parentHeight(gap+6)] = true
	parent.mu.Unlock()
	for range 20 {
		prev, _ := tr.Final()
		h, e := tr.Check(n.ctx)
		if e != nil {
			t.Fatal(e)
		}
		if h > prev+4 {
			t.Fatalf("batch advanced %d -> %d", prev, h)
		}
		verify(tr)
	}
	if h, _ := tr.Final(); h != gap-1 {
		t.Fatalf("tracker at %d, want stopped just below the gap %d", h, gap)
	}
	// The gap fills: it stops below the forked anchor.
	parent.mu.Lock()
	delete(parent.hide, parentHeight(gap))
	parent.mu.Unlock()
	for range 20 {
		if _, e := tr.Check(n.ctx); e != nil {
			t.Fatal(e)
		}
	}
	if h, _ := tr.Final(); h != gap+5 {
		t.Fatalf("tracker at %d, want stopped just below the forked anchor %d", h, gap+6)
	}
	verify(tr)
	// The parent's view heals: catch up to what a one-shot tracker reaches.
	parent.clear()
	for range 40 {
		n.step()
		if _, e := tr.Check(n.ctx); e != nil {
			t.Fatal(e)
		}
	}
	for range 20 {
		if _, e := tr.Check(n.ctx); e != nil {
			t.Fatal(e)
		}
	}
	verify(tr)
	if _, e := full.Check(n.ctx); e != nil {
		t.Fatal(e)
	}
	hf, idf := full.Final()
	if h, id := tr.Final(); h != hf || id != idf {
		t.Fatalf("batched tracker %d, one-shot %d", h, hf)
	}
	floor, e := m.store.FinalityFloor(n.ctx)
	if _, id := tr.Final(); e != nil || floor != id {
		t.Fatalf("persisted floor %x, tracker %x (%v)", floor, id, e)
	}
	t.Logf("before outage %d, gap at %d, fork at %d, final %d", h0, gap, gap+6, hf)
}
