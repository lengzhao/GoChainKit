package storage

import (
	"reflect"
	"sort"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

// node builds a graph entry; txs are confirmed-transaction IDs carried by it.
func node(parent, final core.ID, txs ...core.ID) branchNode {
	n := branchNode{Parent: parent, Finalized: final, Prepared: preparedCommit{Transactions: map[core.ID]storedTransaction{}, Receipts: map[core.ID]core.Receipt{}}}
	for _, tx := range txs {
		n.Prepared.Transactions[tx] = storedTransaction{Data: []byte(tx)}
		n.Prepared.Receipts[tx] = core.Receipt{TransactionID: tx}
	}
	return n
}

// g ── a ── b ── c        (old head c)
//
//	└── x ── y        (candidate y)
func forkGraph() map[core.ID]branchNode {
	return map[core.ID]branchNode{
		"g": node("", ""),
		"a": node("g", "", "t1"),
		"b": node("a", "", "t2"),
		"c": node("b", "", "t3"),
		"x": node("a", "", "t4"),
		"y": node("x", "", "t5", "t6"),
	}
}

func TestBranchPath(t *testing.T) {
	g := forkGraph()
	if p, err := branchPath(g, "c"); err != nil || !reflect.DeepEqual(p, []core.ID{"c", "b", "a", "g"}) {
		t.Fatal(p, err)
	}
	if _, err := branchPath(g, "missing"); err != core.ErrNotFound {
		t.Fatal(err)
	}
	g["g"] = node("c", "") // cycle
	if _, err := branchPath(g, "c"); err == nil {
		t.Fatal("cycle accepted")
	}
}

func TestReorgPlan(t *testing.T) {
	plan, err := reorgPlan(mapView(forkGraph()), "c", "y")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Head != "y" || !reflect.DeepEqual(plan.Detached, []core.ID{"c", "b"}) || !reflect.DeepEqual(plan.Attached, []core.ID{"x", "y"}) {
		t.Fatalf("%+v", plan)
	}
	sort.Slice(plan.Removed, func(i, j int) bool { return plan.Removed[i] < plan.Removed[j] })
	if !reflect.DeepEqual(plan.Removed, []core.ID{"t2", "t3"}) {
		t.Fatal(plan.Removed)
	}
	if len(plan.Transactions) != 3 || len(plan.Receipts) != 3 {
		t.Fatal(plan.Transactions)
	}
	for _, tx := range []core.ID{"t4", "t5", "t6"} {
		if _, ok := plan.Transactions[tx]; !ok {
			t.Fatal("missing attached tx", tx)
		}
	}
	// Extending the head detaches nothing.
	ext := forkGraph()
	ext["d"] = node("c", "", "t7")
	plan, err = reorgPlan(mapView(ext), "c", "d")
	if err != nil || len(plan.Detached) != 0 || !reflect.DeepEqual(plan.Attached, []core.ID{"d"}) || len(plan.Removed) != 0 {
		t.Fatalf("%+v %v", plan, err)
	}
	// Two genesis roots share no ancestor.
	bad := forkGraph()
	bad["h"] = node("", "")
	bad["z"] = node("h", "")
	if _, err := reorgPlan(mapView(bad), "c", "z"); err == nil {
		t.Fatal("disconnected graph accepted")
	}
}

func TestKeepsFinality(t *testing.T) {
	for _, c := range []struct {
		name               string
		oldFinal, newFinal core.ID
		want               bool
	}{
		{"no finality", "", "", true},
		{"finalized ancestor kept and remembered", "a", "a", true},
		{"candidate finality beyond old", "a", "x", true},
		{"finalized block not an ancestor", "b", "x", false},
		{"candidate forgets finality", "a", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := forkGraph()
			old, cand := g["c"], g["y"]
			old.Finalized, cand.Finalized = c.oldFinal, c.newFinal
			g["c"], g["y"] = old, cand
			got, err := keepsFinality(mapView(g), "c", "y")
			if err != nil || got != c.want {
				t.Fatal(got, err)
			}
		})
	}
}
