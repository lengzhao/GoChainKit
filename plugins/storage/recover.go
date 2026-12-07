package storage

import (
	"bytes"
	"context"
	"fmt"
	"reflect"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// verifyOpened verifies a freshly opened database before it is published: the head
// block and snapshot decode and match their commitments, the head result
// revalidates against its parent, and for branch ledgers every stored fork is
// re-derived and checked against the policy and canonical indices.
func (s *KVStore) verifyOpened(ctx context.Context, database capstorage.Database, g preparedCommit, wp chaincap.BranchProtocol) error {
	reader := &KVStore{body: s.body, owner: s.owner, p: s.p, policy: s.policy, db: database}
	head, e := reader.Head(ctx)
	if e == nil {
		_, e = reader.Block(ctx, head)
	}
	if e == nil {
		snap, err := reader.Snapshot(ctx, head)
		if err != nil {
			e = err
		} else {
			if head == g.ID && snap.Root() != g.Root {
				e = fmt.Errorf("genesis state mismatch")
			}
			snap.Close()
		}
	}
	if e == nil && head != g.ID {
		var result core.ExecutionResult
		e = reader.view(ctx, func(tx capstorage.Reader) error { return get(tx, "results", []byte(head), &result) })
		if e == nil {
			var parent, block core.Block
			parent, e = reader.Block(ctx, result.Parent)
			if e == nil {
				block, e = reader.Block(ctx, head)
			}
			if e == nil {
				e = s.p.ValidateBlock(ctx, reader, parent, block, result)
			}
			if e == nil {
				var snap core.StateReader
				snap, e = reader.Snapshot(ctx, head)
				if e == nil {
					if snap.Root() != result.StateRoot {
						e = fmt.Errorf("recovered result root mismatch")
					}
					snap.Close()
				}
			}
		}
	}
	if e == nil && s.policy != nil {
		e = reader.validateBranches(ctx, wp, g)
	}
	return e
}

func (s *KVStore) branchGraph(ctx context.Context) (map[core.ID]branchNode, core.ID, error) {
	graph := map[core.ID]branchNode{}
	var head core.ID
	e := s.view(ctx, func(tx capstorage.Reader) error {
		if e := get(tx, "meta", []byte("head"), &head); e != nil {
			return e
		}
		if has, e := tx.HasNamespace("branches"); e != nil {
			return e
		} else if !has {
			return fmt.Errorf("missing branch records")
		}
		return tx.Scan("branches", nil, func(k, v []byte) error {
			var n branchNode
			if e := get(tx, "branches", k, &n); e != nil {
				return e
			}
			graph[core.ID(k)] = n
			return nil
		})
	})
	return graph, head, e
}

// validateBranches revalidates every stored fork before publishing the database.
func (s *KVStore) validateBranches(ctx context.Context, p chaincap.BranchProtocol, g preparedCommit) error {
	graph, head, e := s.branchGraph(ctx)
	if e != nil {
		return e
	}
	genesis, ok := graph[g.ID]
	if !ok || genesis.Parent != "" || genesis.Prepared.ID != g.ID {
		return fmt.Errorf("invalid branch genesis")
	}
	if !reflect.DeepEqual(genesis.Prepared.Block, g.Block) || !reflect.DeepEqual(genesis.Prepared.State, g.State) || genesis.Prepared.Root != g.Root {
		return fmt.Errorf("branch genesis mismatch")
	}
	if _, ok := graph[head]; !ok {
		return fmt.Errorf("missing canonical branch")
	}
	expectedGenesis, e := branchGenesis(ctx, p, s.policy, g, s.body)
	if e != nil {
		return e
	}
	if !bytes.Equal(genesis.Score, expectedGenesis.Score) || genesis.Finalized != expectedGenesis.Finalized {
		return fmt.Errorf("branch genesis policy mismatch")
	}
	visiting := map[core.ID]bool{}
	scores := map[core.ID][]byte{g.ID: bytes.Clone(expectedGenesis.Score)}
	var total func(core.ID) ([]byte, error)
	total = func(id core.ID) ([]byte, error) {
		if v, ok := scores[id]; ok {
			return bytes.Clone(v), nil
		}
		n, ok := graph[id]
		if !ok {
			return nil, core.ErrNotFound
		}
		if visiting[id] {
			return nil, fmt.Errorf("branch cycle")
		}
		visiting[id] = true
		parent, e := total(n.Parent)
		if e != nil {
			return nil, e
		}
		b, e := s.Block(ctx, id)
		if e != nil {
			return nil, e
		}
		link, e := p.Parent(b)
		if e != nil || link != n.Parent {
			return nil, fmt.Errorf("branch parent mismatch")
		}
		prepared, e := prepareCommit(ctx, p, s, n.Parent, b, n.Prepared.Result, s.body)
		if e != nil {
			return nil, e
		}
		if !reflect.DeepEqual(prepared, n.Prepared) {
			return nil, fmt.Errorf("branch records mismatch")
		}
		snap, e := s.Snapshot(ctx, id)
		if e != nil {
			return nil, e
		}
		entries, e := core.ReadState(ctx, snap)
		root := snap.Root()
		snap.Close()
		if e != nil {
			return nil, e
		}
		if root != prepared.Root || !reflect.DeepEqual(entries, prepared.State) {
			return nil, fmt.Errorf("branch snapshot mismatch")
		}
		ancestorPath, e := branchPath(graph, n.Parent)
		if e != nil {
			return nil, e
		}
		for _, ancestorID := range ancestorPath {
			for tx := range prepared.Transactions {
				if _, exists := graph[ancestorID].Prepared.Transactions[tx]; exists {
					return nil, fmt.Errorf("transaction repeated in recovered branch")
				}
			}
		}
		score, e := s.policy.Score(ctx, readOnlyHistory{s}, b, bytes.Clone(parent))
		if e != nil {
			return nil, e
		}
		if !bytes.Equal(score, n.Score) {
			return nil, fmt.Errorf("branch score mismatch")
		}
		candidate, e := branchCandidate(ctx, p, s.policy, s, n.Parent, b, n.Prepared.Result, graph, s.body)
		if e != nil {
			return nil, e
		}
		if candidate.Finalized != n.Finalized {
			return nil, fmt.Errorf("branch finality mismatch")
		}
		scores[id] = bytes.Clone(score)
		visiting[id] = false
		return bytes.Clone(score), nil
	}
	for id := range graph {
		if _, e := total(id); e != nil {
			return e
		}
	}
	for id := range graph {
		plan, e := planBranch(ctx, p, s.policy, s, graph, head, id, s.body)
		if e != nil {
			return e
		}
		if plan.Head != head {
			return fmt.Errorf("canonical branch violates policy")
		}
	}
	path, e := branchPath(graph, head)
	if e != nil {
		return e
	}
	expectedTx := map[core.ID]storedTransaction{}
	expectedReceipts := map[core.ID]core.Receipt{}
	for _, id := range path {
		for tx, r := range graph[id].Prepared.Transactions {
			if _, exists := expectedTx[tx]; exists {
				return fmt.Errorf("duplicate canonical transaction")
			}
			expectedTx[tx] = r
		}
		for tx, r := range graph[id].Prepared.Receipts {
			expectedReceipts[tx] = r
		}
	}
	return s.view(ctx, func(tx capstorage.Reader) error {
		count := 0
		if e := tx.Scan("blocks", nil, func(k, v []byte) error {
			if _, ok := graph[core.ID(k)]; !ok {
				return fmt.Errorf("block absent from branch graph")
			}
			count++
			return nil
		}); e != nil {
			return e
		}
		if count != len(graph) {
			return fmt.Errorf("branch graph block count mismatch")
		}
		actualTx := map[core.ID]storedTransaction{}
		if e := tx.Scan("transactions", nil, func(k, v []byte) error {
			var r storedTransaction
			if e := get(tx, "transactions", k, &r); e != nil {
				return e
			}
			actualTx[core.ID(k)] = r
			return nil
		}); e != nil {
			return e
		}
		actualReceipts := map[core.ID]core.Receipt{}
		if e := tx.Scan("receipts", nil, func(k, v []byte) error {
			var r core.Receipt
			if e := get(tx, "receipts", k, &r); e != nil {
				return e
			}
			actualReceipts[core.ID(k)] = r
			return nil
		}); e != nil {
			return e
		}
		if !reflect.DeepEqual(actualTx, expectedTx) || !reflect.DeepEqual(actualReceipts, expectedReceipts) {
			return fmt.Errorf("canonical branch index mismatch")
		}
		return nil
	})
}
