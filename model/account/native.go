package account

import (
	"context"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

func (e *Engine) invoke(ctx context.Context, c *execution.Context, input []byte, t *system.Invocation, bc *blockCross) (execution.Result, error) {
	method, ok := e.directory.resolve(c.Contract, c.Method)
	if !ok {
		return execution.Result{Receipt: Receipt{Status: StatusRevert}}, nil
	}
	if method.entry == nil {
		if t == nil || method.policy.Has(system.NestedOnly) {
			return execution.Result{}, fmt.Errorf("invalid prepared target")
		}
		return e.directory.system.ExecutePrepared(ctx, c, t)
	}
	j, ok := c.Store.(capstate.Journal)
	if !ok || e.contracts == nil {
		return execution.Result{}, fmt.Errorf("contract journal unavailable")
	}
	return e.contracts.execute(ctx, j, c, input, bc, method.entry)
}

func (e *Engine) ElectionEnabled() bool { return e.native.ElectionEnabled() }
func (e *Engine) Election(ctx context.Context, s core.StateReader) (any, error) {
	return e.native.Election(ctx, s)
}
func (e *Engine) ElectionTerm(ctx context.Context, s core.StateReader, n uint64) (any, bool, error) {
	return e.native.ElectionTerm(ctx, s, n)
}
func (e *Engine) ElectionHolding(ctx context.Context, s core.StateReader, c, owner assetcap.Address) (any, error) {
	return e.native.ElectionHolding(ctx, s, c, owner)
}

func (e *Engine) ShardRegistry(ctx context.Context, s core.StateReader) ([]shardcap.Registration, error) {
	return e.native.ShardRegistry(ctx, s)
}
func (e *Engine) ReadSystem(ctx context.Context, s core.StateReader, address assetcap.Address, method string, id uint64) (any, error) {
	return e.native.ReadSystem(ctx, s, address, method, id)
}
