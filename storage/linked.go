package storage

import (
	"context"
	"fmt"
	"maps"
	"slices"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// Committed in the source transaction. An intent can never belong to a
// different canonical head, even if a database is restored independently.
type rewindIntent struct {
	Head core.ID
	Plan []chaincap.Rewind
}

var rewindKey = []byte("pendingRewinds")

// The adapter keeps the rewind operation off the public KVStore API.
// The group holds the writer lock across planning and application.
type linkedLedger struct {
	*KVStore
	chaincap.LinkedProtocol
}

// Reapply the protocol's dependency policy to persisted tips and promotions.
// Join runs after each ledger has verified its own durable certificate chain.
func (s linkedLedger) CheckReference(ctx context.Context, r chaincap.BranchReference) error {
	if checker, ok := s.finality.(chaincap.ReferenceChecker); ok {
		return checker.CheckReference(ctx, r)
	}
	return nil
}

func (s linkedLedger) PendingRewinds(ctx context.Context) ([]chaincap.Rewind, error) {
	var intent rewindIntent
	err := s.view(ctx, func(tx capstorage.Reader) error {
		if err := get(tx, "meta", rewindKey, &intent); err != nil {
			return err
		}
		var head core.ID
		if err := get(tx, "meta", []byte("head"), &head); err != nil {
			return fmt.Errorf("rewind source missing head")
		}
		if head != intent.Head || len(intent.Plan) == 0 {
			return core.ErrConflict
		}
		return nil
	})
	if replication.OnlyMissing(err) {
		return nil, nil
	}
	return intent.Plan, err
}
func (s *KVStore) update(ctx context.Context, fn func(capstorage.Writer) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return core.ErrClosed
	}
	return s.db.Update(ctx, fn)
}
func (s linkedLedger) ClearRewinds(ctx context.Context) error {
	return s.update(ctx, func(tx capstorage.Writer) error { return tx.Delete("meta", rewindKey) })
}
func (s linkedLedger) CheckRewind(ctx context.Context, r chaincap.Rewind) error {
	return s.rewind(ctx, r, false)
}
func (s linkedLedger) Rewind(ctx context.Context, r chaincap.Rewind) error {
	return s.rewind(ctx, r, true)
}
func (s linkedLedger) rewind(ctx context.Context, r chaincap.Rewind, apply bool) error {
	head, err := s.Head(ctx)
	if err != nil {
		return err
	}
	if r.Shard != s.BranchShard() || r.Target == "" || r.Old == "" || head != r.Old && head != r.Target {
		return core.ErrConflict
	}
	v := s.storedView(ctx)
	ok, err := v.isAncestor(r.Target, r.Old)
	if err != nil {
		return err
	}
	if !ok {
		return core.ErrConflict
	}
	ok, err = keepsFinality(v, r.Old, r.Target)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("shard %d rewind crosses finality: %w", r.Shard, chaincap.ErrDependency)
	}
	if head == r.Target {
		return nil
	}
	if err := s.view(ctx, s.checkSwitch); err != nil {
		return err
	}
	plan, err := reorgPlan(v, head, r.Target)
	if err != nil {
		return err
	}
	if !apply {
		return s.verifyState(ctx, r.Target)
	}
	return s.switchStored(ctx, head, plan, nil)
}

// Only needed after an induced rewind. Do not take sideMu inside the
// publication gate: concurrent admission may be waiting for a head read.
func (s linkedLedger) SideIDs(ctx context.Context) ([]core.ID, error) {
	sides, err := s.scanSides(ctx)
	return slices.Sorted(maps.Keys(sides)), err
}

func (s linkedLedger) Reconsider(ctx context.Context, id core.ID, publish chaincap.PublishStored) error {
	head, err := s.Head(ctx)
	if err != nil || head == id {
		return err
	}
	v := s.storedView(ctx)
	if _, err = v.link(id); replication.OnlyMissing(err) {
		return nil
	} else if err != nil {
		return err
	}
	p := s.p.(chaincap.BranchProtocol)
	plan, err := planBranch(ctx, p, s.policy, s, v, head, id, s.body)
	if err != nil || plan.Head == head {
		return err
	}
	change, err := branchChange(ctx, p, v, head, plan, s.body)
	if err != nil {
		return err
	}
	return publish(change, func(pending []chaincap.Rewind) error {
		if err := s.verifyState(ctx, id); err != nil {
			return err
		}
		return s.switchStored(ctx, head, plan, pending)
	})
}

// The records already exist. Update the same indices and intent as Import.
func (s linkedLedger) switchStored(ctx context.Context, head core.ID, plan branchPlan, pending []chaincap.Rewind) error {
	err := s.update(ctx, func(tx capstorage.Writer) error {
		if err := s.checkSwitch(tx); err != nil {
			return err
		}
		return writeSwitch(tx, head, plan, pending)
	})
	s.sidesDirty.Store(true)
	return err
}
func putRewinds(tx capstorage.Writer, head core.ID, plan []chaincap.Rewind) error {
	if len(plan) == 0 {
		return nil
	}
	return put(tx, "meta", rewindKey, rewindIntent{Head: head, Plan: plan})
}

func writeSwitch(tx capstorage.Writer, head core.ID, plan branchPlan, pending []chaincap.Rewind) error {
	var actual core.ID
	if err := get(tx, "meta", []byte("head"), &actual); err != nil {
		return err
	}
	if actual != head {
		return core.ErrConflict
	}
	if err := putCanonicalHeights(tx, plan); err != nil {
		return err
	}
	if err := putRewinds(tx, plan.Head, pending); err != nil {
		return err
	}
	return applyCanonical(tx, plan)
}

// ValidationRoster always reads through the ledger that verified this branch.
func (s linkedLedger) ValidationRoster(ctx context.Context, shardID, height uint64, id core.ID) ([]byte, error) {
	v, ok := s.finality.(interface {
		ValidationRoster(context.Context, core.LedgerReader, uint64, uint64, core.ID) ([]byte, error)
	})
	if !ok {
		return nil, fmt.Errorf("missing validation roster reader")
	}
	return v.ValidationRoster(ctx, s.KVStore, shardID, height, id)
}
