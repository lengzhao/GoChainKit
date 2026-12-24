package neighbor

import (
	"context"
	"errors"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	querycap "github.com/lengzhao/GoChainKit/cap/query"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
)

// ConfigFor derives the neighbor set, K and activation slots of l.Shard from
// its layout (protocol.md D3): every neighbor in the activation table.
func ConfigFor(l *shardcap.Layout) (Config, error) {
	if e := l.Validate(); e != nil {
		return Config{}, e
	}
	c := Config{Self: l.Shard, SelfActivation: l.Start(l.Shard), Delay: l.Delay}
	for d := range shardcap.Directions {
		if n, ok := shardcap.Neighbor(l.Shard, d); ok {
			if a, ok := l.Activation(n); ok {
				c.Neighbors = append(c.Neighbors, Peer{Shard: n, Activation: a})
			}
		}
	}
	return c, nil
}

// Local serves this node's own canonical chain through codec.
type Local struct {
	chain  core.ChainStore
	height querycap.HeightIndex
	codec  shardcap.NeighborCodec
}

// NewLocal returns the Serving of the local ledger.
func NewLocal(chain core.ChainStore, height querycap.HeightIndex, codec shardcap.NeighborCodec) (*Local, error) {
	if chain == nil || height == nil || codec == nil {
		return nil, fmt.Errorf("neighbor local serving: ledger, height index and codec required")
	}
	return &Local{chain, height, codec}, nil
}

func localFailure(err error) error {
	if err == nil || localFault(err) || core.PureCancellation(err) {
		return err
	}
	return &replication.LocalServiceError{Cause: err}
}

// A lookup may legitimately miss a block that has not arrived yet.
// Never turn a mixed failure or an existing service fault into a miss.
func localLookupError(err error) error {
	if err == nil {
		return nil
	}
	if replication.OnlyExpected(err, func(e error) bool {
		return e == core.ErrNotFound || e == storagecap.ErrNotFound || e == chaincap.ErrDependency
	}) {
		if errors.Is(err, ErrUnavailable) && onlyDependency(err) {
			return err
		}
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	return localFailure(err)
}

func notFound(e error) error {
	if replication.OnlyMissing(e) {
		return fmt.Errorf("%w: %v", storagecap.ErrNotFound, e)
	}
	return e
}

func missingRecord(err error) bool {
	return replication.OnlyExpected(err, func(e error) bool {
		return e == core.ErrNotFound || e == storagecap.ErrNotFound
	})
}

// The head and its in-range ancestors must exist. Reads can span multiple
// transactions, so a reorg may have pruned the old branch in between.
// Only a pure miss can be explained by that race.
func (l *Local) anchoredError(ctx context.Context, head core.ID, err error) error {
	if missingRecord(err) {
		current, e := l.chain.Head(ctx)
		if e != nil {
			return localFailure(e)
		}
		if current != head {
			return fmt.Errorf("%w: local head changed during lookup", ErrUnavailable)
		}
	}
	return localFailure(err)
}

func (l *Local) Height(ctx context.Context, height uint64) (Candidate, error) {
	head, e := l.chain.Head(ctx)
	if e != nil {
		return Candidate{}, localFailure(e)
	}
	hb, e := l.chain.Block(ctx, head)
	if e != nil {
		return Candidate{}, l.anchoredError(ctx, head, e)
	}
	_, top, e := l.codec.NeighborHeader(hb)
	if e != nil {
		return Candidate{}, e
	}
	out := Candidate{Height: height, Head: head, HeadHeight: top}
	if height <= top {
		b, e := l.height.AtHeight(ctx, head, height)
		if e != nil {
			return Candidate{}, l.anchoredError(ctx, head, e)
		}
		out.IDs = []core.ID{b.ID()}
	}
	return out, nil
}

// Only an installed decision covering this exact ID makes a missing record
// a local fault. A displaced sibling at the same height may have been pruned.
func (l *Local) coveredError(ctx context.Context, id core.ID, height uint64, err error) error {
	if !missingRecord(err) {
		return err
	}
	protocol, ok := l.codec.(interface {
		BranchShard() uint64
		DecisionVerifier() chaincap.DecisionVerifier
	})
	if !ok {
		return err
	}
	checker, ok := protocol.DecisionVerifier().(chaincap.ReferenceChecker)
	if !ok {
		return err
	}
	// A cold lookup by hash has no verified header yet. The link index
	// supplies only a height hint, never evidence of finality.
	if height == 0 {
		idx, ok := l.chain.(chaincap.AncestorIndex)
		if !ok {
			return err
		}
		h, e := idx.LedgerHeight(ctx, id)
		if e != nil {
			if missingRecord(e) || replication.OnlyExpected(e, func(e error) bool { return e == chaincap.ErrNoHeightIndex }) {
				return err
			}
			return localFailure(e)
		}
		height = h
	}
	ref := chaincap.BranchReference{Shard: protocol.BranchShard(), Height: height, ID: id}
	if e := checker.CheckReference(ctx, ref); e != nil {
		if onlyDependency(e) || replication.OnlyExpected(e, func(e error) bool { return e == core.ErrConflict }) {
			return err
		}
		return localFailure(e)
	}
	return localFailure(err)
}

func (l *Local) Block(ctx context.Context, id core.ID) ([]byte, error) {
	b, e := l.chain.Block(ctx, id)
	if e != nil {
		if height, local := ctx.Value(blockHeightHint{}).(uint64); local {
			e = l.coveredError(ctx, id, height, e)
		}
		return nil, notFound(e)
	}
	raw, _, e := l.codec.NeighborHeader(b)
	return raw, e
}

func (l *Local) Outbox(ctx context.Context, id core.ID, nextHop uint64) ([][]byte, error) {
	items, err := l.outbox(ctx, id, nextHop)
	return items, notFound(err)
}

func (l *Local) outbox(ctx context.Context, id core.ID, nextHop uint64) ([][]byte, error) {
	b, e := l.chain.Block(ctx, id)
	if e != nil {
		return nil, e
	}
	return l.codec.NeighborList(ctx, l.chain, b, nextHop)
}

// LocalCandidate is for the full-verification hub. Its shards use local
// heights starting at genesis zero (activation affects global slots only).
// Reading the anchored index avoids decoding the entire current block,
// including multi-megabyte deployments, on each prefetch and draft.
func (l *Local) LocalCandidate(ctx context.Context, height uint64) (shardcap.NeighborCandidate, error) {
	idx, ok := l.chain.(chaincap.AncestorIndex)
	if !ok {
		v, err := l.Height(ctx, height)
		return shardcap.NeighborCandidate(v), err
	}
	head, e := l.chain.Head(ctx)
	if e != nil {
		return shardcap.NeighborCandidate{}, localFailure(e)
	}
	top, e := idx.LedgerHeight(ctx, head)
	if e == chaincap.ErrNoHeightIndex {
		v, err := l.Height(ctx, height)
		return shardcap.NeighborCandidate(v), err
	}
	if e != nil {
		return shardcap.NeighborCandidate{}, l.anchoredError(ctx, head, e)
	}
	out := shardcap.NeighborCandidate{Height: height, Head: head, HeadHeight: top}
	if height == top {
		out.IDs = []core.ID{head}
	} else if height < top {
		id, e := idx.AncestorAt(ctx, head, height)
		if e != nil {
			return shardcap.NeighborCandidate{}, l.anchoredError(ctx, head, e)
		}
		out.IDs = []core.ID{id}
	}
	return out, nil
}

// CheckDraft is local proposal scheduling only. Never apply it to imports
// or recovery, where requiring a successor would change block validity.
// With K >= 2, height+1 is strictly earlier than the slot being built.
// Waiting for that successor on empty tips gives a delayed normal block
// a chance to arrive without requiring signatures from an offline shard.
func (l *Local) CheckDraft(ctx context.Context, h Header, delay uint64) error {
	c, e := l.LocalCandidate(ctx, h.Height)
	if e != nil {
		return fmt.Errorf("local height %d: %w", h.Height, localLookupError(e))
	}
	if len(c.IDs) != 1 || c.IDs[0] != h.ID {
		return fmt.Errorf("%w: local branch changed at height %d", ErrUnavailable, h.Height)
	}
	if delay > 1 && h.Empty && c.HeadHeight == h.Height {
		// Finalized empty tips cannot be displaced by a late producer.
		if protocol, ok := l.codec.(interface {
			DecisionVerifier() chaincap.DecisionVerifier
		}); ok && protocol.DecisionVerifier() != nil {
			if ledger, ok := l.chain.(decisionReader); ok {
				d, _, err := ledger.Finality(ctx)
				if err != nil {
					return localFailure(err)
				}
				if d.To.Height == h.Height && d.To.ID == h.ID && len(d.Proof) > 0 {
					return nil
				}
			}
		}
		return fmt.Errorf("%w: waiting for successor of empty tip at height %d", ErrUnavailable, h.Height)
	}
	return nil
}

// ExecutedOutput only serves a verified header present in the source ledger.
// An execution cache can also contain uncommitted drafts.
func (l *Local) ExecutedOutput(ctx context.Context, h shardcap.NeighborHeader, hop uint64) ([][]byte, bool, error) {
	if h.Height == 0 {
		return nil, true, nil
	}
	if idx, ok := l.chain.(chaincap.AncestorIndex); ok {
		height, err := idx.LedgerHeight(ctx, h.ID)
		if err != nil && !replication.OnlyExpected(err, func(e error) bool { return e == chaincap.ErrNoHeightIndex }) {
			return nil, false, l.coveredError(ctx, h.ID, h.Height, err)
		}
		if err == nil {
			if height != h.Height {
				return nil, false, fmt.Errorf("ledger height mismatch")
			}
			if cache, ok := l.codec.(interface {
				CachedOutput(core.ID, uint64) ([][]byte, bool)
			}); ok {
				if items, hit := cache.CachedOutput(h.ID, hop); hit {
					return items, true, nil
				}
			}
		}
	}
	items, err := l.outbox(ctx, h.ID, hop)
	return items, false, l.coveredError(ctx, h.ID, h.Height, err)
}
