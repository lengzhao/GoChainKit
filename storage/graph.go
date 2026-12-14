package storage

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
)

// This file holds the pure branch-graph algorithms: no decoding or policy
// callbacks. Inputs are a branch view (loaded on demand, or a map in tests)
// and block IDs; results are deterministic, so fork, reorg and finality rules
// can be tested in isolation.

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
// the persisted finality floor (Rewind) and old's finality: the finalized block must be an ancestor of id, and id's own
// finality cursor must not forget it (a sibling certificate is not enough).
func keepsFinality(v *branchView, old, id core.ID) (bool, error) {
	if v.floorErr != nil {
		return false, v.floorErr
	}
	if v.floor != "" {
		if ok, e := v.isAncestor(v.floor, id); e != nil || !ok {
			return false, e
		}
	}
	ol, e := v.link(old)
	if e != nil {
		return false, e
	}
	final := ol.Finalized
	if final == "" {
		return true, nil
	}
	if ok, e := v.isAncestor(final, id); e != nil || !ok {
		return false, e
	}
	nl, e := v.link(id)
	if e != nil {
		return false, e
	}
	if nl.Finalized == "" {
		return false, nil
	}
	return v.isAncestor(final, nl.Finalized)
}

// reorgPlan computes the canonical switch from old to id: Detached is old tip
// first, Attached is ancestor first, neither includes the common ancestor. It
// also derives the confirmed-transaction and canonical-height index deltas.
// Only blocks above the fork point are loaded.
func reorgPlan(v *branchView, old, id core.ID) (branchPlan, error) {
	out := branchPlan{Head: old}
	fork, e := v.forkPoint(old, id)
	if e != nil {
		return out, e
	}
	if out.Detached, e = v.segment(old, fork); e != nil {
		return out, e
	}
	attached, e := v.segment(id, fork)
	if e != nil {
		return out, e
	}
	for j := len(attached) - 1; j >= 0; j-- {
		out.Attached = append(out.Attached, attached[j])
	}
	out.Head = id
	out.Transactions = map[core.ID]storedTransaction{}
	out.Receipts = map[core.ID]core.Receipt{}
	for _, block := range out.Detached {
		n, e := v.node(block)
		if e != nil {
			return out, e
		}
		for tx := range n.Prepared.Transactions {
			out.Removed = append(out.Removed, tx)
		}
		out.Uncanonical = append(out.Uncanonical, v.links[block].Height)
	}
	for _, block := range out.Attached {
		n, e := v.node(block)
		if e != nil {
			return out, e
		}
		for tx, r := range n.Prepared.Transactions {
			out.Transactions[tx] = r
		}
		for tx, r := range n.Prepared.Receipts {
			out.Receipts[tx] = r
		}
		out.Canonical = append(out.Canonical, canonicalEntry{v.links[block].Height, block})
	}
	return out, nil
}
