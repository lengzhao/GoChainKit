package storage

import (
	"context"
	"errors"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// Rewind implements chain.Rewinder: one transaction moves the head back to
// to, removes the detached blocks from the canonical height and confirmed
// transaction indexes and deletes every stored block descending from to,
// side blocks included. Their state-tree nodes are reclaimed by Prune.
func (s *KVStore) Rewind(ctx context.Context, to core.ID) (chaincap.BranchChange, error) {
	s.pruneMu.RLock()
	defer s.pruneMu.RUnlock()
	p, ok := s.p.(chaincap.BranchProtocol)
	if !ok || s.policy == nil {
		return chaincap.BranchChange{}, fmt.Errorf("branch protocol and policy required")
	}
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	head, e := s.Head(ctx)
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	if to == head {
		return chaincap.BranchChange{OldHead: head, NewHead: head}, nil
	}
	v := s.storedView(ctx)
	if ok, e := v.isAncestor(to, head); e != nil || !ok {
		return chaincap.BranchChange{}, errors.Join(fmt.Errorf("rewind target %x is not an ancestor of the head", []byte(to)), e)
	}
	hl, e := v.link(head)
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	if hl.Finalized != "" {
		if ok, e := v.isAncestor(hl.Finalized, to); e != nil || !ok {
			return chaincap.BranchChange{}, errors.Join(chaincap.ErrBelowFinality, e)
		}
	}
	plan, e := reorgPlan(v, head, to)
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	change, e := branchChange(ctx, p, v, head, plan, s.body)
	if e != nil {
		return change, e
	}
	idx, e := s.sideState(ctx)
	if e != nil {
		return change, e
	}
	drop := map[core.ID]bool{}
	for _, id := range plan.Detached {
		drop[id] = true
	}
	for grown := true; grown; {
		grown = false
		for id, parent := range idx.parents {
			if drop[parent] && !drop[id] {
				drop[id], grown = true, true
			}
		}
	}
	evict := make([]core.ID, 0, len(drop))
	for id := range drop {
		evict = append(evict, id)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return change, core.ErrClosed
	}
	e = s.db.Update(ctx, func(tx capstorage.Writer) error {
		var cur core.ID
		if e := get(tx, "meta", []byte("head"), &cur); e != nil {
			return e
		}
		if cur != head {
			return core.ErrConflict
		}
		for _, h := range plan.Uncanonical {
			if e := tx.Delete(canonicalNS, heightKey(h)); e != nil {
				return e
			}
		}
		for _, id := range plan.Removed {
			for _, name := range []string{"transactions", "receipts"} {
				if e := tx.Delete(name, []byte(id)); e != nil {
					return e
				}
			}
		}
		if e := evictSideRecords(tx, evict); e != nil {
			return e
		}
		if e := put(tx, "meta", []byte("head"), to); e != nil {
			return e
		}
		return ctx.Err()
	})
	s.sides.stale = true
	if errors.Is(e, capstorage.ErrCommitUnknown) {
		return change, errors.Join(core.ErrCommitUnknown, e)
	}
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	return change, nil
}

var _ chaincap.Rewinder = (*KVStore)(nil)
