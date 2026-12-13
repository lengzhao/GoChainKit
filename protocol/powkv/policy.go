package powkv

import (
	"context"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/work"
)

// Branch choice is a protocol capability. Preserve the cumulative-work/v1
// identity and big-endian cumulative score used by existing ledgers.
func (p *protocol) PolicyID() string { return work.ID }
func (p *protocol) Score(ctx context.Context, chain core.ChainStore, b core.Block, parent []byte) ([]byte, error) {
	policy, _ := work.New(p)
	return policy.Score(ctx, chain, b, parent)
}
func (p *protocol) Prefer(ctx context.Context, chain core.ChainStore, a, b core.Block, as, bs []byte) (bool, error) {
	policy, _ := work.New(p)
	return policy.Prefer(ctx, chain, a, b, as, bs)
}
func (p *protocol) Finalized(ctx context.Context, chain core.ChainStore, b core.Block) (core.ID, error) {
	policy, _ := work.New(p)
	return policy.Finalized(ctx, chain, b)
}
