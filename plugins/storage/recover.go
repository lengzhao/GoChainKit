package storage

import (
	"bytes"
	"context"
	"fmt"
	"reflect"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/storage/statetree"
)

// verifyOpened checks a freshly opened database before it is published. It is
// layered so start-up cost does not grow with chain height times state size:
//
//   - genesis binding and the genesis state-tree root;
//   - the head block, its result revalidated against its parent, and the head
//     state: every tree node hash-checked and the protocol commitment
//     recomputed from the tree;
//   - for branch ledgers, the branch graph structure: parent links, policy
//     score and finality re-derived per block (block decoding only), record
//     consistency with stored roots, and canonical indices.
//
// Re-executing the state of every stored block is an explicit offline
// operation (VerifyAll / gochainkit-storage verify), not a start-up cost.
func (s *KVStore) verifyOpened(ctx context.Context, database capstorage.Database, g preparedCommit, wp chaincap.BranchProtocol) error {
	reader := &KVStore{body: s.body, owner: s.owner, p: s.p, policy: s.policy, db: database}
	reader.nodes = newNodeStore(s.nodes.limit, func() (capstorage.Database, error) { return database, nil })
	head, e := reader.Head(ctx)
	if e == nil {
		_, e = reader.Block(ctx, head)
	}
	if e == nil {
		var tree statetree.NodeID
		e = reader.view(ctx, func(tx capstorage.Reader) error { return get(tx, "stateRoots", []byte(g.ID), &tree) })
		if e == nil && tree != g.Tree {
			e = fmt.Errorf("genesis state tree mismatch")
		}
	}
	if e == nil {
		e = reader.verifyState(ctx, head)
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
		var sides map[core.ID]core.ID
		sides, e = reader.validateBranches(ctx, wp, g)
		if e == nil {
			s.sideMu.Lock()
			s.sides = sideIndex{parents: sides}
			s.sideMu.Unlock()
		}
	}
	return e
}

// verifyState hash-checks every tree node of one block's state and recomputes
// the protocol commitment from the tree. Cost is O(state) for that block.
func (s *KVStore) verifyState(ctx context.Context, id core.ID) error {
	snap, e := s.Snapshot(ctx, id)
	if e != nil {
		return e
	}
	defer snap.Close()
	tree := snap.(statetree.Source).TreeRoot()
	if _, _, e = statetree.Verify(ctx, s.nodes, tree); e != nil {
		return e
	}
	root, e := s.p.CommitState(ctx, snap, nil, nil)
	if e != nil {
		return e
	}
	if root != snap.Root() {
		return fmt.Errorf("state commitment mismatch")
	}
	return nil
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

// validateBranches revalidates every stored fork before publishing the
// database and returns the side index (non-canonical block to parent).
func (s *KVStore) validateBranches(ctx context.Context, p chaincap.BranchProtocol, g preparedCommit) (map[core.ID]core.ID, error) {
	graph, head, e := s.branchGraph(ctx)
	if e != nil {
		return nil, e
	}
	if e = s.checkBranchGraph(ctx, p, g, graph, head); e != nil {
		return nil, e
	}
	return buildSideIndex(graph, head)
}

func (s *KVStore) checkBranchGraph(ctx context.Context, p chaincap.BranchProtocol, g preparedCommit, graph map[core.ID]branchNode, head core.ID) error {
	genesis, ok := graph[g.ID]
	if !ok || genesis.Parent != "" || genesis.Prepared.ID != g.ID {
		return fmt.Errorf("invalid branch genesis")
	}
	if !bytes.Equal(genesis.Prepared.Block, g.Block) || genesis.Prepared.Tree != g.Tree || genesis.Prepared.Root != g.Root {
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
		if _, e := total(n.Parent); e != nil {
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
		if n.Prepared.ID != id {
			return nil, fmt.Errorf("branch records mismatch")
		}
		if e := checkRepeatedTransactions(graph, n.Parent, n.Prepared.Transactions); e != nil {
			return nil, fmt.Errorf("transaction repeated in recovered branch")
		}
		// The parent's stored score was verified by the recursion above.
		score, final, e := branchPolicyFields(ctx, s.policy, s, graph, n.Parent, b)
		if e != nil {
			return nil, e
		}
		if !bytes.Equal(score, n.Score) {
			return nil, fmt.Errorf("branch score mismatch")
		}
		if final != n.Finalized {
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
	eligibleIDs, e := pruneCandidates(ctx, graph, head, 1)
	if e != nil {
		return e
	}
	eligible := make(map[core.ID]bool, len(eligibleIDs))
	for _, id := range eligibleIDs {
		eligible[id] = true
	}
	return s.view(ctx, func(tx capstorage.Reader) error {
		hasMarkers, err := tx.HasNamespace("prunedStates")
		if err != nil {
			return err
		}
		if hasMarkers {
			if err = tx.Scan("prunedStates", nil, func(k, v []byte) error {
				if !eligible[core.ID(k)] || !bytes.Equal(v, []byte{1}) {
					return fmt.Errorf("invalid pruned state marker")
				}
				if _, err := tx.Get("stateRoots", k); err == nil {
					return fmt.Errorf("pruned state still present")
				} else if err != capstorage.ErrNotFound {
					return err
				}
				return nil
			}); err != nil {
				return err
			}
		}
		count := 0
		if e := tx.Scan("blocks", nil, func(k, v []byte) error {
			n, ok := graph[core.ID(k)]
			if !ok {
				return fmt.Errorf("block absent from branch graph")
			}
			var tree statetree.NodeID
			var root core.Commitment
			stateErr := get(tx, "stateRoots", k, &tree)
			pruned := false
			if stateErr == core.ErrNotFound {
				has, err := tx.HasNamespace("prunedStates")
				if err != nil {
					return err
				}
				if has {
					marker, err := tx.Get("prunedStates", k)
					if err == nil && bytes.Equal(marker, []byte{1}) {
						pruned = true
					} else if err != nil && err != capstorage.ErrNotFound {
						return err
					}
				}
			}
			if stateErr != nil && !pruned {
				return stateErr
			}
			if e := get(tx, "roots", k, &root); e != nil {
				return e
			}
			var data []byte
			if e := get(tx, "blocks", k, &data); e != nil {
				return e
			}
			if !bytes.Equal(data, n.Prepared.Block) || (!pruned && tree != n.Prepared.Tree) || root != n.Prepared.Root {
				return fmt.Errorf("branch record disagrees with stored block")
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

// VerifyAll is the offline full check: for every stored block it re-derives the
// commit from the parent state and the stored execution result (state tree,
// commitment, transaction and receipt records) and hash-checks the whole
// state tree. Cost is O(blocks × state); it is not part of Start.
func (s *KVStore) VerifyAll(ctx context.Context) error {
	var ids []core.ID
	if e := s.view(ctx, func(tx capstorage.Reader) error {
		return tx.Scan("blocks", nil, func(k, _ []byte) error {
			ids = append(ids, core.ID(k))
			return nil
		})
	}); e != nil {
		return e
	}
	var genesis core.ID
	if e := s.view(ctx, func(tx capstorage.Reader) error { return get(tx, "meta", []byte("genesisID"), &genesis) }); e != nil {
		return e
	}
	for _, id := range ids {
		if e := s.verifyState(ctx, id); e != nil {
			return fmt.Errorf("block %x: %w", []byte(id), e)
		}
		if id == genesis {
			continue
		}
		var result core.ExecutionResult
		var tree statetree.NodeID
		var root core.Commitment
		if e := s.view(ctx, func(tx capstorage.Reader) error {
			if e := get(tx, "results", []byte(id), &result); e != nil {
				return e
			}
			if e := get(tx, "stateRoots", []byte(id), &tree); e != nil {
				return e
			}
			return get(tx, "roots", []byte(id), &root)
		}); e != nil {
			return e
		}
		b, e := s.Block(ctx, id)
		if e != nil {
			return e
		}
		prepared, e := prepareCommit(ctx, s.p, s, s.nodes, result.Parent, b, result, s.body)
		if e != nil {
			return fmt.Errorf("block %x: %w", []byte(id), e)
		}
		if prepared.Tree != tree || prepared.Root != root {
			return fmt.Errorf("block %x: re-derived state disagrees with stored roots", []byte(id))
		}
	}
	return nil
}
