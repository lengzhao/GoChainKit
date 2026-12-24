package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
)

// verifyOpened checks a freshly opened database before it is published. It is
// layered so start-up cost does not grow with chain height times state size:
//
//   - genesis binding and the genesis state-tree root;
//   - the head block, its result revalidated against its parent, and the head
//     state: every tree node hash-checked and the protocol commitment
//     recomputed from the tree;
//   - for branch ledgers, validateBranches: the whole link and canonical
//     index structure and record key sets, and a deep re-derivation of the
//     reorg window and side blocks (every block with fullBranchCheck).
//
// Re-executing the state of every stored block, and the deep check of every
// branch record, are explicit offline operations (VerifyAll /
// gochainkit-storage verify), not start-up costs.
func (s *KVStore) verifyOpened(ctx context.Context, database capstorage.Database, g preparedCommit, wp chaincap.BranchProtocol) error {
	reader := &KVStore{finality: s.finality, linked: s.linked, group: s.group, body: s.body, owner: s.owner, p: s.p, policy: s.policy, db: database, side: s.side}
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
				// A linked decision chain needs its peers' verified cursors.
				// Do not retry here before any of the ledgers can join.
				if group, ok := s.group.(interface {
					DeferHeadCheck(context.Context, func(context.Context) error) error
				}); ok && s.finality != nil {
					e = group.DeferHeadCheck(ctx, func(ctx context.Context) error {
						return s.p.ValidateBlock(ctx, reader, parent, block, result)
					})
				} else {
					e = validateHead(ctx, s.p, reader, parent, block, result)
				}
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
		sides, e = reader.validateBranches(ctx, wp, g, s.fullCheck)
		if e == nil {
			s.sideMu.Lock()
			s.sides = sideIndex{parents: sides}
			s.sideMu.Unlock()
		}
	}
	return e
}

// headRetry is how often start-up revalidates a head whose external
// dependencies cannot be confirmed yet, and headWait how long it waits.
var headRetry, headWait = time.Second, 2 * time.Minute

// A retry is safe only when all causes are dependency failures. A
// successful retry would otherwise hide a concurrent storage fault.
func onlyDependency(err error) bool {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		for _, cause := range causes {
			if !onlyDependency(cause) {
				return false
			}
		}
		return len(causes) > 0
	case interface{ Unwrap() error }:
		return onlyDependency(e.Unwrap())
	default:
		return errors.Is(err, chaincap.ErrDependency)
	}
}

// validateHead revalidates the recovered head. A head whose external
// dependencies are not confirmed yet (chain.ErrDependency, e.g. a
// local-verification shard node whose trusted full nodes restart with it)
// is retried for up to headWait instead of failing the start at once; any
// other error, or a dependency still unconfirmed after headWait, is final.
func validateHead(ctx context.Context, p core.LedgerProtocol, chain core.ChainStore, parent, block core.Block, result core.ExecutionResult) error {
	deadline := time.Now().Add(headWait)
	for {
		e := p.ValidateBlock(ctx, chain, parent, block, result)
		if !onlyDependency(e) || !time.Now().Before(deadline) {
			return e
		}
		select {
		case <-ctx.Done():
			return errors.Join(e, ctx.Err())
		case <-time.After(headRetry):
		}
	}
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

// branchIndex is the light branch metadata of a whole ledger: every link and
// the canonical chain by height. Loading it decodes no block or heavy record.
type branchIndex struct {
	head  core.ID
	links map[core.ID]branchLink
	// path is the canonical chain by height (path[0] is genesis).
	path []core.ID
}

func (x branchIndex) canonical(id core.ID) bool {
	l, ok := x.links[id]
	return ok && l.Height < uint64(len(x.path)) && x.path[l.Height] == id
}

// lightGraph returns the parent/finality/score graph for the pure algorithms.
func (x branchIndex) lightGraph() map[core.ID]branchNode {
	graph := make(map[core.ID]branchNode, len(x.links))
	for id, l := range x.links {
		graph[id] = branchNode{Parent: l.Parent, Score: l.Score, Finalized: l.Finalized}
	}
	return graph
}

// sides maps every non-canonical block to its parent.
func (x branchIndex) sides() map[core.ID]core.ID {
	out := map[core.ID]core.ID{}
	for id, l := range x.links {
		if !x.canonical(id) {
			out[id] = l.Parent
		}
	}
	return out
}

// loadBranchIndex reads every link and the canonical height index and checks
// their structure: one genesis at height 0, every parent present one height
// below (so the graph is acyclic), and the canonical index exactly the head's
// ancestry. Cost is O(blocks) over small records.
func (s *KVStore) loadBranchIndex(ctx context.Context, genesis core.ID) (branchIndex, error) {
	x := branchIndex{links: map[core.ID]branchLink{}}
	canonical := map[uint64]core.ID{}
	e := s.view(ctx, func(tx capstorage.Reader) error {
		if e := get(tx, "meta", []byte("head"), &x.head); e != nil {
			return e
		}
		if e := tx.Scan(linksNS, nil, func(k, v []byte) error {
			if e := ctx.Err(); e != nil {
				return e
			}
			l, e := decodeLink(v)
			if e != nil {
				return fmt.Errorf("branch %x: %w", k, e)
			}
			x.links[core.ID(k)] = l
			return nil
		}); e != nil {
			return e
		}
		return tx.Scan(canonicalNS, nil, func(k, v []byte) error {
			if len(k) != 8 {
				return fmt.Errorf("invalid canonical height key")
			}
			canonical[binary.BigEndian.Uint64(k)] = core.ID(v)
			return nil
		})
	})
	if e != nil {
		return x, e
	}
	for id, l := range x.links {
		if id == genesis {
			if l.Parent != "" || l.Height != 0 {
				return x, fmt.Errorf("invalid branch genesis link")
			}
			continue
		}
		p, ok := x.links[l.Parent]
		if l.Parent == "" || !ok {
			return x, fmt.Errorf("branch %x: missing parent link", []byte(id))
		}
		if p.Height+1 != l.Height {
			return x, fmt.Errorf("branch %x: height mismatch", []byte(id))
		}
	}
	hl, ok := x.links[x.head]
	if !ok {
		return x, fmt.Errorf("missing canonical branch")
	}
	x.path = make([]core.ID, hl.Height+1)
	for id := x.head; ; {
		l := x.links[id]
		x.path[l.Height] = id
		if l.Height == 0 {
			if id != genesis {
				return x, fmt.Errorf("canonical branch does not reach genesis")
			}
			break
		}
		id = l.Parent
	}
	if len(canonical) != len(x.path) {
		return x, fmt.Errorf("canonical height index size mismatch")
	}
	for h, id := range x.path {
		if canonical[uint64(h)] != id {
			return x, fmt.Errorf("canonical height index mismatch at %d", h)
		}
	}
	return x, nil
}

// validateBranches checks the branch ledger before it is published and
// returns the side index (non-canonical block to parent).
//
// Bounded (default) check, O(blocks) over keys and link records plus O(W+S)
// block decodes, where W is the reorg window and S the stored side blocks:
//
//   - structure of every link and the canonical height index (loadBranchIndex);
//   - key sets: blocks and roots hold exactly the linked blocks, results all
//     but genesis;
//     every block has a state root or a valid pruned-state marker; the
//     confirmed transaction and receipt indexes have exactly as many entries
//     as the canonical blocks declare;
//   - deep check of the genesis, the head and its W ancestors, and every side
//     block, each assembled from its stored records (loadBranch): result
//     bound to the block, parent and root; record counts equal the link;
//     parent link from the decoded block; score and finality
//     re-derived from the parent's link; no transaction repeated on a side
//     block's ancestry; the head preferred over the block; and each canonical
//     window transaction and receipt present in the index.
//
// The bounded check decodes blocks through the trusted path (no signature
// verification; docs/storage.md, trusted reads).
//
// Full check (fullBranchCheck, VerifyAll): the deep check for every block
// with full block decoding (every transaction signature verified again),
// plus equality of the whole confirmed transaction and receipt indexes with
// the canonical blocks' records.
func (s *KVStore) validateBranches(ctx context.Context, p chaincap.BranchProtocol, g preparedCommit, full bool) (map[core.ID]core.ID, error) {
	x, e := s.loadBranchIndex(ctx, g.ID)
	if e != nil {
		return nil, e
	}
	if s.finality != nil {
		if e = s.verifyDecisions(ctx, x); e != nil {
			return nil, e
		}
	}
	genesis, _, e := s.assembleBranch(ctx, g.ID, !full)
	if e != nil {
		return nil, fmt.Errorf("invalid branch genesis: %w", e)
	}
	if genesis.Parent != "" {
		return nil, fmt.Errorf("invalid branch genesis")
	}
	if !bytes.Equal(genesis.Prepared.Block, g.Block) || genesis.Prepared.Tree != g.Tree || genesis.Prepared.Root != g.Root {
		return nil, fmt.Errorf("branch genesis mismatch")
	}
	expectedGenesis, e := branchGenesis(ctx, p, s.policy, g, s.body)
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(genesis.Score, expectedGenesis.Score) || genesis.Finalized != expectedGenesis.Finalized || x.links[g.ID].Txs != 0 || x.links[g.ID].Receipts != 0 {
		return nil, fmt.Errorf("branch genesis policy mismatch")
	}
	if e = s.checkRecordSets(ctx, x); e != nil {
		return nil, e
	}
	// The window is the admission reorg depth: no import can detach more
	// canonical blocks than that, so older canonical records are never read
	// again by fork choice.
	window := s.side.depth
	if window < 0 {
		window = DefaultMaxForkDepth
	}
	var deep []core.ID
	for id := range x.links {
		l := x.links[id]
		if full || !x.canonical(id) || l.Height+uint64(window) >= uint64(len(x.path)-1) {
			deep = append(deep, id)
		}
	}
	sort.Slice(deep, func(i, j int) bool {
		a, b := x.links[deep[i]], x.links[deep[j]]
		return a.Height < b.Height || a.Height == b.Height && deep[i] < deep[j]
	})
	v := s.storedView(ctx)
	for id, l := range x.links {
		v.links[id] = l
	}
	// Side ancestors loaded for the repeated-transaction check are decoded
	// like the blocks being checked: fully under the full check.
	v.loadNode = func(id core.ID) (branchNode, error) {
		n, _, e := s.assembleBranch(ctx, id, !full)
		return n, e
	}
	v.canonical = func(h uint64) (core.ID, error) {
		if h >= uint64(len(x.path)) {
			return "", core.ErrNotFound
		}
		return x.path[h], nil
	}
	v.nodes[g.ID] = genesis
	expectedTx := map[core.ID]storedTransaction{}
	expectedReceipts := map[core.ID]core.Receipt{}
	for _, id := range deep {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		n := genesis
		if id != g.ID {
			var b core.Block
			if n, b, e = s.assembleBranch(ctx, id, !full); e != nil {
				return nil, fmt.Errorf("branch %x: %w", []byte(id), e)
			}
			v.nodes[id] = n
			if e := s.checkBranchRecord(ctx, p, v, x, id, n, b); e != nil {
				return nil, fmt.Errorf("branch %x: %w", []byte(id), e)
			}
		}
		if !x.canonical(id) {
			continue
		}
		for tx, r := range n.Prepared.Transactions {
			if _, exists := expectedTx[tx]; exists {
				return nil, fmt.Errorf("duplicate canonical transaction")
			}
			expectedTx[tx] = r
		}
		for tx, r := range n.Prepared.Receipts {
			expectedReceipts[tx] = r
		}
		// Drop heavy records once checked so memory stays bounded.
		delete(v.nodes, id)
	}
	if e = s.checkConfirmedIndex(ctx, expectedTx, expectedReceipts, full); e != nil {
		return nil, e
	}
	return x.sides(), nil
}

// checkBranchRecord deep-checks one non-genesis block, assembled from its
// stored records (n, decoded as b), against its link, the protocol and the
// policy.
func (s *KVStore) checkBranchRecord(ctx context.Context, p chaincap.BranchProtocol, v *branchView, x branchIndex, id core.ID, n branchNode, b core.Block) error {
	l := x.links[id]
	r := n.Prepared.Result
	if r.BlockID != id || r.Parent != l.Parent || r.StateRoot != n.Prepared.Root {
		return fmt.Errorf("branch result disagrees with stored block")
	}
	if !l.sameFields(n) {
		return fmt.Errorf("branch link disagrees with record")
	}
	link, e := p.Parent(b)
	if e != nil || link != l.Parent {
		return fmt.Errorf("branch parent mismatch")
	}
	if !x.canonical(id) {
		if e := v.checkRepeated(x.head, l.Parent, n.Prepared.Transactions); e != nil {
			return fmt.Errorf("transaction repeated in recovered branch")
		}
	}
	// The parent's score is its link; the parent's own record is checked
	// when it is in the deep set, and by import-time validation otherwise.
	score, final, e := branchPolicyFields(ctx, s.policy, s, v, l.Parent, b)
	if e != nil {
		return e
	}
	if !bytes.Equal(score, l.Score) {
		return fmt.Errorf("branch score mismatch")
	}
	if final != l.Finalized {
		return fmt.Errorf("branch finality mismatch")
	}
	if id != x.head {
		plan, e := planBranch(ctx, p, s.policy, s, v, x.head, id, s.body)
		if e != nil {
			return e
		}
		if plan.Head != x.head {
			// A detached dependent can outrank its retained prefix while its
			// neighbor references are invalid. Require evidence of that mismatch.
			if s.group != nil && !x.canonical(id) {
				return s.group.CheckPreferredSide(ctx, s.linked.BranchShard(), b)
			}
			return fmt.Errorf("canonical branch violates policy")
		}
	}
	return nil
}

// checkRecordSets compares key sets with the link index without decoding
// values (except pruned-state markers, one byte each).
func (s *KVStore) checkRecordSets(ctx context.Context, x branchIndex) error {
	graph := x.lightGraph()
	if s.finality != nil {
		if e := s.view(ctx, func(tx capstorage.Reader) error { return protectFinality(tx, graph, x.head) }); e != nil {
			return e
		}
	}
	eligibleIDs, e := pruneCandidates(ctx, graph, x.head, 1)
	if e != nil {
		return e
	}
	eligible := make(map[core.ID]bool, len(eligibleIDs))
	for _, id := range eligibleIDs {
		eligible[id] = true
	}
	var txs, receipts uint64
	for _, id := range x.path {
		txs += x.links[id].Txs
		receipts += x.links[id].Receipts
	}
	return s.view(ctx, func(tx capstorage.Reader) error {
		count := func(ns string, member bool) (uint64, error) {
			n := uint64(0)
			e := eachKey(ctx, tx, ns, func(k []byte) error {
				if _, ok := x.links[core.ID(k)]; member && !ok {
					return fmt.Errorf("%s record absent from branch graph", ns)
				}
				n++
				return nil
			})
			return n, e
		}
		for _, ns := range []string{"blocks", "roots"} {
			n, e := count(ns, true)
			if e != nil {
				return e
			}
			if n != uint64(len(x.links)) {
				return fmt.Errorf("branch graph %s count mismatch", ns)
			}
		}
		// Every block but genesis has an execution result.
		if n, e := count("results", true); e != nil {
			return e
		} else if n+1 != uint64(len(x.links)) {
			return fmt.Errorf("branch graph results count mismatch")
		}
		if _, e := tx.Get("results", []byte(x.path[0])); e == nil {
			return fmt.Errorf("branch genesis has a result")
		} else if e != capstorage.ErrNotFound {
			return e
		}
		states, e := count("stateRoots", true)
		if e != nil {
			return e
		}
		markers := uint64(0)
		hasMarkers, e := tx.HasNamespace("prunedStates")
		if e != nil {
			return e
		}
		if hasMarkers {
			if e = tx.Scan("prunedStates", nil, func(k, v []byte) error {
				if !eligible[core.ID(k)] || !bytes.Equal(v, []byte{1}) {
					return fmt.Errorf("invalid pruned state marker")
				}
				if _, e := tx.Get("stateRoots", k); e == nil {
					return fmt.Errorf("pruned state still present")
				} else if e != capstorage.ErrNotFound {
					return e
				}
				markers++
				return nil
			}); e != nil {
				return e
			}
		}
		if states+markers != uint64(len(x.links)) {
			return fmt.Errorf("branch graph state root count mismatch")
		}
		if n, e := count("transactions", false); e != nil {
			return e
		} else if n != txs {
			return fmt.Errorf("canonical transaction index size mismatch")
		}
		if n, e := count("receipts", false); e != nil {
			return e
		} else if n != receipts {
			return fmt.Errorf("canonical receipt index size mismatch")
		}
		return nil
	})
}

// checkConfirmedIndex compares the confirmed transaction and receipt indexes
// with the expected canonical records: equality when full, otherwise each
// expected entry (the deep-checked canonical window) must be present and equal.
func (s *KVStore) checkConfirmedIndex(ctx context.Context, expectedTx map[core.ID]storedTransaction, expectedReceipts map[core.ID]core.Receipt, full bool) error {
	return s.view(ctx, func(tx capstorage.Reader) error {
		if full {
			actualTx := map[core.ID]storedTransaction{}
			if e := tx.Scan("transactions", nil, func(k, v []byte) error {
				var r storedTransaction
				if e := decodeGob(v, &r); e != nil {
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
				if e := decodeGob(v, &r); e != nil {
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
		}
		for id, want := range expectedTx {
			if e := ctx.Err(); e != nil {
				return e
			}
			var got storedTransaction
			if e := get(tx, "transactions", []byte(id), &got); e != nil || !reflect.DeepEqual(got, want) {
				return fmt.Errorf("canonical branch index mismatch")
			}
		}
		for id, want := range expectedReceipts {
			var got core.Receipt
			if e := get(tx, "receipts", []byte(id), &got); e != nil || !reflect.DeepEqual(got, want) {
				return fmt.Errorf("canonical branch index mismatch")
			}
		}
		return nil
	})
}

// VerifyAll is the offline full check: for branch ledgers the full branch
// check (validateBranches with full), then for every stored block it re-derives the
// commit from the parent state and the stored execution result (state tree,
// commitment, transaction and receipt records) and hash-checks the whole
// state tree. Cost is O(blocks × state); it is not part of Start.
func (s *KVStore) VerifyAll(ctx context.Context) error {
	var sides map[core.ID]core.ID
	if s.group != nil {
		done, err := s.group.BeginWrite()
		if err != nil {
			return err
		}
		defer done()
	}
	if s.policy != nil {
		p, ok := s.p.(chaincap.BranchProtocol)
		if !ok {
			return fmt.Errorf("branch protocol required")
		}
		var e error
		sides, e = s.validateBranches(ctx, p, s.genesis, true)
		if e != nil {
			return fmt.Errorf("branch graph: %w", e)
		}
	}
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
		check := ctx
		if _, side := sides[id]; side && s.group != nil {
			// Replay archived branches against their own verified references.
			check = s.group.RecoveryContext(ctx)
		}
		prepared, e := prepareCommit(check, s.p, s, s.nodes, result.Parent, b, result, s.body)
		if e != nil {
			return fmt.Errorf("block %x: %w", []byte(id), e)
		}
		if prepared.Tree != tree || prepared.Root != root {
			return fmt.Errorf("block %x: re-derived state disagrees with stored roots", []byte(id))
		}
	}
	return nil
}
