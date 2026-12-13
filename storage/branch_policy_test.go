package storage

import (
	"context"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/work"
)

// Fixtures explicitly advertise chain choice, just like production protocols.
func (p workFormat) PolicyID() string { return work.ID }
func (p workFormat) Score(ctx context.Context, chain core.ChainStore, b core.Block, parent []byte) ([]byte, error) {
	policy, _ := work.New(p)
	return policy.Score(ctx, chain, b, parent)
}
func (p workFormat) Prefer(ctx context.Context, chain core.ChainStore, a, b core.Block, as, bs []byte) (bool, error) {
	policy, _ := work.New(p)
	return policy.Prefer(ctx, chain, a, b, as, bs)
}
func (p workFormat) Finalized(ctx context.Context, chain core.ChainStore, b core.Block) (core.ID, error) {
	return "", ctx.Err()
}
func (p weightedFormat) PolicyID() string { return work.ID }
func (p weightedFormat) Score(ctx context.Context, chain core.ChainStore, b core.Block, parent []byte) ([]byte, error) {
	policy, _ := work.New(p)
	return policy.Score(ctx, chain, b, parent)
}
func (p weightedFormat) Prefer(ctx context.Context, chain core.ChainStore, a, b core.Block, as, bs []byte) (bool, error) {
	policy, _ := work.New(p)
	return policy.Prefer(ctx, chain, a, b, as, bs)
}
func (p weightedFormat) Finalized(ctx context.Context, chain core.ChainStore, b core.Block) (core.ID, error) {
	return "", ctx.Err()
}
func (p verifyGate) PolicyID() string { return work.ID }
func (p verifyGate) Score(ctx context.Context, chain core.ChainStore, b core.Block, parent []byte) ([]byte, error) {
	policy, _ := work.New(p)
	return policy.Score(ctx, chain, b, parent)
}
func (p verifyGate) Prefer(ctx context.Context, chain core.ChainStore, a, b core.Block, as, bs []byte) (bool, error) {
	policy, _ := work.New(p)
	return policy.Prefer(ctx, chain, a, b, as, bs)
}
func (p verifyGate) Finalized(ctx context.Context, chain core.ChainStore, b core.Block) (core.ID, error) {
	return "", ctx.Err()
}
