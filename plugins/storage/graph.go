package storage

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
)

// This file holds the pure branch-graph algorithms: no IO, decoding or policy
// callbacks. Inputs are the loaded ancestry graph and block IDs; results are
// deterministic, so fork, reorg and finality rules can be tested in isolation.

func branchPath(graph map[core.ID]branchNode, tip core.ID) ([]core.ID, error) {
	var path []core.ID
	seen := map[core.ID]bool{}
	for tip != "" {
		if seen[tip] {
			return nil, fmt.Errorf("branch cycle")
		}
		seen[tip] = true
		n, ok := graph[tip]
		if !ok {
			return nil, core.ErrNotFound
		}
		path = append(path, tip)
		tip = n.Parent
	}
	return path, nil
}

// keepsFinality reports whether switching the head from old to id preserves
// old's finality: the finalized block must be an ancestor of id, and id's own
// finality cursor must not forget it (a sibling certificate is not enough).
func keepsFinality(graph map[core.ID]branchNode, old, id core.ID) (bool, error) {
	final := graph[old].Finalized
	if final == "" {
		return true, nil
	}
	newPath, e := branchPath(graph, id)
	if e != nil {
		return false, e
	}
	if !containsID(newPath, final) {
		return false, nil
	}
	candidateFinal := graph[id].Finalized
	if candidateFinal == "" {
		return false, nil
	}
	finalPath, e := branchPath(graph, candidateFinal)
	if e != nil {
		return false, e
	}
	return containsID(finalPath, final), nil
}

// reorgPlan computes the canonical switch from old to id: Detached is old tip
// first, Attached is ancestor first, neither includes the common ancestor. It
// also derives the confirmed-transaction index delta.
func reorgPlan(graph map[core.ID]branchNode, old, id core.ID) (branchPlan, error) {
	out := branchPlan{Head: old}
	newPath, e := branchPath(graph, id)
	if e != nil {
		return out, e
	}
	oldPath, e := branchPath(graph, old)
	if e != nil {
		return out, e
	}
	positions := map[core.ID]int{}
	for i, v := range newPath {
		positions[v] = i
	}
	found := false
	for i, v := range oldPath {
		if n, ok := positions[v]; ok {
			out.Detached = append(out.Detached, oldPath[:i]...)
			for j := n - 1; j >= 0; j-- {
				out.Attached = append(out.Attached, newPath[j])
			}
			found = true
			break
		}
	}
	if !found {
		return out, fmt.Errorf("disconnected genesis")
	}
	out.Head = id
	out.Transactions = map[core.ID]storedTransaction{}
	out.Receipts = map[core.ID]core.Receipt{}
	for _, block := range out.Detached {
		for tx := range graph[block].Prepared.Transactions {
			out.Removed = append(out.Removed, tx)
		}
	}
	for _, block := range out.Attached {
		for tx, r := range graph[block].Prepared.Transactions {
			out.Transactions[tx] = r
		}
		for tx, r := range graph[block].Prepared.Receipts {
			out.Receipts[tx] = r
		}
	}
	return out, nil
}

func containsID(path []core.ID, id core.ID) bool {
	for _, v := range path {
		if v == id {
			return true
		}
	}
	return false
}
