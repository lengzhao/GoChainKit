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
	// Finality observed on the old head survives the rewind even when the
	// block whose certificate proved it is removed: the highest finalized
	// block becomes a persisted floor that fork choice, further rewinds and
	// restart validation enforce (to's own record may finalize less).
	if v.floorErr != nil {
		return chaincap.BranchChange{}, v.floorErr
	}
	floor := v.floor
	for _, f := range []core.ID{v.floor, hl.Finalized} {
		if f == "" {
			continue
		}
		if ok, e := v.isAncestor(f, to); e != nil || !ok {
			return chaincap.BranchChange{}, errors.Join(chaincap.ErrBelowFinality, e)
		}
		if floor == "" {
			floor = f
		} else if above, e := v.isAncestor(floor, f); e != nil {
			return chaincap.BranchChange{}, e
		} else if above {
			floor = f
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
		if floor != "" {
			if e := put(tx, "meta", []byte(floorKey), floor); e != nil {
				return e
			}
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

// floorKey names the persisted finality floor in the meta namespace.
const floorKey = "finalityFloor"

// finalityFloor reads the persisted floor; "" when none was ever written.
// Any other read or decode failure is returned: the floor protects
// finality, so it is never silently treated as absent.
func (s *KVStore) finalityFloor(ctx context.Context) (core.ID, error) {
	var floor core.ID
	e := s.view(ctx, func(tx capstorage.Reader) error { return get(tx, "meta", []byte(floorKey), &floor) })
	if errors.Is(e, core.ErrNotFound) {
		return "", nil
	}
	if e != nil {
		return "", fmt.Errorf("finality floor: %w", e)
	}
	return floor, nil
}

// FinalityFloor returns the persisted finality floor, "" when none.
func (s *KVStore) FinalityFloor(ctx context.Context) (core.ID, error) { return s.finalityFloor(ctx) }

// checkFloor verifies at start-up that a persisted floor is the head or one
// of its ancestors.
func (s *KVStore) checkFloor(ctx context.Context, head core.ID) error {
	floor, e := s.finalityFloor(ctx)
	if e != nil || floor == "" {
		return e
	}
	ok, e := s.storedView(ctx).isAncestor(floor, head)
	if e != nil {
		return fmt.Errorf("finality floor: %w", e)
	}
	if !ok {
		return fmt.Errorf("finality floor %x is not an ancestor of the head", []byte(floor))
	}
	return nil
}

// RaiseFloor persists id as the finality floor when it is the head or an
// ancestor of it and descends the current floor (S5x: a non-root shard's
// finality comes from signer support and the parent's anchor, not from its
// headers, so the tracker records it here; fork choice, rewinds and restart
// validation then enforce it like a rewind floor). Lower floors are kept.
func (s *KVStore) RaiseFloor(ctx context.Context, id core.ID) error {
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	head, e := s.Head(ctx)
	if e != nil {
		return e
	}
	v := s.storedView(ctx)
	if v.floorErr != nil {
		return v.floorErr
	}
	if ok, e := v.isAncestor(id, head); e != nil || !ok {
		return errors.Join(fmt.Errorf("floor %x is not on the canonical chain", []byte(id)), e)
	}
	if v.floor != "" {
		if ok, e := v.isAncestor(v.floor, id); e != nil || !ok {
			return e // not above the current floor: keep it
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return core.ErrClosed
	}
	return s.db.Update(ctx, func(tx capstorage.Writer) error { return put(tx, "meta", []byte(floorKey), id) })
}

var _ chaincap.Rewinder = (*KVStore)(nil)

// CheckRewind reports, without writing, whether Rewind(to) would be refused
// for dropping a finalized block (chain.ErrBelowFinality): the persisted
// floor and the head's own finality must both stay ancestors of to.
func (s *KVStore) CheckRewind(ctx context.Context, to core.ID) error {
	s.pruneMu.RLock()
	defer s.pruneMu.RUnlock()
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	head, e := s.Head(ctx)
	if e != nil || to == head {
		return e
	}
	v := s.storedView(ctx)
	hl, e := v.link(head)
	if e != nil {
		return e
	}
	if v.floorErr != nil {
		return v.floorErr
	}
	for _, f := range []core.ID{v.floor, hl.Finalized} {
		if f == "" {
			continue
		}
		if ok, e := v.isAncestor(f, to); e != nil || !ok {
			return errors.Join(chaincap.ErrBelowFinality, e)
		}
	}
	return nil
}
