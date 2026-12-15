package poa

// S5.10 experiment (isolated, not the default protocol): a non-root shard's
// own fork choice by shard.MajorityDescent, the rule its neighbors' S5.6
// view uses with Peer.Descent, so the shard and its neighbors select the
// same branch from the same headers. The store offers every tip that keeps
// its finality and floor (storage chooseHead), so a parent-final anchor
// (raised as the floor by SupportFinality) bounds the choice; above it the
// earliest same-epoch signer majority wins at each fork point, then the
// score. Majority 0 is the score-only control (the ordinary Choice).

import (
	"context"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// DescentChoice is a ClaimChoice selecting heads by MajorityDescent.
type DescentChoice struct {
	*ClaimChoice
	majority int
	epochs   interface{ EpochAt(uint64) uint32 }
}

// NewDescentChoice wraps c; majority is the shard's signer majority.
func NewDescentChoice(c *ClaimChoice, majority int) *DescentChoice {
	d := &DescentChoice{ClaimChoice: c, majority: majority}
	d.epochs, _ = c.deps.Members.(interface{ EpochAt(uint64) uint32 })
	return d
}

func (d *DescentChoice) ChoosesHead() bool { return true }

// ChooseHead descends from the tips' common ancestor.
func (d *DescentChoice) ChooseHead(ctx context.Context, h core.ChainStore, tips []composed.Envelope) (core.ID, bool, error) {
	if len(tips) == 0 {
		return "", false, nil
	}
	if len(tips) == 1 {
		return tips[0].ID(), true, nil
	}
	known := map[core.ID]shardcap.DescentNode{}
	var failed error
	node := func(id core.ID) (shardcap.DescentNode, bool) {
		if n, ok := known[id]; ok {
			return n, true
		}
		b, e := h.Block(ctx, id)
		if e != nil {
			failed = e
			return shardcap.DescentNode{}, false
		}
		env, e := composed.Unwrap(b)
		if e != nil {
			failed = e
			return shardcap.DescentNode{}, false
		}
		n, e := d.descentNode(env)
		if e != nil {
			failed = e
			return shardcap.DescentNode{}, false
		}
		known[id] = n
		return n, true
	}
	ids := make([]core.ID, len(tips))
	for i, t := range tips {
		ids[i] = t.ID()
		n, e := d.descentNode(t)
		if e != nil {
			return "", false, e
		}
		known[n.ID] = n
	}
	root, e := commonAncestor(ids, node)
	if e == nil {
		e = failed
	}
	if e != nil {
		return "", false, e
	}
	got := shardcap.MajorityDescent(root, ids, node, d.majority)
	if failed != nil {
		return "", false, failed
	}
	return got, true, nil
}

func (d *DescentChoice) descentNode(env composed.Envelope) (shardcap.DescentNode, error) {
	f, e := HeaderFinality(env)
	if e != nil {
		return shardcap.DescentNode{}, e
	}
	n := shardcap.DescentNode{ID: env.ID(), Parent: core.ID(string(env.Header.Parent)), Height: env.Header.Height,
		Score:  shardcap.NeighborScore{Justified: f.Justified.Height, View: env.Header.View, Height: env.Header.Height},
		Signer: core.ID(string(env.Header.Producer))}
	if d.epochs != nil {
		n.Epoch = d.epochs.EpochAt(env.Header.Height)
	}
	return n, nil
}

// commonAncestor walks every tip down to the lowest tip height, then all of
// them together until they meet.
func commonAncestor(ids []core.ID, node func(core.ID) (shardcap.DescentNode, bool)) (core.ID, error) {
	cur := make([]shardcap.DescentNode, len(ids))
	low := ^uint64(0)
	for i, id := range ids {
		n, ok := node(id)
		if !ok {
			return "", fmt.Errorf("descent: unknown tip %x", []byte(id))
		}
		cur[i], low = n, min(low, n.Height)
	}
	step := func(i int) error {
		p, ok := node(cur[i].Parent)
		if !ok {
			return fmt.Errorf("descent: unknown parent of %x", []byte(cur[i].ID))
		}
		cur[i] = p
		return nil
	}
	for i := range cur {
		for cur[i].Height > low {
			if e := step(i); e != nil {
				return "", e
			}
		}
	}
	for {
		same := true
		for _, n := range cur[1:] {
			same = same && n.ID == cur[0].ID
		}
		if same {
			return cur[0].ID, nil
		}
		for i := range cur {
			if e := step(i); e != nil {
				return "", e
			}
		}
	}
}
