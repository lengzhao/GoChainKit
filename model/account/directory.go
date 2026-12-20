package account

import (
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

// A prepared root has a verified signature and a statically decoded
// invocation. Nested frames have only a direct caller and a gas budget.
type goDirectory struct {
	methods map[asset.Address]map[string]GoMethod
	system  *system.Engine
}

func (d *goDirectory) prepared(ctx context.Context, c *execution.Context, t *system.Invocation) (execution.Result, error) {
	var r execution.Result
	_, err := d.invoke(ctx, c.Contract, c.Method, nil, nil, &rootCall{c, t, &r})
	return r, err
}

type rootCall struct {
	context  *execution.Context
	prepared *system.Invocation
	result   *execution.Result
}

func (d *goDirectory) invoke(ctx context.Context, to asset.Address, method string, g *GoContext, args capcontract.Arguments, root *rootCall) (any, error) {
	m, ok := d.methods[to][method]
	if !ok {
		return nil, capcontract.ErrRejected
	}
	if root != nil {
		if !m.builtin {
			return nil, fmt.Errorf("invalid prepared call")
		}
		var err error
		*root.result, err = d.system.ExecutePrepared(ctx, root.context, root.prepared)
		return nil, err
	}
	if err := g.Charge(m.Gas); err != nil {
		return nil, err
	}
	if m.builtin {
		if to == system.Asset.Address() {
			v, err := g.host.assetCall(ctx, g.caller, method, args)
			if err != nil && err != capcontract.ErrRejected {
				g.host.fault = err
			}
			return v, err
		}
		if !m.read {
			return g.writeSystem(method, args)
		}
		return g.readSystem(method, args)
	}
	if m.typed != nil {
		return m.typed(g, args)
	}
	values, err := stringArgs(args)
	if err != nil {
		return nil, err
	}
	return m.Run(g, values)
}

// A synchronous write spends only the calling contract's own funds. Effects
// are private to the outer journal until the entire call tree succeeds.
func (g *GoContext) writeSystem(method string, args capcontract.Arguments) (any, error) {
	h := g.host
	parent := h.invocation
	if parent.Tx == nil || parent.Block == nil {
		return nil, capcontract.ErrRejected
	}
	meta := execution.ChildMetadata(parent.Shard, g.caller)
	engine := h.contracts.directory.system
	t, err := engine.Child(meta, g.address, method, args)
	if err != nil {
		return nil, err
	}
	if t.Destination() != nil && (parent.Outbound == nil || len(parent.Outbound.Messages) != 0) {
		return nil, capcontract.ErrRejected
	}
	meta.Allowance = t.Principal()
	c := &execution.Context{Metadata: meta, Contract: g.address, Method: method, GasLimit: g.gas, Tx: parent.Tx, Block: parent.Block, Env: parent.Env, Outbound: parent.Outbound, Store: h.state}
	g.used = min(g.gas, t.Gas())
	r, err := engine.ExecutePrepared(g.ctx, c, &t)
	if err != nil {
		var txErr *core.TransactionError
		if !errors.As(err, &txErr) && !errors.Is(err, system.ErrFunds) {
			h.fault = err
		}
		return nil, capcontract.ErrRejected
	}
	g.used = max(g.used, r.Receipt.GasUsed)
	if r.Receipt.Status == StatusOutOfGas {
		h.exhausted = true
	}
	if r.Receipt.Status != "" && r.Receipt.Status != StatusSuccess {
		return nil, capcontract.ErrRejected
	}
	if h.out, err = h.out.Add(r.Out); err != nil {
		return nil, capcontract.ErrRejected
	}
	if h.burn, err = h.burn.Add(r.Burn); err != nil {
		return nil, capcontract.ErrRejected
	}
	return r.Receipt.Output, nil
}
