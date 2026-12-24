package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
)

type branchNode struct {
	Parent    core.ID
	Score     []byte
	Finalized core.ID
	Prepared  preparedCommit
}
type branchPlan struct {
	Head               core.ID
	Detached, Attached []core.ID
	Removed            []core.ID
	Transactions       map[core.ID]storedTransaction
	Receipts           map[core.ID]core.Receipt
	// Uncanonical and Canonical update the canonical height index on a switch.
	Uncanonical []uint64
	Canonical   []canonicalEntry
}
type canonicalEntry struct {
	Height uint64
	ID     core.ID
}

func branchGenesis(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, g preparedCommit, access ...*bodyAccess) (branchNode, error) {
	b, e := decodeAvailableBlock(ctx, p, g.Block, g.ID, access...)
	if e != nil {
		return branchNode{}, e
	}
	parent, e := p.Parent(b)
	if e != nil {
		return branchNode{}, e
	}
	if parent != "" {
		return branchNode{}, fmt.Errorf("genesis must have no parent")
	}
	score, e := policy.Score(ctx, genesisHistory{p: p, b: b, body: firstBody(access)}, b, nil)
	if e != nil {
		return branchNode{}, e
	}
	final, e := policy.Finalized(ctx, genesisHistory{p: p, b: b, body: firstBody(access)}, b)
	if e != nil {
		return branchNode{}, e
	}
	if final != "" && final != g.ID {
		return branchNode{}, fmt.Errorf("invalid genesis finality")
	}
	return branchNode{Score: bytes.Clone(score), Finalized: final, Prepared: g}, nil
}
func branchCandidate(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, chain core.LedgerReader, nodes statetree.Store, v *branchView, head, parent core.ID, b core.Block, r core.ExecutionResult, access ...*bodyAccess) (branchNode, branchLink, error) {
	pl, e := v.link(parent)
	if e != nil {
		return branchNode{}, branchLink{}, e
	}
	link, e := p.Parent(b)
	if e != nil {
		return branchNode{}, branchLink{}, e
	}
	if link != parent {
		return branchNode{}, branchLink{}, core.ErrConflict
	}
	prepared, e := prepareCommit(ctx, p, chain, nodes, parent, b, r, access...)
	if e != nil {
		return branchNode{}, branchLink{}, e
	}
	if e = v.checkRepeated(head, parent, prepared.Transactions); e != nil {
		return branchNode{}, branchLink{}, e
	}
	score, final, e := branchPolicyFields(ctx, policy, chain, v, parent, b)
	if e != nil {
		return branchNode{}, branchLink{}, e
	}
	n := branchNode{Parent: parent, Score: score, Finalized: final, Prepared: prepared}
	return n, linkOf(n, pl.Height+1), nil
}

// branchPolicyFields derives a child's score and finality from its parent's
// record and the policy. It needs the block only, never its state, so recovery
// can re-derive it cheaply. Ancestry checks are bounded by the side-branch
// length through the view's canonical index.
func branchPolicyFields(ctx context.Context, policy chaincap.BranchPolicy, chain core.ChainStore, v *branchView, parent core.ID, b core.Block) ([]byte, core.ID, error) {
	ancestor, e := v.link(parent)
	if e != nil {
		return nil, "", e
	}
	score, e := policy.Score(ctx, readOnlyHistory{chain}, b, bytes.Clone(ancestor.Score))
	if e != nil {
		return nil, "", e
	}
	final, e := policy.Finalized(ctx, readOnlyHistory{chain}, b)
	if e != nil {
		return nil, "", e
	}
	if final != "" && final != b.ID() {
		if ok, e := v.isAncestor(final, parent); e != nil {
			return nil, "", e
		} else if !ok {
			return nil, "", fmt.Errorf("finalized block is not an ancestor")
		}
	}
	// A branch cannot forget or move backwards from its own inherited finality.
	if ancestor.Finalized != "" {
		if final == "" {
			final = ancestor.Finalized
		} else if final != b.ID() {
			if ok, e := v.isAncestor(ancestor.Finalized, final); e != nil || !ok {
				return nil, "", fmt.Errorf("branch finality regression")
			}
		}
	}
	return bytes.Clone(score), final, nil
}
func planBranch(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, chain core.ChainStore, v *branchView, old, id core.ID, access ...*bodyAccess) (branchPlan, error) {
	out := branchPlan{Head: old}
	ol, e := v.link(old)
	if e != nil {
		return out, e
	}
	nl, e := v.link(id)
	if e != nil {
		return out, e
	}
	oldBlock, e := v.block(ctx, p, old, access...)
	if e != nil {
		return out, e
	}
	newBlock, e := v.block(ctx, p, id, access...)
	if e != nil {
		return out, e
	}
	prefer, e := policy.Prefer(ctx, readOnlyHistory{chain}, oldBlock, newBlock, bytes.Clone(ol.Score), bytes.Clone(nl.Score))
	if e != nil || !prefer {
		return out, e
	}
	if keeps, e := keepsFinality(v, old, id); e != nil || !keeps {
		return out, e
	}
	return reorgPlan(v, old, id)
}
func branchChange(ctx context.Context, p chaincap.BranchProtocol, v *branchView, old core.ID, plan branchPlan, access ...*bodyAccess) (chaincap.BranchChange, error) {
	out := chaincap.BranchChange{OldHead: old, NewHead: plan.Head}
	for _, list := range []struct {
		ids []core.ID
		dst *[]core.Block
	}{{plan.Detached, &out.Detached}, {plan.Attached, &out.Attached}} {
		for _, id := range list.ids {
			b, e := v.block(ctx, p, id, access...)
			if e != nil {
				return out, e
			}
			*list.dst = append(*list.dst, b)
		}
	}
	return out, nil
}

// prepareBranchImport shares validation and planning while backends retain
// ownership of their atomic commit and head compare-and-swap. The view loads
// only the records between parent, head and their fork point, so the cost is
// independent of chain height.
func prepareBranchImport(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, chain core.LedgerReader, nodes statetree.Store, v *branchView, head, parent core.ID, b core.Block, r core.ExecutionResult, linear bool, access ...*bodyAccess) (branchNode, branchLink, branchPlan, chaincap.BranchChange, error) {
	var empty branchNode
	var link branchLink
	var plan branchPlan
	var change chaincap.BranchChange
	if b == nil {
		return empty, link, plan, change, fmt.Errorf("nil block")
	}
	if linear && parent != head {
		return empty, link, plan, change, core.ErrConflict
	}
	if _, e := v.link(b.ID()); e == nil {
		return empty, link, plan, change, core.ErrAlreadyCommitted
	} else if e != core.ErrNotFound {
		return empty, link, plan, change, e
	}
	n, link, e := branchCandidate(ctx, p, policy, chain, nodes, v, head, parent, b, r, access...)
	if e != nil {
		return empty, link, plan, change, e
	}
	v.add(b.ID(), n, link)
	plan, e = planBranch(ctx, p, policy, chain, v, head, b.ID(), access...)
	if e != nil {
		return empty, link, plan, change, e
	}
	change, e = branchChange(ctx, p, v, head, plan, access...)
	return n, link, plan, change, e
}

func (s *KVStore) Import(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult) (chaincap.BranchChange, error) {
	return s.importBlock(ctx, parent, b, r, false)
}
func (s *KVStore) importBlock(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult, linear bool) (chaincap.BranchChange, error) {
	if s.group != nil {
		done, err := s.group.BeginWrite()
		if err != nil {
			return chaincap.BranchChange{}, err
		}
		defer done()
	}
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
	var fork *sideForkResult
	if !linear && b != nil {
		recovering, err := s.recoveryBlock(ctx, parent, b.ID())
		if err != nil {
			return chaincap.BranchChange{}, err
		}
		if !recovering {
			fork, e = s.sideForkCheck(ctx, head, parent)
		}
		if e != nil {
			return chaincap.BranchChange{}, e
		}
	}
	n, link, plan, change, e := prepareBranchImport(ctx, p, s.policy, s, s.nodes, s.storedView(ctx), head, parent, b, r, linear, s.body)
	if e != nil {
		return change, e
	}
	evict, e := s.sideAdmission(ctx, b, plan.Head == head, fork)
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	write := func(pending []chaincap.Rewind) error {
		s.mu.RLock()
		defer s.mu.RUnlock()
		if s.db == nil {
			return core.ErrClosed
		}
		return s.db.Update(ctx, func(tx capstorage.Writer) error {
			if e := evictSideRecords(tx, evict); e != nil {
				return e
			}
			if err := putRewinds(tx, plan.Head, pending); err != nil {
				return err
			}
			return s.commitBranch(ctx, tx, head, n, link, plan)
		})
	}
	if s.group != nil && plan.Head != head {
		e = s.group.Publish(ctx, s.linked.BranchShard(), change, write)
	} else {
		e = write(nil)
	}
	if errors.Is(e, capstorage.ErrCommitUnknown) {
		s.sides.stale = true
		return change, errors.Join(core.ErrCommitUnknown, e)
	}
	if e == nil {
		s.cacheNodes(n.Prepared.nodes)
		s.noteBranchCommit(p, head, parent, b, change, plan, evict)
	}
	return change, e
}
func (s *KVStore) commitBranch(ctx context.Context, tx capstorage.Writer, expected core.ID, n branchNode, link branchLink, plan branchPlan) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	id := n.Prepared.ID
	if exists, e := hasRecord(tx, "blocks", []byte(id)); e != nil {
		return e
	} else if exists {
		return core.ErrAlreadyCommitted
	}
	var head core.ID
	if e := get(tx, "meta", []byte("head"), &head); e != nil {
		return e
	}
	if head != expected {
		return core.ErrConflict
	}
	// Do not let another canonical switch invalidate the unacknowledged
	// pool delta after a crash. Side-only data remains admissible.
	if s.finality != nil && plan.Head != expected {
		current, err := readPublication(tx)
		if err != nil {
			return err
		}
		if current.Old != "" {
			return fmt.Errorf("pending decision pool reconciliation")
		}
	}
	if e := putIndex(tx, id, link, plan, plan.Head != expected); e != nil {
		return e
	}
	if e := putNodes(tx, n.Prepared.nodes); e != nil {
		return e
	}
	for _, item := range []struct {
		b string
		v any
	}{{"blocks", n.Prepared.Block}, {"stateRoots", n.Prepared.Tree}, {"roots", n.Prepared.Root}, {"results", n.Prepared.Result}} {
		if e := put(tx, item.b, []byte(id), item.v); e != nil {
			return e
		}
	}
	if plan.Head != expected {
		if e := applyCanonical(tx, plan); e != nil {
			return e
		}
	}
	if s.beforeHead != nil {
		if e := s.beforeHead(); e != nil {
			return e
		}
	}
	return ctx.Err()
}

func applyCanonical(tx capstorage.Writer, plan branchPlan) error {
	for _, id := range plan.Removed {
		for _, name := range []string{"transactions", "receipts"} {
			if e := tx.Delete(name, []byte(id)); e != nil {
				return e
			}
		}
	}
	for id, r := range plan.Transactions {
		if e := put(tx, "transactions", []byte(id), r); e != nil {
			return e
		}
	}
	for id, r := range plan.Receipts {
		if e := put(tx, "receipts", []byte(id), r); e != nil {
			return e
		}
	}
	if e := put(tx, "meta", []byte("head"), plan.Head); e != nil {
		return e
	}
	return nil
}
