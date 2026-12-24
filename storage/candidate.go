package storage

import (
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
)

// candidateView stages verified parents and changed tree paths only. It has
// no commit API. The live head, side index, archive and pool are untouched.
type candidateView struct {
	core.LedgerReader
	blocks map[core.ID]core.Block
	index  *branchView
	nodes  statetree.MapStore
	base   statetree.Store
}

func (c *candidateView) Node(ctx context.Context, id statetree.NodeID) ([]byte, error) {
	if data, ok := c.nodes[id]; ok {
		return data, nil
	}
	return c.base.Node(ctx, id)
}

func (c *candidateView) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if b, ok := c.blocks[id]; ok {
		return b, nil
	}
	return c.LedgerReader.Block(ctx, id)
}

func (c *candidateView) Snapshot(ctx context.Context, id core.ID) (core.StateReader, error) {
	if _, ok := c.blocks[id]; ok {
		p := c.index.nodes[id].Prepared
		return statetree.NewReader(c, p.Tree, p.Root), nil
	}
	return c.LedgerReader.Snapshot(ctx, id)
}

type candidateProtocol interface {
	chain.BranchProtocol
	consensus.SealValidator
	core.CandidateValidator
	ExecuteWithHistory(context.Context, core.ChainStore, core.StateReader, core.Block) (core.ExecutionResult, error)
}

// VerifyCandidate reuses normal branch execution and commit validation without
// admitting even a prefix. The previous anchor is needed for journal replay
// after publication, including losing histories. The caller checks the target
// height and identity against its active checkpoint.
func (s *KVStore) VerifyCandidate(ctx context.Context, from chain.Point, blocks []core.Block) error {
	p, ok := s.p.(candidateProtocol)
	if !ok || s.finality == nil || s.body != nil || len(blocks) == 0 || from.ID == "" {
		return core.ErrConflict
	}
	f, _, err := s.Finality(ctx)
	if err != nil {
		return err
	}
	if from != f.To && from != f.From {
		return core.ErrConflict
	}
	// Pin F for the lifetime of all tree paths derived from it.
	base, err := s.Snapshot(ctx, from.ID)
	if err != nil {
		return err
	}
	defer base.Close()
	view := &candidateView{LedgerReader: s, blocks: make(map[core.ID]core.Block), index: s.storedView(ctx), nodes: statetree.MapStore{}, base: s.nodes}
	parent, err := s.Block(ctx, from.ID)
	if err != nil {
		return err
	}
	for _, b := range blocks {
		if b == nil {
			return core.ErrConflict
		}
		if err = p.ValidateSeal(ctx, view, parent, b); err != nil {
			return err
		}
		if err = p.ValidateCandidate(ctx, view, parent, b); err != nil {
			return err
		}
		snap, err := view.Snapshot(ctx, parent.ID())
		if err != nil {
			return err
		}
		result, err := p.ExecuteWithHistory(ctx, view, snap, b)
		if err = errors.Join(err, snap.Close()); err != nil {
			return err
		}
		n, l, err := branchCandidate(ctx, p, s.policy, view, view, view.index, from.ID, parent.ID(), b, result)
		if err != nil {
			return err
		}
		view.nodes.Put(n.Prepared.nodes)
		view.blocks[b.ID()] = b
		view.index.add(b.ID(), n, l)
		parent = b
	}
	return nil
}

// CheckCandidateSpace applies the configured side-block budget to the extra
// journal workspace at admission only. Replay must not depend on free space.
func (s *KVStore) CheckCandidateSpace(ctx context.Context, count int) error {
	if count <= 0 {
		return core.ErrConflict
	}
	if s.side.blocks < 0 {
		return nil
	}
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	idx, err := s.sideState(ctx)
	if err != nil {
		return err
	}
	if count > s.side.blocks-len(idx.parents) {
		return sideReject(chain.SideLimit)
	}
	return nil
}
