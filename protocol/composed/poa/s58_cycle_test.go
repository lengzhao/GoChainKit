package poa

// S5.8 round 2: the owner's targeted counterexample to pairwise LMD. At one
// safety level, fork O has three branches: A signed by m0..m3, B by m4..m6
// and C holding a later signature of m0 (placeholders from O, then m0's
// block). Heights make the base order B > C > A. Pairwise LMD (ba2f6ec)
// counts m0 for A against B but for C against A:
//   A vs B: 4|3 → A;  B vs C: 3|1 → base B;  C vs A: 1|3 → base C.
// A cycle: the head after importing all three depends on the order.

import (
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// placeholderOn builds, executes and imports the placeholder child of parent
// on n's store (any node can: it is a function of the parent).
func (c *cluster) placeholderOn(n *clusterNode, parent core.ID) core.ID {
	pb, e := n.store.Block(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	draft, e := n.p.Placeholder(c.ctx, pb)
	if e != nil {
		c.t.Fatal(e)
	}
	snap, e := n.store.Snapshot(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	r, e := n.exec.Execute(c.ctx, snap, draft)
	snap.Close()
	if e != nil {
		c.t.Fatal(e)
	}
	b, e := n.p.Finalize(c.ctx, draft, r)
	if e != nil {
		c.t.Fatal(e)
	}
	if e := c.deliver(n, b); e != nil {
		c.t.Fatal(e)
	}
	return b.ID()
}

// chainBlocks returns the blocks of n's chain from just above height h to
// tip, ancestors first.
func (c *cluster) chainBlocks(n *clusterNode, tip core.ID, h uint64) []core.Block {
	var out []core.Block
	for id := tip; ; {
		b, e := n.store.Block(c.ctx, id)
		if e != nil {
			c.t.Fatal(e)
		}
		v, _ := composed.Unwrap(b)
		if v.Header.Height <= h {
			break
		}
		out = append([]core.Block{b}, out...)
		id = core.ID(string(v.Header.Parent))
	}
	return out
}

type cycleSetup struct {
	c       *cluster
	o       uint64 // fork height
	a, b, x composed.Envelope
	src     *clusterNode // holds A and C
	srcB    *clusterNode
	chains  map[string][]core.Block
	late    []core.Block // B's continuation ending in m1's late block
	lateID  core.ID
}

// s58CycleSetup builds the three branches on a placeholder cluster. lmd
// selects the rule on every member and observer.
func s58CycleSetup(t *testing.T, lmd bool) *cycleSetup {
	c := s58Cluster(t, true, lmd)
	for c.head(c.nodes[0]).Header.Height < 2*s51R-1 {
		c.advance(nil)
	}
	o := c.head(c.nodes[0])
	// Prepare phase of round 2: A = {0,1,2,3} signs 28..31, B = {4,5,6}
	// signs 32..34; each fills the other's slots with placeholders.
	c.setGroups(map[int]int{0: 1, 1: 1, 2: 1, 3: 1})
	for c.head(c.nodes[0]).Header.Height < o.Header.Height+uint64(s51N) {
		c.advance(nil)
	}
	a := c.head(c.nodes[0])
	m0 := c.nodes[0]
	for _, n := range c.nodes[1:4] {
		c.crash(n)
	}
	c.makeByzantine(m0) // leaves the schedule; store stays open
	m0.group = 9
	// C = placeholders on O up to m0's next slot above A's tip, then m0's
	// block there (later than its block on A).
	// m0's first slot above A's tip.
	hc := a.Header.Height + 1
	for Proposer(hc, 0, s51N) != 0 {
		hc++
	}
	id := o.ID()
	for h := o.Header.Height + 1; h < hc; h++ {
		id = c.placeholderOn(m0, id)
	}
	t.Logf("A tip h%d; m0 slot record %+v", a.Header.Height, m0.sealer.signed)
	var blk core.Block
	for i := 0; blk == nil; i++ {
		var e error
		if blk, e = c.produceOn(m0, id); e != nil {
			if i > 2 {
				t.Fatalf("m0 on C: %v (clock %d)", e, c.now)
			}
			blk = nil
			c.advance(nil)
		}
	}
	x := c.block(m0, blk.ID())
	// B keeps growing past C.
	for c.head(c.nodes[4]).Header.Height < x.Header.Height+2 {
		c.advance(nil)
	}
	b := c.head(c.nodes[4])
	// Late signature: m1 (signed 30 on A) later signs on B. It is driven
	// directly (its own choice would keep A∪C), like m0.
	m1 := c.nodes[1]
	c.start(m1)
	c.makeByzantine(m1)
	m1.group = 9
	var late core.Block
	for i := 0; late == nil && i < 2*s51N; i++ {
		c.advance(nil)
		bh := c.head(c.nodes[4])
		c.share(c.nodes[4], m1, bh.ID())
		if blk, e := c.produceOn(m1, bh.ID()); e == nil {
			late = blk
		}
	}
	if late == nil {
		t.Fatal("setup: m1 never signed on B")
	}
	s := &cycleSetup{c: c, o: o.Header.Height, a: a, b: b, x: x, src: m0, srcB: c.nodes[4]}
	s.chains = map[string][]core.Block{
		"A": c.chainBlocks(m0, a.ID(), o.Header.Height),
		"B": c.chainBlocks(c.nodes[4], b.ID(), o.Header.Height),
		"C": c.chainBlocks(m0, x.ID(), o.Header.Height),
	}
	s.late = c.chainBlocks(m1, late.ID(), b.Header.Height)
	s.lateID = late.ID()
	return s
}

func perms(s []string) [][]string {
	if len(s) <= 1 {
		return [][]string{append([]string(nil), s...)}
	}
	var out [][]string
	for i := range s {
		rest := append(append([]string(nil), s[:i]...), s[i+1:]...)
		for _, p := range perms(rest) {
			out = append(out, append([]string{s[i]}, p...))
		}
	}
	return out
}

type orderResult struct {
	head, restarted, afterLate string
}

// importOrders imports the three branches into a fresh store in each of the
// six orders; then VerifyAll, a restart from disk (head kept, VerifyAll
// again) and the late signature (reselection).
func (s *cycleSetup) importOrders(t *testing.T) map[string]orderResult {
	c := s.c
	name := func(id core.ID) string {
		switch id {
		case s.a.ID():
			return "A"
		case s.b.ID():
			return "B"
		case s.x.ID():
			return "C"
		case s.lateID:
			return "late(B+m1)"
		}
		return fmt.Sprintf("?%x", []byte(id)[:4])
	}
	out := map[string]orderResult{}
	for _, p := range perms([]string{"A", "B", "C"}) {
		o := &clusterNode{index: 0, dir: t.TempDir()}
		c.start(o)
		o.online = false
		parent, e := s.src.p.Parent(s.chains["A"][0])
		if e != nil {
			t.Fatal(e)
		}
		c.share(s.src, o, parent) // O and its ancestry
		for _, k := range p {
			for _, b := range s.chains[k] {
				if e := c.deliver(o, b); e != nil {
					t.Fatalf("order %v: %v", p, e)
				}
			}
		}
		var r orderResult
		head, _ := o.store.Head(c.ctx)
		r.head = name(head)
		if e := o.store.VerifyAll(c.ctx); e != nil {
			t.Fatalf("order %v: VerifyAll: %v", p, e)
		}
		c.crash(o)
		c.start(o)
		o.online = false
		head, _ = o.store.Head(c.ctx)
		r.restarted = name(head)
		if e := o.store.VerifyAll(c.ctx); e != nil {
			t.Fatalf("order %v: VerifyAll after restart: %v", p, e)
		}
		for _, b := range s.late {
			if e := c.deliver(o, b); e != nil {
				t.Fatalf("order %v late: %v", p, e)
			}
		}
		head, _ = o.store.Head(c.ctx)
		r.afterLate = name(head)
		if e := o.store.VerifyAll(c.ctx); e != nil {
			t.Fatalf("order %v: VerifyAll after the late block: %v", p, e)
		}
		out[fmt.Sprint(p)] = r
		_ = o.store.Stop(c.ctx)
	}
	return out
}

func (s *cycleSetup) describe(t *testing.T) {
	c := s.c
	for k, ch := range s.chains {
		seen := map[string]bool{}
		for _, b := range ch {
			v, _ := composed.Unwrap(b)
			if !composed.IsPlaceholder(v) {
				seen[fmt.Sprintf("%s@%d", v.Header.Producer, v.Header.Height)] = true
			}
		}
		last, _ := composed.Unwrap(ch[len(ch)-1])
		st, _ := BlockVotesState(last)
		t.Logf("%s: tip h%d F%d J%d signers %v", k, last.Header.Height, st.Finalized.Height, st.Justified.Height, keys(seen))
	}
	o := c.observer(s.srcB)
	for _, k := range []string{"A", "B", "C"} {
		for _, b := range s.chains[k] {
			if e := c.deliver(o, b); e != nil {
				t.Fatal(e)
			}
		}
	}
	base := func(x, y composed.Envelope) bool {
		v, e := o.bvotes.Prefer(c.ctx, o.store, x, y, scoreOf(t, x), scoreOf(t, y))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	// ba2f6ec's pairwise rule: a strict majority of latest signatures on
	// the pair's fork suffixes, else the base order.
	old := func(x, y composed.Envelope) bool {
		mx, my, e := o.bvotes.pairMajority(c.ctx, o.store, x, y)
		if e != nil {
			t.Fatal(e)
		}
		if mx != my {
			return my
		}
		return base(x, y)
	}
	t.Logf("base order: B>C %v, C>A %v, B>A %v", base(s.x, s.b), base(s.a, s.x), base(s.a, s.b))
	t.Logf("ba2f6ec pairwise: A beats B %v, B beats C %v, C beats A %v", !old(s.a, s.b), !old(s.b, s.x), !old(s.x, s.a))
	choose := func(ts ...composed.Envelope) string {
		id, ok, e := o.bvotes.ChooseHead(c.ctx, o.store, ts)
		if e != nil {
			t.Fatal(e)
		}
		if !ok {
			return "(off)"
		}
		return map[core.ID]string{s.a.ID(): "A", s.b.ID(): "B", s.x.ID(): "C"}[id]
	}
	t.Logf("candidate-set choice: {A,B}→%s {B,C}→%s {A,C}→%s {A,B,C}→%s", choose(s.a, s.b), choose(s.b, s.x), choose(s.a, s.x), choose(s.a, s.b, s.x))
}

func TestS58CycleCounterexample(t *testing.T) {
	for _, lmd := range []bool{true, false} {
		t.Run(map[bool]string{true: "lmd", false: "base"}[lmd], func(t *testing.T) {
			s := s58CycleSetup(t, lmd)
			s.describe(t)
			res := s.importOrders(t)
			heads, lates := map[string]bool{}, map[string]bool{}
			for _, p := range perms([]string{"A", "B", "C"}) {
				r := res[fmt.Sprint(p)]
				t.Logf("import %v → head %s; restarted %s; after the late signature %s", p, r.head, r.restarted, r.afterLate)
				heads[r.head] = true
				lates[r.afterLate] = true
				if r.restarted != r.head {
					t.Errorf("order %v: head changed across restart: %s → %s", p, r.head, r.restarted)
				}
			}
			if len(heads) != 1 || len(lates) != 1 {
				t.Errorf("ORDER-DEPENDENT: heads %v, after the late signature %v", heads, lates)
			}
			if lmd && !lates["late(B+m1)"] {
				t.Errorf("the late signature (4 latest on B) did not move the head to B: %v", lates)
			}
		})
	}
}
