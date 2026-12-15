package shard

import (
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

type descentTree map[core.ID]DescentNode

func (d descentTree) add(id, parent string, signer string) {
	h := uint64(0)
	if parent != "" {
		h = d[core.ID(parent)].Height + 1
	}
	d[core.ID(id)] = DescentNode{ID: core.ID(id), Parent: core.ID(parent), Height: h, Score: NeighborScore{Height: h}, Signer: core.ID(signer)}
}

// chain appends one block per signer on top of from, named prefix1.., and
// returns the tip.
func (d descentTree) chain(from, prefix string, signers ...string) string {
	for i, s := range signers {
		id := fmt.Sprintf("%s%d", prefix, i+1)
		d.add(id, from, s)
		from = id
	}
	return from
}

func (d descentTree) node(id core.ID) (DescentNode, bool) {
	n, ok := d[id]
	return n, ok
}

func permutations(xs []core.ID) [][]core.ID {
	if len(xs) <= 1 {
		return [][]core.ID{append([]core.ID(nil), xs...)}
	}
	var out [][]core.ID
	for i := range xs {
		rest := append(append([]core.ID(nil), xs[:i]...), xs[i+1:]...)
		for _, p := range permutations(rest) {
			out = append(out, append([]core.ID{xs[i]}, p...))
		}
	}
	return out
}

// The S5.4c double majority: X reaches 4 signers at height 4 and stops, Y
// reaches 4 only at height 7 but is longer. The earliest majority wins with
// majority 4; the score wins with majority 0.
func TestMajorityDescentDoubleMajority(t *testing.T) {
	d := descentTree{}
	d.add("g", "", "")
	x := d.chain("g", "x", "1", "2", "3", "4", "1")
	y := d.chain("g", "y", "5", "6", "0", "", "", "", "2", "3", "4", "5", "6")
	for _, p := range permutations([]core.ID{core.ID(x), core.ID(y)}) {
		if got := MajorityDescent("g", p, d.node, 4); got != core.ID(x) {
			t.Fatalf("majority 4 order %v: %s", p, got)
		}
		if got := MajorityDescent("g", p, d.node, 0); got != core.ID(y) {
			t.Fatalf("score order %v: %s", p, got)
		}
	}
}

// Three branches with different fork points, the shape that made S5.8's
// pairwise rule cycle: A{1234} from g, B{567} from a2, C{later 1}: every
// candidate order gives one head.
func TestMajorityDescentNoCycle(t *testing.T) {
	d := descentTree{}
	d.add("g", "", "")
	a := d.chain("g", "a", "1", "2", "3", "4")
	b := d.chain("a2", "b", "5", "6", "7", "", "")
	c := d.chain("g", "c", "5", "", "", "", "", "", "1", "2", "3")
	var heads = map[core.ID]bool{}
	for _, p := range permutations([]core.ID{core.ID(a), core.ID(b), core.ID(c)}) {
		for _, m := range []int{0, 3, 4} {
			heads[core.ID(fmt.Sprint(m))+":"+MajorityDescent("g", p, d.node, m)] = true
		}
	}
	if len(heads) != 3 {
		t.Fatalf("heads %v", heads)
	}
	// Signers of two epochs never add up.
	e := descentTree{}
	e.add("g", "", "")
	tip := e.chain("g", "z", "1", "2", "3", "4")
	for i := range 2 {
		n := e[core.ID(fmt.Sprintf("z%d", i+3))]
		n.Epoch = 1
		e[n.ID] = n
	}
	long := e.chain("g", "w", "", "", "", "", "")
	if got := MajorityDescent("g", []core.ID{core.ID(tip), core.ID(long)}, e.node, 3); got != core.ID(long) {
		t.Fatalf("mixed epochs counted: %s", got)
	}
	// Leaves not above the root are ignored.
	if got := MajorityDescent("a2", []core.ID{core.ID(a), core.ID(c)}, d.node, 4); got != core.ID(a) {
		t.Fatalf("root a2: %s", got)
	}
}
