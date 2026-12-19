package storage

import (
	"context"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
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
