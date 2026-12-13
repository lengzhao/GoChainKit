package storage

import (
	"bytes"
	"context"
	"fmt"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/statetree"
)

// Format 5 keeps no separate branch record. Every field of the format-4
// "branches" record has a canonical home, for side and canonical blocks alike:
//
//	Parent, Score, Finalized   branchLinks (with height and record counts)
//	Block                      blocks
//	Root                       roots
//	Tree                       stateRoots (absent once the state is pruned)
//	Result (receipts included) results (absent for genesis)
//	Transactions, Receipts     re-derived from the block and result
//
// The confirmed transaction and receipt indexes stay canonical-only and are
// rewritten on a reorg from the attached blocks' assembled records, so they
// never are the only copy of a side block's data.

// loadBranch assembles the branch record of a stored block through the
// trusted block decode (see docs/storage.md, trusted reads).
func (s *KVStore) loadBranch(ctx context.Context, id core.ID) (branchNode, error) {
	n, _, e := s.assembleBranch(ctx, id, true)
	return n, e
}

// assembleBranch reads the records of id in one transaction and re-derives
// its transaction and receipt records exactly as prepareCommit did at import.
// trusted selects the trusted block decode; full checks pass false so every
// signature is verified again. It also returns the decoded block.
func (s *KVStore) assembleBranch(ctx context.Context, id core.ID, trusted bool) (branchNode, core.Block, error) {
	var l branchLink
	var n branchNode
	e := s.view(ctx, func(tx capstorage.Reader) error {
		var e error
		if l, e = getLink(tx, id); e != nil {
			return e
		}
		if e = get(tx, "blocks", []byte(id), &n.Prepared.Block); e != nil {
			return e
		}
		if e = get(tx, "roots", []byte(id), &n.Prepared.Root); e != nil {
			return e
		}
		if e = get(tx, "stateRoots", []byte(id), &n.Prepared.Tree); e != nil && e != core.ErrNotFound {
			return e
		}
		if l.Parent == "" {
			return nil
		}
		return get(tx, "results", []byte(id), &n.Prepared.Result)
	})
	if e != nil {
		return branchNode{}, nil, e
	}
	n.Parent, n.Score, n.Finalized, n.Prepared.ID = l.Parent, l.Score, l.Finalized, id
	b, e := decodeBlock(ctx, s.p, n.Prepared.Block, id, trusted, s.body)
	if e != nil {
		return branchNode{}, nil, e
	}
	if l.Parent == "" {
		// Genesis confirms no transactions (prepareGenesis).
		return n, b, nil
	}
	txs, e := s.p.Transactions(b)
	if e != nil {
		return branchNode{}, nil, e
	}
	n.Prepared.Transactions, n.Prepared.Receipts, e = blockRecords(s.p, b, txs, n.Prepared.Result.Receipts, !trusted)
	if e != nil {
		return branchNode{}, nil, e
	}
	return n, b, nil
}

// checkDroppedBranches proves, before a format-2/3/4 "branches" namespace is
// dropped, that every record in src is reproduced by what format 5 keeps in
// dst (src and dst may be the same transaction): the same block bytes, root,
// state root (when both are present), execution result and link fields, and
// transaction and receipt records consistent with the result and the block
// ID. Transaction bytes are re-derived from the block by VerifyAll, which
// needs the protocol; run gochainkit-storage verify after migration.
func checkDroppedBranches(ctx context.Context, src, dst capstorage.Reader) (int, error) {
	if has, e := src.HasNamespace("branches"); e != nil || !has {
		return 0, e
	}
	count := 0
	e := eachKey(ctx, src, "branches", func(k []byte) error {
		id := core.ID(k)
		bad := func(what string) error { return fmt.Errorf("branch %x: %s disagrees with the kept records", k, what) }
		var rec branchNode
		if e := get(src, "branches", k, &rec); e != nil {
			return e
		}
		if rec.Prepared.ID != id {
			return bad("record ID")
		}
		var data []byte
		if e := get(dst, "blocks", k, &data); e != nil {
			return fmt.Errorf("branch %x: block: %w", k, e)
		}
		if !bytes.Equal(data, rec.Prepared.Block) {
			return bad("block")
		}
		var root core.Commitment
		if e := get(dst, "roots", k, &root); e != nil {
			return fmt.Errorf("branch %x: root: %w", k, e)
		}
		if root != rec.Prepared.Root {
			return bad("root")
		}
		var tree statetree.NodeID
		if e := get(dst, "stateRoots", k, &tree); e == nil {
			// Format-2 records predate the tree and carry no Tree.
			if rec.Prepared.Tree != (statetree.NodeID{}) && tree != rec.Prepared.Tree {
				return bad("state root")
			}
		} else if e != core.ErrNotFound {
			return e
		}
		l, e := getLink(dst, id)
		if e != nil {
			return fmt.Errorf("branch %x: link: %w", k, e)
		}
		if !l.sameFields(rec) {
			return bad("link")
		}
		if rec.Parent == "" {
			if len(rec.Prepared.Transactions) != 0 || len(rec.Prepared.Receipts) != 0 {
				return bad("genesis records")
			}
			count++
			return nil
		}
		var result core.ExecutionResult
		if e := get(dst, "results", k, &result); e != nil {
			return fmt.Errorf("branch %x: result: %w", k, e)
		}
		if !sameResult(result, rec.Prepared.Result) {
			return bad("result")
		}
		if len(result.Receipts) != len(rec.Prepared.Receipts) {
			return bad("receipts")
		}
		for _, r := range result.Receipts {
			got, ok := rec.Prepared.Receipts[r.TransactionID]
			if !ok || !bytes.Equal(got.Data, r.Data) {
				return bad("receipts")
			}
			if _, ok := rec.Prepared.Transactions[r.TransactionID]; !ok {
				return bad("receipt transaction")
			}
		}
		seen := make(map[uint64]bool, len(rec.Prepared.Transactions))
		for _, t := range rec.Prepared.Transactions {
			if t.BlockID != id || t.Index >= uint64(len(rec.Prepared.Transactions)) || seen[t.Index] {
				return bad("transaction records")
			}
			seen[t.Index] = true
		}
		count++
		return nil
	})
	return count, e
}

// sameResult compares execution results, treating nil and empty collections
// alike (gob does not distinguish them).
func sameResult(a, b core.ExecutionResult) bool {
	if a.Parent != b.Parent || a.BlockID != b.BlockID || a.StateRoot != b.StateRoot || len(a.Writes) != len(b.Writes) || len(a.Deletes) != len(b.Deletes) || len(a.Receipts) != len(b.Receipts) {
		return false
	}
	for k, v := range a.Writes {
		w, ok := b.Writes[k]
		if !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	for i := range a.Deletes {
		if a.Deletes[i] != b.Deletes[i] {
			return false
		}
	}
	for i := range a.Receipts {
		if a.Receipts[i].TransactionID != b.Receipts[i].TransactionID || !bytes.Equal(a.Receipts[i].Data, b.Receipts[i].Data) {
			return false
		}
	}
	return true
}

// dropBranchRecords upgrades an older branch ledger in w to format 5 in
// place: it checks and then removes the "branches" namespace. The backend
// must offer cap/storage.NamespaceDropper.
func dropBranchRecords(ctx context.Context, w capstorage.Writer) (int, error) {
	if has, e := w.HasNamespace("branches"); e != nil || !has {
		return 0, e
	}
	n, e := checkDroppedBranches(ctx, w, w)
	if e != nil {
		return 0, e
	}
	dropper, ok := w.(capstorage.NamespaceDropper)
	if !ok {
		return 0, fmt.Errorf("backend cannot drop the branches namespace")
	}
	return n, dropper.DropNamespace("branches")
}
