package storage

import (
	"bytes"
	"context"
	"fmt"
	"math/big"
	"slices"
	"sort"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// Side-branch admission defaults. They bound what an unauthenticated PoW peer
// or a single authority member can make a branch ledger store and execute.
const (
	// DefaultMaxForkDepth is the deepest accepted reorg, in canonical blocks
	// detached from the head. Keep it at or below the prune retention window.
	DefaultMaxForkDepth = 64
	// DefaultMaxSideBlocks bounds stored non-canonical blocks.
	DefaultMaxSideBlocks = 1024
	// DefaultMinSideWorkPercent is the minimum branch work, relative to the
	// canonical blocks at the same heights. protocol/composed/pow changes difficulty by at
	// most 4x per retarget, so honest competing branches stay above 25%.
	DefaultMinSideWorkPercent = 25
)

// SideBranchConfig bounds stored non-canonical blocks of a branch ledger. Zero
// selects the default; a negative value disables that bound. Disabling
// MaxForkDepth also disables the work check and eviction, which depend on the
// fork point. These are local admission rules, not chain rules: they never
// change block validity, policy identity or the stored format.
type SideBranchConfig struct {
	// MaxForkDepth rejects a block whose fork point lies more than this many
	// blocks below the canonical head, even if its branch would be preferred.
	MaxForkDepth int `json:"maxForkDepth,omitempty"`
	// MaxBlocks bounds stored non-canonical blocks. When full, branches forked
	// below the MaxForkDepth window are evicted if the protocol and policy
	// implement chain.SideBranchPruning; otherwise the new side block is refused.
	MaxBlocks int `json:"maxBlocks,omitempty"`
	// MinWorkPercent refuses a side block of a proof-of-work protocol whose
	// branch work since the fork point is below this percentage of the canonical
	// work over the same heights. Blocks the policy would switch to are exempt.
	MinWorkPercent int `json:"minWorkPercent,omitempty"`
	// FinalForkDepth extends the MaxForkDepth window for fork points that are
	// not below the head's finalized block or the persisted rewind floor: such
	// a block is admitted when its fork point lies at most this many blocks
	// below the head. Every switch still keeps finality, so this only lets a
	// node adopt a longer unfinalized segment (a partition that outlived the
	// window while no side could finalize). Zero or negative disables it (the
	// default); it is ignored when MaxForkDepth is disabled. MaxBlocks and the
	// work check still apply.
	FinalForkDepth int `json:"finalForkDepth,omitempty"`
}

type sideLimits struct{ depth, blocks, workPercent, final int }

// span is the number of canonical ancestors admission may look at.
func (l sideLimits) span() int { return max(l.depth, l.final) }

func (c SideBranchConfig) limits() (sideLimits, error) {
	pick := func(v, d int) int {
		if v == 0 {
			return d
		}
		if v < 0 {
			return -1
		}
		return v
	}
	l := sideLimits{pick(c.MaxForkDepth, DefaultMaxForkDepth), pick(c.MaxBlocks, DefaultMaxSideBlocks), pick(c.MinWorkPercent, DefaultMinSideWorkPercent), max(c.FinalForkDepth, 0)}
	if l.depth < 0 {
		l.final = 0
	}
	if l.workPercent > 100 {
		return l, fmt.Errorf("side branch minWorkPercent must not exceed 100")
	}
	return l, nil
}

type blockWork interface {
	Work(core.Block) (*big.Int, error)
}

// sideIndex maps every stored non-canonical block to its parent. It is rebuilt
// from the branch graph on start (and after an unknown commit outcome or a
// prune) and maintained by imports; guarded by KVStore.sideMu.
type sideIndex struct {
	parents map[core.ID]core.ID
	stale   bool
	// window caches the canonical head and its ancestors, head first, up to
	// span+1 entries.
	windowHead core.ID
	window     []core.ID
}

func sideReject(reason string) error { return &chaincap.SideBranchError{Reason: reason} }

func (s *KVStore) loadLink(ctx context.Context, id core.ID) (l branchLink, e error) {
	e = s.view(ctx, func(tx capstorage.Reader) error { l, e = getLink(tx, id); return e })
	return l, e
}

// scanSides lists non-canonical blocks from the link and canonical height
// indexes: O(blocks) over small records, no heavy record is decoded.
func (s *KVStore) scanSides(ctx context.Context) (map[core.ID]core.ID, error) {
	out := map[core.ID]core.ID{}
	e := s.view(ctx, func(tx capstorage.Reader) error {
		return tx.Scan(linksNS, nil, func(k, v []byte) error {
			l, e := decodeLink(v)
			if e != nil {
				return e
			}
			c, e := getCanonical(tx, l.Height)
			if e != nil && e != core.ErrNotFound {
				return e
			}
			if c != core.ID(k) {
				out[core.ID(k)] = l.Parent
			}
			return nil
		})
	})
	return out, e
}

// sideState returns the current index, rebuilding it when stale. Caller holds sideMu.
func (s *KVStore) sideState(ctx context.Context) (*sideIndex, error) {
	if s.sidesDirty.Swap(false) {
		s.sides.stale = true
	}
	if s.sides.parents != nil && !s.sides.stale {
		return &s.sides, nil
	}
	parents, e := s.scanSides(ctx)
	if e != nil {
		return nil, e
	}
	s.sides = sideIndex{parents: parents}
	return &s.sides, nil
}

// canonicalWindow returns head and up to depth ancestors, head first.
func (s *KVStore) canonicalWindow(ctx context.Context, idx *sideIndex, head core.ID) ([]core.ID, error) {
	if idx.windowHead == head && idx.window != nil {
		return idx.window, nil
	}
	n, e := s.loadLink(ctx, head)
	if e != nil {
		return nil, e
	}
	var window []core.ID
	if idx.window != nil && n.Parent == idx.windowHead && n.Parent != "" {
		window = append([]core.ID{head}, idx.window...)
	} else {
		// The head's ancestors are canonical: read them by height.
		window = []core.ID{head}
		e = s.view(ctx, func(tx capstorage.Reader) error {
			for h := n.Height; h > 0 && len(window) <= s.side.span(); {
				h--
				id, e := getCanonical(tx, h)
				if e != nil {
					return e
				}
				window = append(window, id)
			}
			return nil
		})
		if e != nil {
			return nil, e
		}
	}
	if len(window) > s.side.span()+1 {
		window = window[:s.side.span()+1]
	}
	idx.windowHead, idx.window = head, window
	return window, nil
}

// admissible truncates the canonical window to the fork points admission
// accepts: MaxForkDepth blocks, or up to FinalForkDepth blocks as long as the
// fork point is not below the head's finalized block or the rewind floor.
func (s *KVStore) admissible(ctx context.Context, head core.ID, window []core.ID) ([]core.ID, error) {
	limit := s.side.depth
	if s.side.final > limit {
		hl, e := s.loadLink(ctx, head)
		if e != nil {
			return nil, e
		}
		floor, e := s.finalityFloor(ctx)
		if e != nil {
			return nil, e
		}
		// A finalized block outside the window lies below every fork point in it.
		ext := s.side.final
		for i, id := range window {
			if id != "" && (id == hl.Finalized || id == floor) {
				ext = min(ext, i)
				break
			}
		}
		limit = max(limit, ext)
	}
	if len(window) > limit+1 {
		window = window[:limit+1]
	}
	return window, nil
}

// sideFork locates the fork point of a candidate with the given parent. It
// returns the stored side blocks between parent and the fork point (parent
// first) and the fork point's distance below head. A fork point outside the
// window is a fork_depth rejection. The walk is bounded by the window and the
// side index, so it never scans the canonical chain below the window.
func (s *KVStore) sideFork(ctx context.Context, idx *sideIndex, head, parent core.ID) ([]core.ID, int, []core.ID, error) {
	window, e := s.canonicalWindow(ctx, idx, head)
	if e != nil {
		return nil, 0, nil, e
	}
	if window, e = s.admissible(ctx, head, window); e != nil {
		return nil, 0, nil, e
	}
	pos := make(map[core.ID]int, len(window))
	for i, id := range window {
		pos[id] = i
	}
	var path []core.ID
	cur := parent
	for steps := 0; steps <= len(idx.parents); steps++ {
		if e := ctx.Err(); e != nil {
			return nil, 0, nil, e
		}
		if d, ok := pos[cur]; ok {
			return path, d, window, nil
		}
		next, ok := idx.parents[cur]
		if !ok {
			break
		}
		path = append(path, cur)
		cur = next
	}
	if cur == parent {
		// Distinguish an unknown parent from a canonical one below the window.
		if _, e := s.loadLink(ctx, parent); e != nil {
			return nil, 0, nil, e
		}
	}
	return nil, 0, nil, sideReject(chaincap.SideForkDepth)
}

// weakBranch compares branch work since the fork point with the canonical
// work over the same heights.
func (s *KVStore) weakBranch(ctx context.Context, path []core.ID, forkDist int, window []core.ID, b core.Block) error {
	worker, ok := s.p.(blockWork)
	if !ok || s.side.workPercent <= 0 {
		return nil
	}
	work := func(blk core.Block) (*big.Int, error) {
		w, e := worker.Work(blk)
		if e != nil {
			return nil, e
		}
		if w == nil {
			return nil, fmt.Errorf("invalid block work")
		}
		return w, nil
	}
	side, e := work(b)
	if e != nil {
		return e
	}
	side = new(big.Int).Set(side)
	for _, id := range path {
		blk, e := s.Block(ctx, id)
		if e != nil {
			return e
		}
		w, e := work(blk)
		if e != nil {
			return e
		}
		side.Add(side, w)
	}
	main := new(big.Int)
	for i, n := forkDist-1, 0; i >= 0 && n <= len(path); i, n = i-1, n+1 {
		blk, e := s.Block(ctx, window[i])
		if e != nil {
			return e
		}
		w, e := work(blk)
		if e != nil {
			return e
		}
		main.Add(main, w)
	}
	lhs := new(big.Int).Mul(side, big.NewInt(100))
	rhs := new(big.Int).Mul(main, big.NewInt(int64(s.side.workPercent)))
	if lhs.Cmp(rhs) < 0 {
		return sideReject(chaincap.SideWeakBranch)
	}
	return nil
}

// sideCapacity reports the stored side blocks to evict before admitting one
// more, or side_limit. Only whole trees whose fork point left the window are
// evicted: admission can never extend them again, so they can never be
// reorganized to. Canonical blocks are never in the index.
func (s *KVStore) sideCapacity(ctx context.Context, idx *sideIndex, window []core.ID) ([]core.ID, error) {
	if s.side.blocks < 0 || len(idx.parents) < s.side.blocks {
		return nil, nil
	}
	if !s.evictSides || s.side.depth < 0 {
		return nil, sideReject(chaincap.SideLimit)
	}
	live := make(map[core.ID]bool, len(window))
	for _, id := range window {
		live[id] = true
	}
	fork := map[core.ID]core.ID{}
	var root func(core.ID, int) (core.ID, error)
	root = func(id core.ID, n int) (core.ID, error) {
		if v, ok := fork[id]; ok {
			return v, nil
		}
		parent, ok := idx.parents[id]
		if !ok {
			return id, nil
		}
		if n > len(idx.parents) {
			return "", fmt.Errorf("branch cycle")
		}
		v, e := root(parent, n+1)
		if e == nil {
			fork[id] = v
		}
		return v, e
	}
	var dead []core.ID
	for id := range idx.parents {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		f, e := root(id, 0)
		if e != nil {
			return nil, e
		}
		if !live[f] {
			dead = append(dead, id)
		}
	}
	if len(idx.parents)-len(dead) >= s.side.blocks {
		return nil, sideReject(chaincap.SideLimit)
	}
	sort.Slice(dead, func(i, j int) bool { return dead[i] < dead[j] })
	return dead, nil
}

// AdmitBranch implements chain.SideBranchAdmission. A block extending the head
// is always admitted; others are checked for fork depth, then exempted if the
// policy would switch to them, then checked for branch work and capacity.
func (s *KVStore) AdmitBranch(ctx context.Context, parent core.ID, b core.Block) error {
	if s.policy == nil || b == nil {
		return nil
	}
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	head, e := s.Head(ctx)
	if e != nil || parent == head {
		return e
	}
	if s.side.depth < 0 && s.side.blocks < 0 {
		return nil
	}
	idx, e := s.sideState(ctx)
	if e != nil {
		return e
	}
	var path, window []core.ID
	forkDist := 0
	if s.side.depth >= 0 {
		if path, forkDist, window, e = s.sideFork(ctx, idx, head, parent); e != nil {
			return e
		}
	}
	if prefer, e := s.wouldSwitch(ctx, head, parent, b); e != nil || prefer {
		return e
	}
	if s.side.depth < 0 {
		_, e = s.sideCapacity(ctx, idx, nil)
		return e
	}
	if e = s.weakBranch(ctx, path, forkDist, window, b); e != nil {
		return e
	}
	_, e = s.sideCapacity(ctx, idx, window)
	return e
}

// wouldSwitch estimates, without execution, whether the policy prefers b over head.
func (s *KVStore) wouldSwitch(ctx context.Context, head, parent core.ID, b core.Block) (bool, error) {
	pn, e := s.loadLink(ctx, parent)
	if e != nil {
		return false, e
	}
	hn, e := s.loadLink(ctx, head)
	if e != nil {
		return false, e
	}
	hb, e := s.Block(ctx, head)
	if e != nil {
		return false, e
	}
	score, e := s.policy.Score(ctx, readOnlyHistory{s}, b, bytes.Clone(pn.Score))
	if e != nil {
		return false, e
	}
	return s.policy.Prefer(ctx, readOnlyHistory{s}, hb, b, bytes.Clone(hn.Score), score)
}

// sideAdmission applies the import-time checks once the branch plan is known.
// It returns blocks to evict in the same transaction. Caller holds sideMu.
func (s *KVStore) sideAdmission(ctx context.Context, b core.Block, side bool, fork *sideForkResult) ([]core.ID, error) {
	if !side || fork == nil {
		return nil, nil
	}
	if s.side.depth >= 0 {
		if e := s.weakBranch(ctx, fork.path, fork.dist, fork.window, b); e != nil {
			return nil, e
		}
	}
	return s.sideCapacity(ctx, fork.idx, fork.window)
}

type sideForkResult struct {
	idx    *sideIndex
	path   []core.ID
	dist   int
	window []core.ID
}

// sideForkCheck runs the depth check for a non-head parent before planning.
func (s *KVStore) sideForkCheck(ctx context.Context, head, parent core.ID) (*sideForkResult, error) {
	if s.policy == nil || parent == head || (s.side.depth < 0 && s.side.blocks < 0) {
		return nil, nil
	}
	idx, e := s.sideState(ctx)
	if e != nil {
		return nil, e
	}
	if s.side.depth < 0 {
		return &sideForkResult{idx: idx}, nil
	}
	path, dist, window, e := s.sideFork(ctx, idx, head, parent)
	if e != nil {
		return nil, e
	}
	return &sideForkResult{idx, path, dist, window}, nil
}

// noteBranchCommit updates the side index after a durable import.
func (s *KVStore) noteBranchCommit(p chaincap.BranchProtocol, head, parent core.ID, b core.Block, change chaincap.BranchChange, plan branchPlan, evicted []core.ID) {
	idx := &s.sides
	if idx.parents == nil || idx.stale {
		return
	}
	for _, id := range evicted {
		delete(idx.parents, id)
	}
	if plan.Head == head {
		idx.parents[b.ID()] = parent
		return
	}
	for _, blk := range change.Detached {
		link, e := p.Parent(blk)
		if e != nil {
			idx.stale = true
			return
		}
		idx.parents[blk.ID()] = link
	}
	for _, id := range plan.Attached {
		delete(idx.parents, id)
	}
	// A HeadChooser may switch to another tip: the imported block stays a
	// side block.
	if b != nil && b.ID() != plan.Head && !slices.Contains(plan.Attached, b.ID()) {
		idx.parents[b.ID()] = parent
	}
}

// evictSideRecords deletes the records of evicted side blocks. State-tree
// nodes they alone reference are reclaimed by the next Prune sweep.
func evictSideRecords(tx capstorage.Writer, ids []core.ID) error {
	if len(ids) == 0 {
		return nil
	}
	buckets := []string{linksNS, "blocks", "stateRoots", "roots", "results"}
	if has, e := tx.HasNamespace("prunedStates"); e != nil {
		return e
	} else if has {
		buckets = append(buckets, "prunedStates")
	}
	for _, id := range ids {
		for _, bucket := range buckets {
			if e := tx.Delete(bucket, []byte(id)); e != nil {
				return e
			}
		}
	}
	return nil
}
