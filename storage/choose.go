package storage

import (
	"context"
	"fmt"
	"slices"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
)

// importHistory is read-only history with the block being imported visible.
type importHistory struct {
	core.ChainStore
	b core.Block
}

func (h importHistory) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if h.b != nil && id == h.b.ID() {
		return h.b, ctx.Err()
	}
	return h.ChainStore.Block(ctx, id)
}

// candidateTips lists every stored leaf (side tips and the head) plus b,
// sorted by ID. Caller holds sideMu.
func (s *KVStore) candidateTips(ctx context.Context, head core.ID, b core.Block, parent core.ID) ([]core.ID, error) {
	idx, e := s.sideState(ctx)
	if e != nil {
		return nil, e
	}
	inner := map[core.ID]bool{}
	for _, p := range idx.parents {
		inner[p] = true
	}
	if b != nil {
		inner[parent] = true
	}
	var out []core.ID
	add := func(id core.ID) {
		if !inner[id] && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	for id := range idx.parents {
		add(id)
	}
	add(head)
	if b != nil {
		add(b.ID())
	}
	slices.Sort(out)
	return out, nil
}

// chooseHead lets a HeadChooser policy replace the pairwise plan with the
// head it selects among all candidate tips. The switch keeps every finality
// rule (keepsFinality); a choice that would break them leaves plan as is.
func (s *KVStore) chooseHead(ctx context.Context, p chaincap.BranchProtocol, hc chaincap.HeadChooser, v *branchView, head, parent core.ID, b core.Block, plan branchPlan, change chaincap.BranchChange) (branchPlan, chaincap.BranchChange, error) {
	ids, e := s.candidateTips(ctx, head, b, parent)
	if e != nil {
		return plan, change, e
	}
	// Only tips that keep the head's finality and the persisted floor are
	// candidates (S5.10): a chooser never sees a branch it may not take.
	kept := ids[:0:0]
	for _, id := range ids {
		if id == head || (b != nil && id == b.ID()) {
			kept = append(kept, id)
			continue
		}
		if ok, e := keepsFinality(v, head, id); e != nil {
			return plan, change, e
		} else if ok {
			kept = append(kept, id)
		}
	}
	ids = kept
	tips := make([]core.Block, 0, len(ids))
	for _, id := range ids {
		if b != nil && id == b.ID() {
			tips = append(tips, b)
			continue
		}
		blk, e := v.block(ctx, p, id, s.body)
		if e != nil {
			return plan, change, e
		}
		tips = append(tips, blk)
	}
	target, ok, e := hc.ChooseHead(ctx, readOnlyHistory{importHistory{s, b}}, tips)
	if e != nil || !ok || target == plan.Head {
		return plan, change, e
	}
	if !slices.Contains(ids, target) {
		return plan, change, fmt.Errorf("chosen head %x is not a candidate tip", []byte(target))
	}
	if target == head {
		return branchPlan{Head: head}, chaincap.BranchChange{OldHead: head, NewHead: head}, nil
	}
	if keeps, e := keepsFinality(v, head, target); e != nil || !keeps {
		return plan, change, e
	}
	np, e := reorgPlan(v, head, target)
	if e != nil {
		return plan, change, e
	}
	nc, e := branchChange(ctx, p, v, head, np, s.body)
	if e != nil {
		return plan, change, e
	}
	return np, nc, nil
}

// HeadChoice reports the head a HeadChooser policy selects among the stored
// tips (ok=false without one); VerifyAll and restart checks compare it with
// the persisted head.
func (s *KVStore) HeadChoice(ctx context.Context) (core.ID, bool, error) {
	hc, ok := s.policy.(chaincap.HeadChooser)
	p, bok := s.p.(chaincap.BranchProtocol)
	if !ok || !bok || !hc.ChoosesHead() {
		return "", false, nil
	}
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	head, e := s.Head(ctx)
	if e != nil {
		return "", false, e
	}
	plan, _, e := s.chooseHead(ctx, p, hc, s.storedView(ctx), head, "", nil, branchPlan{Head: head}, chaincap.BranchChange{})
	return plan.Head, true, e
}
