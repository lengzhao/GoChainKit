package shard

import (
	"slices"
	"strings"

	"github.com/lengzhao/GoChainKit/core"
)

// S5.10 experiment (isolated, not the default protocol): one chain choice
// shared by a shard's own fork choice and its neighbors' view of it, so that
// both select the same branch from the same headers.
//
// MajorityDescent walks the candidate tree from its root (a checkpoint, or
// the common ancestor of the candidates) and at each fork point enters the
// child subtree whose blocks above that fork reach Majority distinct signers
// of one member-set epoch at the lowest height (the earliest majority).
// Subtrees without a majority lose to one with it; when none has one, or
// two reach it at the same height, the subtree holding the better leaf
// (Score, then a signed block over a placeholder, then the lower ID) wins.
//
// The result is a function of the candidate set (S5.8's common candidate
// set): every fork point is decided once among all of its children, never
// by pairwise comparisons of leaves with different fork points, so there is
// no preference cycle and the import order does not matter.

// DescentNode is one header of the candidate tree.
type DescentNode struct {
	ID, Parent core.ID
	Height     uint64
	Score      NeighborScore
	// Signer is the producer ("" for a placeholder or genesis); Epoch its
	// member-set epoch. Signers of different epochs are never added up.
	Signer core.ID
	Epoch  uint32
}

// DescentBetter is the fallback order: higher score, then a signed block
// over a placeholder, then the lower ID.
func DescentBetter(a, b DescentNode) bool {
	if a.Score != b.Score {
		return b.Score.Less(a.Score)
	}
	if (a.Signer == "") != (b.Signer == "") {
		return a.Signer != ""
	}
	return a.ID < b.ID
}

// MajorityDescent returns the chosen leaf among leaves descending from root
// (leaves not reaching root are ignored; root itself when none does). node
// resolves known headers; majority 0 disables the signer rule (score only).
func MajorityDescent(root core.ID, leaves []core.ID, node func(core.ID) (DescentNode, bool), majority int) core.ID {
	r, ok := node(root)
	if !ok {
		return root
	}
	children := map[core.ID][]core.ID{}
	under := map[core.ID][]core.ID{} // node -> candidate leaves below or at it
	nodes := map[core.ID]DescentNode{root: r}
	for _, leaf := range leaves {
		var path []DescentNode
		x, ok := node(leaf)
		for ok && x.Height > r.Height {
			path = append(path, x)
			x, ok = node(x.Parent)
		}
		if !ok || x.ID != root {
			continue
		}
		for i, p := range path {
			if !slices.Contains(under[p.ID], leaf) {
				under[p.ID] = append(under[p.ID], leaf)
			}
			if _, seen := nodes[p.ID]; !seen {
				nodes[p.ID] = p
				parent := root
				if i+1 < len(path) {
					parent = path[i+1].ID
				}
				children[parent] = append(children[parent], p.ID)
			}
		}
	}
	cur := r
	for {
		kids := children[cur.ID]
		if len(kids) == 0 {
			return cur.ID
		}
		slices.SortFunc(kids, func(a, b core.ID) int { return strings.Compare(string(a), string(b)) })
		pick, pickM, pickLeaf := core.ID(""), uint64(0), DescentNode{}
		for _, k := range kids {
			m, best := uint64(0), DescentNode{}
			for i, leaf := range under[k] {
				if h := majorityAbove(nodes, leaf, cur.Height, majority); h > 0 && (m == 0 || h < m) {
					m = h
				}
				if l := nodes[leaf]; i == 0 || DescentBetter(l, best) {
					best = l
				}
			}
			switch {
			case pick == "":
			case m > 0 && (pickM == 0 || m < pickM):
			case m == pickM && DescentBetter(best, pickLeaf):
			default:
				continue
			}
			pick, pickM, pickLeaf = k, m, best
		}
		cur = nodes[pick]
	}
}

// majorityAbove is the height at which the blocks above fork up to leaf
// first carry majority distinct signers of one epoch, 0 if never.
func majorityAbove(nodes map[core.ID]DescentNode, leaf core.ID, fork uint64, majority int) uint64 {
	if majority <= 0 {
		return 0
	}
	var path []DescentNode
	for x, ok := nodes[leaf]; ok && x.Height > fork; x, ok = nodes[x.Parent] {
		path = append(path, x)
	}
	seen := map[uint32]map[core.ID]bool{}
	for i := len(path) - 1; i >= 0; i-- {
		x := path[i]
		if x.Signer == "" {
			continue
		}
		if seen[x.Epoch] == nil {
			seen[x.Epoch] = map[core.ID]bool{}
		}
		seen[x.Epoch][x.Signer] = true
		if len(seen[x.Epoch]) >= majority {
			return x.Height
		}
	}
	return 0
}
