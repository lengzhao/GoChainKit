package account

import (
	"context"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
)

// vmExecution adapts the VM to the same per-call context and result as Go contracts.
type vmExecution struct {
	engine *Engine

	gas   *uint64
	cross *blockCross
}

func (v *vmExecution) Call(ctx context.Context, c *execution.Context, input []byte) (execution.Result, error) {
	var r execution.Result
	j, ok := c.Store.(capstate.Journal)
	if !ok {
		return r, fmt.Errorf("VM requires journal")
	}
	var err error
	r.Receipt, r.Fee, err = v.engine.contracts.execute(ctx, v.engine, j, c, input, v.gas, v.cross)
	return r, err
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
