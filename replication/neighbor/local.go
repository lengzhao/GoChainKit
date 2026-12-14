package neighbor

import (
	"context"
	"errors"
	"fmt"

	querycap "github.com/lengzhao/GoChainKit/cap/query"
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
	c := Config{Self: l.Shard, SelfActivation: l.Activation[l.Shard], Delay: l.Delay}
	for d := range shardcap.Directions {
		if n, ok := shardcap.Neighbor(l.Shard, d); ok && uint64(n) < uint64(len(l.Activation)) {
			c.Neighbors = append(c.Neighbors, Peer{Shard: n, Activation: l.Activation[n]})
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

func notFound(e error) error {
	if errors.Is(e, core.ErrNotFound) {
		return fmt.Errorf("%w: %v", storagecap.ErrNotFound, e)
	}
	return e
}

func (l *Local) Height(ctx context.Context, height uint64) (Candidate, error) {
	head, e := l.chain.Head(ctx)
	if e != nil {
		return Candidate{}, e
	}
	hb, e := l.chain.Block(ctx, head)
	if e != nil {
		return Candidate{}, e
	}
	_, top, e := l.codec.NeighborHeader(hb)
	if e != nil {
		return Candidate{}, e
	}
	out := Candidate{Height: height, Head: head, HeadHeight: top}
	if height <= top {
		b, e := l.height.AtHeight(ctx, head, height)
		if e != nil {
			return Candidate{}, notFound(e)
		}
		out.IDs = []core.ID{b.ID()}
	}
	return out, nil
}

func (l *Local) Block(ctx context.Context, id core.ID) ([]byte, error) {
	b, e := l.chain.Block(ctx, id)
	if e != nil {
		return nil, notFound(e)
	}
	raw, _, e := l.codec.NeighborHeader(b)
	return raw, e
}

func (l *Local) Outbox(ctx context.Context, id core.ID, nextHop uint32) ([][]byte, error) {
	b, e := l.chain.Block(ctx, id)
	if e != nil {
		return nil, notFound(e)
	}
	items, e := l.codec.NeighborList(ctx, l.chain, b, nextHop)
	return items, notFound(e)
}
