package storage

import (
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
)

// Mark failures at the trusted read boundary. Protocol checks can also fail
// on untrusted input, so their arbitrary errors cannot be treated as I/O.
func candidateLocal(err error) error {
	var local *replication.LocalServiceError
	if err == nil || core.PureCancellation(err) || errors.As(err, &local) {
		return err
	}
	return &replication.LocalServiceError{Cause: err}
}

// A peer-supplied reference may legitimately be absent. A joined failure
// containing ErrNotFound still needs to reach the supervisor.
func candidateLookup(err error) error {
	if replication.OnlyMissing(err) {
		return err
	}
	return candidateLocal(err)
}

// candidateIndex keeps errors from storage distinct from branch rejections
// (e.g. a transaction repeated on the candidate's own branch).
func (s *KVStore) candidateIndex(ctx context.Context, anchor core.ID) *branchView {
	v := s.storedView(ctx)
	link, canonical, indexed := v.loadLink, v.canonical, v.indexed
	v.loadLink = func(id core.ID) (branchLink, error) {
		l, err := link(id)
		if id == anchor {
			return l, candidateLocal(err)
		}
		return l, candidateLookup(err)
	}
	v.canonical = func(h uint64) (core.ID, error) {
		id, err := canonical(h)
		return id, candidateLookup(err)
	}
	v.indexed = func(tx core.ID) (core.ID, bool, error) {
		id, ok, err := indexed(tx)
		return id, ok, candidateLocal(err)
	}
	return v
}

// candidateView stages verified parents and changed tree paths only. It has
// no commit API. The live head, side index, archive and pool are untouched.
type candidateView struct {
	core.LedgerReader
	blocks map[core.ID]core.Block
	index  *branchView
	nodes  statetree.MapStore
	base   statetree.Store
	anchor core.ID
	pinned *statetree.Reader
}

func (c *candidateView) Node(ctx context.Context, id statetree.NodeID) ([]byte, error) {
	if data, ok := c.nodes[id]; ok {
		return data, nil
	}
	data, err := c.base.Node(ctx, id)
	return data, candidateLocal(err)
}

func (c *candidateView) Head(ctx context.Context) (core.ID, error) {
	id, err := c.LedgerReader.Head(ctx)
	return id, candidateLocal(err)
}

func (c *candidateView) Receipt(ctx context.Context, id core.ID) (core.Receipt, error) {
	r, err := c.LedgerReader.Receipt(ctx, id)
	return r, candidateLookup(err)
}

func (c *candidateView) Block(ctx context.Context, id core.ID) (core.Block, error) {
	if b, ok := c.blocks[id]; ok {
		return b, nil
	}
	b, err := c.LedgerReader.Block(ctx, id)
	return b, candidateLookup(err)
}

func (c *candidateView) Snapshot(ctx context.Context, id core.ID) (core.StateReader, error) {
	if _, ok := c.blocks[id]; ok {
		p := c.index.nodes[id].Prepared
		return statetree.NewReader(c, p.Tree, p.Root), nil
	}
	if id == c.anchor {
		return c.pinned, nil
	}
	snap, err := c.LedgerReader.Snapshot(ctx, id)
	return snap, candidateLookup(err)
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
func (s *KVStore) VerifyCandidate(ctx context.Context, from chain.Point, blocks []core.Block) (err error) {
	p, ok := s.p.(candidateProtocol)
	if !ok || s.finality == nil || s.body != nil || len(blocks) == 0 || from.ID == "" {
		return core.ErrConflict
	}
	f, _, err := s.Finality(ctx)
	if err != nil {
		return candidateLocal(err)
	}
	if from != f.To && from != f.From {
		return core.ErrConflict
	}
	// Pin F for the lifetime of all tree paths derived from it.
	base, err := s.Snapshot(ctx, from.ID)
	if err != nil {
		return candidateLocal(err)
	}
	defer func() {
		if closeErr := base.Close(); closeErr != nil {
			err = errors.Join(err, candidateLocal(closeErr))
		}
		// Tree validation happens above the node store, after reading bytes.
		if errors.Is(err, statetree.ErrCorrupt) || errors.Is(err, statetree.ErrMissing) {
			err = candidateLocal(err)
		}
	}()
	tree, ok := base.(interface{ TreeRoot() statetree.NodeID })
	if !ok {
		return candidateLocal(errors.New("candidate anchor has no state tree"))
	}
	view := &candidateView{LedgerReader: s, blocks: make(map[core.ID]core.Block), index: s.candidateIndex(ctx, from.ID),
		nodes: statetree.MapStore{}, base: s.nodes, anchor: from.ID}
	// Route lazy reads of F through the same supervised store as its children.
	view.pinned = statetree.NewReader(view, tree.TreeRoot(), base.Root())
	parent, err := s.Block(ctx, from.ID)
	if err != nil {
		return candidateLocal(err)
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
		if closeErr := snap.Close(); closeErr != nil {
			return errors.Join(err, candidateLocal(closeErr))
		}
		if err != nil {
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
		return candidateLocal(err)
	}
	if count > s.side.blocks-len(idx.parents) {
		return sideReject(chain.SideLimit)
	}
	return nil
}
