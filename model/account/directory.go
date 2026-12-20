package account

import (
	"context"
	"errors"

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

// Bind adapters once when constructing the directory. Every registered
// child, including an extension, uses the same metered invocation.
func builtinMethod(name string, gas uint64, p system.Policy) GoMethod {
	m := GoMethod{Gas: gas, builtin: true, policy: p}
	switch {
	case p.Has(system.SignedOnly):
		m.typed = func(*GoContext, capcontract.Arguments) (any, error) { return nil, capcontract.ErrRejected }
	case p.Has(system.Ledger):
		m.typed = func(g *GoContext, args capcontract.Arguments) (any, error) {
			v, err := g.host.assetCall(g.ctx, g.caller, name, args)
			if err != nil && !errors.Is(err, capcontract.ErrRejected) {
				g.host.fault = err
			}
			return v, err
		}
	case p.Has(system.View):
		m.typed = func(g *GoContext, args capcontract.Arguments) (any, error) {
			return g.readSystem(name, args, p.Has(system.Indexed))
		}
	default:
		m.typed = func(g *GoContext, args capcontract.Arguments) (any, error) { return g.writeSystem(name, args) }
	}
	return m
}

func (d *goDirectory) invoke(g *GoContext, method string, args capcontract.Arguments) (any, error) {
	m, ok := d.methods[g.address][method]
	if !ok {
		return nil, capcontract.ErrRejected
	}
	if err := g.Charge(m.Gas); err != nil {
		return nil, err
	}
	return m.typed(g, args)
}

func stringMethod(run func(*GoContext, []string) (string, error)) func(*GoContext, capcontract.Arguments) (any, error) {
	return func(g *GoContext, args capcontract.Arguments) (any, error) {
		v, err := stringArgs(args)
		if err != nil {
			return nil, err
		}
		return run(g, v)
	}
}

// VM bytecode is the only target outside the native address range.
func (d *goDirectory) resolve(to asset.Address, name string) (GoMethod, bool) {
	if !system.Reserved(to) {
		return GoMethod{entry: vmEntry}, true
	}
	m, ok := d.methods[to][name]
	return m, ok
}

type entry func(context.Context, *host, []byte, *Receipt) error

func vmEntry(ctx context.Context, h *host, input []byte, r *Receipt) error {
	return h.contracts.call(ctx, h, h.invocation, input, r)
}
func deployEntry(ctx context.Context, h *host, input []byte, r *Receipt) error {
	return h.contracts.deploy(ctx, h.state, h.invocation, input, r)
}
func goEntry(ctx context.Context, h *host, input []byte, r *Receipt) error {
	return h.runGo(ctx, input, r)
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
	if t.Destination() != nil && parent.Outbound == nil {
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
