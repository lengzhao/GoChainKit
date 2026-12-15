package poa

import (
	"context"
	"sync"
	"testing"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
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

// rewoundLedger reports an older head until released: the shape of a rewind
// (the new head is not an extension of the scanned tip).
type rewoundLedger struct {
	FloorLedger
	head core.ID
}

func (r *rewoundLedger) Head(ctx context.Context) (core.ID, error) {
	if r.head != "" {
		return r.head, nil
	}
	return r.FloorLedger.Head(ctx)
}

func (r *rewoundLedger) LedgerHeight(ctx context.Context, id core.ID) (uint64, error) {
	return r.FloorLedger.(chaincap.AncestorIndex).LedgerHeight(ctx, id)
}

func (r *rewoundLedger) AncestorAt(ctx context.Context, anchor core.ID, h uint64) (core.ID, error) {
	return r.FloorLedger.(chaincap.AncestorIndex).AncestorAt(ctx, anchor, h)
}

// S5x tracker scan cost: while fewer than Majority distinct members sign the
// unfinalized suffix (a long run of unsigned placeholders, or members
// offline), every Check would walk the whole suffix again. With the cache a
// Check reads only the blocks added since the previous one; a rewind drops
// the cache, and results always equal a fresh full scan.
func TestS5xTrackerScanIsIncremental(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	m := child.nodes[0]
	led := &rewoundLedger{FloorLedger: m.store}
	// Majority 5 of 4 members: the suffix is never supported.
	tr, e := NewSupportFinality(SupportFinalityConfig{Majority: 5, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: led, Parent: n.syncs[1]})
	if e != nil {
		t.Fatal(e)
	}
	full := 0
	for slot := 1; slot <= 120; slot++ {
		n.step()
		before := tr.scan.Reads
		if _, e := tr.Check(n.ctx); e != nil {
			t.Fatal(e)
		}
		reads := tr.scan.Reads - before
		full += int(child.head(m).Header.Height) // what a full rescan reads
		// One step adds one block (or a few after a catch-up): the head read
		// plus the new blocks.
		if reads > 4 {
			t.Fatalf("slot %d: Check read %d blocks for a %d-block suffix", slot, reads, child.head(m).Header.Height)
		}
		if slot%40 == 0 {
			start := time.Now()
			for range 100 {
				if _, e := tr.Check(n.ctx); e != nil {
					t.Fatal(e)
				}
			}
			idle := time.Since(start) / 100
			head, _ := led.Head(n.ctx)
			fresh := &SupportFinality{c: tr.c, d: tr.d}
			start = time.Now()
			for range 10 {
				fresh.scan = suffixScan{}
				if _, _, e := fresh.scanSuffix(n.ctx, m.store, head, 0); e != nil {
					t.Fatal(e)
				}
			}
			t.Logf("slot %3d: suffix %3d blocks; cached Check %d reads, idle %v; full rescan %d reads, %v; total reads %d (full rescans each Check: %d)",
				slot, len(tr.scan.prods), reads, idle, fresh.scan.Reads, time.Since(start)/10, tr.scan.Reads, full)
		}
	}
	// Rewind shape: the head moves back 10 blocks, then forward again.
	tip := child.head(m)
	back, e := m.store.AncestorAt(n.ctx, tip.ID(), tip.Header.Height-10)
	if e != nil {
		t.Fatal(e)
	}
	led.head = back
	if _, e := tr.Check(n.ctx); e != nil {
		t.Fatal(e)
	}
	if tr.scan.tip != back || uint64(len(tr.scan.prods)) != tip.Header.Height-10 {
		t.Fatalf("cache not rebuilt on rewind: tip %x, %d heights", tr.scan.tip, len(tr.scan.prods))
	}
	led.head = ""
	if _, e := tr.Check(n.ctx); e != nil {
		t.Fatal(e)
	}
	// Equivalence with a fresh tracker at a reachable majority.
	for _, maj := range []int{2, 3, 4} {
		a, _ := NewSupportFinality(SupportFinalityConfig{Majority: maj, Parent: 0}, SupportFinalityDeps{Protocol: m.p, Ledger: led, Parent: n.syncs[1]})
		for range 25 {
			n.step()
			if _, e := a.Check(n.ctx); e != nil {
				t.Fatal(e)
			}
		}
		head, _ := led.Head(n.ctx)
		fresh := &SupportFinality{c: a.c, d: a.d}
		got, gotOK, _ := a.scanSuffix(n.ctx, m.store, head, a.height)
		want, wantOK, _ := fresh.scanSuffix(n.ctx, m.store, head, a.height)
		if got != want || gotOK != wantOK {
			t.Fatalf("majority %d: cached top %d/%v, full scan %d/%v", maj, got, gotOK, want, wantOK)
		}
	}
}
