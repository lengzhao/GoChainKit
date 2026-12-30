package gateway

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/query/transferapi"
)

type Finality = transferapi.Finality

// Finality reads the canonical block at height. Callers tracking a specific
// transaction must compare Block with its inclusion block.
func (g *Gateway) Finality(ctx context.Context, shard, height uint64) (Finality, error) {
	var f Finality
	if shard == 0 {
		return f, fmt.Errorf("invalid shard")
	}
	if err := g.shardRead(ctx, shard, fmt.Sprintf("/chain/finality/%d", height), &f); err != nil {
		return Finality{}, err
	}
	if !f.Matches(shard, height, f.Block) {
		return Finality{}, fmt.Errorf("inconsistent shard finality")
	}
	return f, nil
}
