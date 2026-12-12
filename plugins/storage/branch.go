package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/statetree"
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
func branchCandidate(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, chain core.LedgerReader, nodes statetree.Store, parent core.ID, b core.Block, r core.ExecutionResult, graph map[core.ID]branchNode, access ...*bodyAccess) (branchNode, error) {
	if _, ok := graph[parent]; !ok {
		return branchNode{}, core.ErrNotFound
	}
	link, e := p.Parent(b)
	if e != nil {
		return branchNode{}, e
	}
	if link != parent {
		return branchNode{}, core.ErrConflict
	}
	v, e := prepareCommit(ctx, p, chain, nodes, parent, b, r, access...)
	if e != nil {
		return branchNode{}, e
	}
	if e = checkRepeatedTransactions(graph, parent, v.Transactions); e != nil {
		return branchNode{}, e
	}
	score, final, e := branchPolicyFields(ctx, policy, chain, graph, parent, b)
	if e != nil {
		return branchNode{}, e
	}
	return branchNode{Parent: parent, Score: score, Finalized: final, Prepared: v}, nil
}

// checkRepeatedTransactions rejects a transaction already confirmed on the
// candidate's ancestry.
func checkRepeatedTransactions(graph map[core.ID]branchNode, parent core.ID, txs map[core.ID]storedTransaction) error {
	path, e := branchPath(graph, parent)
	if e != nil {
		return e
	}
	for _, ancestorID := range path {
		for tx := range txs {
			if _, exists := graph[ancestorID].Prepared.Transactions[tx]; exists {
				return fmt.Errorf("transaction repeated in branch")
			}
		}
	}
	return nil
}

// branchPolicyFields derives a child's score and finality from its parent's
// record and the policy. It needs the block only, never its state, so recovery
// can re-derive it for every stored block cheaply.
func branchPolicyFields(ctx context.Context, policy chaincap.BranchPolicy, chain core.ChainStore, graph map[core.ID]branchNode, parent core.ID, b core.Block) ([]byte, core.ID, error) {
	ancestor, ok := graph[parent]
	if !ok {
		return nil, "", core.ErrNotFound
	}
	path, e := branchPath(graph, parent)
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
	if final != "" && final != b.ID() && !containsID(path, final) {
		return nil, "", fmt.Errorf("finalized block is not an ancestor")
	}
	// A branch cannot forget or move backwards from its own inherited finality.
	if ancestor.Finalized != "" {
		if final == "" {
			final = ancestor.Finalized
		} else if final != b.ID() {
			fp, e := branchPath(graph, final)
			if e != nil || !containsID(fp, ancestor.Finalized) {
				return nil, "", fmt.Errorf("branch finality regression")
			}
		}
	}
	return bytes.Clone(score), final, nil
}
func planBranch(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, chain core.ChainStore, graph map[core.ID]branchNode, old, id core.ID, access ...*bodyAccess) (branchPlan, error) {
	out := branchPlan{Head: old}
	oldBlock, e := decodeAvailableBlock(ctx, p, graph[old].Prepared.Block, old, access...)
	if e != nil {
		return out, e
	}
	newBlock, e := decodeAvailableBlock(ctx, p, graph[id].Prepared.Block, id, access...)
	if e != nil {
		return out, e
	}
	prefer, e := policy.Prefer(ctx, readOnlyHistory{chain}, oldBlock, newBlock, bytes.Clone(graph[old].Score), bytes.Clone(graph[id].Score))
	if e != nil || !prefer {
		return out, e
	}
	if keeps, e := keepsFinality(graph, old, id); e != nil || !keeps {
		return out, e
	}
	return reorgPlan(graph, old, id)
}
func branchChange(ctx context.Context, p chaincap.BranchProtocol, graph map[core.ID]branchNode, old core.ID, plan branchPlan, access ...*bodyAccess) (chaincap.BranchChange, error) {
	out := chaincap.BranchChange{OldHead: old, NewHead: plan.Head}
	for _, id := range plan.Detached {
		b, e := decodeAvailableBlock(ctx, p, graph[id].Prepared.Block, id, access...)
		if e != nil {
			return out, e
		}
		out.Detached = append(out.Detached, b)
	}
	for _, id := range plan.Attached {
		b, e := decodeAvailableBlock(ctx, p, graph[id].Prepared.Block, id, access...)
		if e != nil {
			return out, e
		}
		out.Attached = append(out.Attached, b)
	}
	return out, nil
}

// prepareBranchImport shares validation and planning while backends retain ownership
// of their atomic commit and head compare-and-swap. Published branch records are
// immutable; loading ancestors on demand needs no lock across policy callbacks.
func prepareBranchImport(ctx context.Context, p chaincap.BranchProtocol, policy chaincap.BranchPolicy, chain core.LedgerReader, nodes statetree.Store, head, parent core.ID, b core.Block, r core.ExecutionResult, linear bool, load func(core.ID) (branchNode, error), access ...*bodyAccess) (branchNode, branchPlan, chaincap.BranchChange, error) {
	var empty branchNode
	var plan branchPlan
	var change chaincap.BranchChange
	if b == nil {
		return empty, plan, change, fmt.Errorf("nil block")
	}
	if linear && parent != head {
		return empty, plan, change, core.ErrConflict
	}
	if _, e := load(b.ID()); e == nil {
		return empty, plan, change, core.ErrAlreadyCommitted
	} else if e != core.ErrNotFound {
		return empty, plan, change, e
	}
	graph := map[core.ID]branchNode{}
	for _, tip := range []core.ID{parent, head} {
		seen := map[core.ID]bool{}
		for tip != "" {
			if e := ctx.Err(); e != nil {
				return empty, plan, change, e
			}
			if seen[tip] {
				return empty, plan, change, fmt.Errorf("branch cycle")
			}
			seen[tip] = true
			if _, ok := graph[tip]; ok {
				break
			}
			n, e := load(tip)
			if e != nil {
				return empty, plan, change, e
			}
			graph[tip] = n
			tip = n.Parent
		}
	}
	n, e := branchCandidate(ctx, p, policy, chain, nodes, parent, b, r, graph, access...)
	if e != nil {
		return empty, plan, change, e
	}
	graph[b.ID()] = n
	plan, e = planBranch(ctx, p, policy, chain, graph, head, b.ID(), access...)
	if e != nil {
		return empty, plan, change, e
	}
	change, e = branchChange(ctx, p, graph, head, plan, access...)
	return n, plan, change, e
}

func (s *KVStore) Import(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult) (chaincap.BranchChange, error) {
	return s.importBlock(ctx, parent, b, r, false)
}
func (s *KVStore) importBlock(ctx context.Context, parent core.ID, b core.Block, r core.ExecutionResult, linear bool) (chaincap.BranchChange, error) {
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
		if fork, e = s.sideForkCheck(ctx, head, parent); e != nil {
			return chaincap.BranchChange{}, e
		}
	}
	load := func(id core.ID) (branchNode, error) {
		var n branchNode
		e := s.view(ctx, func(tx capstorage.Reader) error { return get(tx, "branches", []byte(id), &n) })
		return n, e
	}
	n, plan, change, e := prepareBranchImport(ctx, p, s.policy, s, s.nodes, head, parent, b, r, linear, load, s.body)
	if e != nil {
		return change, e
	}
	evict, e := s.sideAdmission(ctx, b, plan.Head == head, fork)
	if e != nil {
		return chaincap.BranchChange{}, e
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return change, core.ErrClosed
	}
	e = s.db.Update(ctx, func(tx capstorage.Writer) error {
		if e := evictSideRecords(tx, evict); e != nil {
			return e
		}
		return s.commitBranch(ctx, tx, head, n, plan)
	})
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
func (s *KVStore) commitBranch(ctx context.Context, tx capstorage.Writer, expected core.ID, n branchNode, plan branchPlan) error {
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
	if e := put(tx, "branches", []byte(id), n); e != nil {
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
	}
	if s.beforeHead != nil {
		if e := s.beforeHead(); e != nil {
			return e
		}
	}
	return ctx.Err()
}
